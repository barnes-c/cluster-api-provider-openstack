/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package compute

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/reservation/v1/leases"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"

	infrav1alpha1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1alpha1"
	infrav1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-openstack/feature"
	capoerrors "sigs.k8s.io/cluster-api-provider-openstack/pkg/utils/errors"
)

const leaseStatusTerminated = "TERMINATED"

// GetLease returns the Lease referenced by the server, or nil if it does not exist.
func GetLease(ctx context.Context, k8sClient client.Client, openStackServer *infrav1alpha1.OpenStackServer) (*orcv1alpha1.Lease, error) {
	lease := &orcv1alpha1.Lease{}
	err := k8sClient.Get(ctx, client.ObjectKey{
		Namespace: openStackServer.Namespace,
		Name:      openStackServer.Spec.LeaseRef.Name,
	}, lease)
	if err != nil {
		// Not an error if it doesn't exist yet
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return lease, nil
}

// LeaseEnded returns true if the Lease has ended. ORC only observes the end of
// a Lease on its next resync, so this also considers the end date.
func LeaseEnded(lease *orcv1alpha1.Lease) bool {
	resource := lease.Status.Resource
	if resource == nil {
		return false
	}
	return resource.Status == leaseStatusTerminated || (resource.EndDate != nil && !time.Now().Before(resource.EndDate.Time))
}

// LeaseEndedMessage describes the end of a Lease in a condition.
func LeaseEndedMessage(lease *orcv1alpha1.Lease) string {
	return fmt.Sprintf("Lease %s has ended", lease.Name)
}

// resolveReservation selects a reservation from the Lease referenced by the
// server and sets the resolved fields required to use it. It returns false if
// the Lease has not started yet.
func (s *Service) resolveReservation(ctx context.Context, k8sClient client.Client, openStackServer *infrav1alpha1.OpenStackServer, flavorID string) (bool, error) {
	if !feature.Gates.Enabled(feature.BlazarLease) {
		return false, capoerrors.Terminal(infrav1.InvalidMachineSpecReason, "leaseRef requires the BlazarLease feature gate")
	}

	lease, err := GetLease(ctx, k8sClient, openStackServer)
	if err != nil || lease == nil {
		return false, err
	}

	if LeaseEnded(lease) {
		return false, capoerrors.Terminal(infrav1.LeaseEndedReason, LeaseEndedMessage(lease))
	}
	if !orcv1alpha1.IsAvailable(lease) {
		if err := orcv1alpha1.GetTerminalError(lease); err != nil {
			return false, capoerrors.Terminal(infrav1.DependencyFailedReason, fmt.Sprintf("Lease %s failed: %v", lease.Name, err))
		}
		return false, nil
	}

	flavor, err := s.GetFlavor(flavorID)
	if err != nil {
		return false, fmt.Errorf("getting flavor %s: %w", flavorID, err)
	}
	reservation, err := selectReservation(lease, flavor)
	if err != nil {
		return false, err
	}

	resolved := openStackServer.Status.Resolved
	if reservation.ResourceType == leases.ResourceTypeHost {
		resolved.FlavorID = flavorID
		resolved.HostReservationID = reservation.ID
		return true, nil
	}

	// Blazar enforces the affinity of an instance reservation with its own server group.
	if reservation.ServerGroupID != "" {
		if openStackServer.Spec.ServerGroup != nil {
			return false, capoerrors.Terminal(infrav1.InvalidMachineSpecReason, fmt.Sprintf("serverGroup cannot be used with Lease %s, because its reservation has an affinity", lease.Name))
		}
		resolved.ServerGroupID = reservation.ServerGroupID
	}
	resolved.FlavorID = reservation.FlavorID
	return true, nil
}

// selectReservation returns the reservation which was made for the flavor, or
// for instances with the size of the flavor. If there is none it returns the
// host reservation, which can hold servers of any size.
func selectReservation(lease *orcv1alpha1.Lease, flavor *flavors.Flavor) (*orcv1alpha1.LeaseReservationStatus, error) {
	var instances, hosts []*orcv1alpha1.LeaseReservationStatus
	for i := range lease.Status.Resource.Reservations {
		reservation := &lease.Status.Resource.Reservations[i]
		switch reservation.ResourceType {
		case leases.ResourceTypeHost:
			hosts = append(hosts, reservation)
		case leases.ResourceTypeFlavorInstance:
			if reservedFlavorID(reservation) == flavor.ID {
				instances = append(instances, reservation)
			}
		case leases.ResourceTypeInstance:
			if int(ptr.Deref(reservation.Vcpus, 0)) == flavor.VCPUs &&
				int(ptr.Deref(reservation.MemoryMB, 0)) == flavor.RAM &&
				int(ptr.Deref(reservation.DiskGB, 0)) == flavor.Disk {
				instances = append(instances, reservation)
			}
		}
	}

	candidates := instances
	if len(candidates) == 0 {
		candidates = hosts
	}
	switch len(candidates) {
	case 0:
		return nil, capoerrors.Terminal(infrav1.InvalidMachineSpecReason, fmt.Sprintf("Lease %s has no reservation for flavor %s", lease.Name, flavor.Name))
	case 1:
		return candidates[0], nil
	default:
		return nil, capoerrors.Terminal(infrav1.InvalidMachineSpecReason, fmt.Sprintf("Lease %s has %d reservations for flavor %s, expected one", lease.Name, len(candidates), flavor.Name))
	}
}

// reservedFlavorID returns the ID of the flavor a flavor reservation was made
// for. Blazar creates a new flavor for the reservation, and keeps the original
// one in the resource properties.
func reservedFlavorID(reservation *orcv1alpha1.LeaseReservationStatus) string {
	flavor := struct {
		ID string `json:"id"`
	}{}
	if err := json.Unmarshal([]byte(reservation.ResourceProperties), &flavor); err != nil {
		return ""
	}
	return flavor.ID
}
