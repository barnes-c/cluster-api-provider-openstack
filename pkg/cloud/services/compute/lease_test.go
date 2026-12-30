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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/reservation/v1/leases"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"

	infrav1alpha1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1alpha1"
	infrav1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-openstack/feature"
	"sigs.k8s.io/cluster-api-provider-openstack/pkg/scope"
	capoerrors "sigs.k8s.io/cluster-api-provider-openstack/pkg/utils/errors"
)

func Test_ResolveServerSpec_Lease(t *testing.T) {
	const (
		namespace        = "test-namespace"
		leaseName        = "test-lease"
		flavorID         = "661c21bc-be52-44e3-9d2e-8d1e11623b59"
		imageID          = "de96e584-7ebc-46d6-9e55-987d72e3806c"
		networkID        = "23ab8b71-89d4-425f-ac81-4eb83b35125a"
		bigFlavorID      = "11111111-1111-1111-1111-111111111111"
		smallFlavorID    = "22222222-2222-2222-2222-222222222222"
		reservationGroup = "33333333-3333-3333-3333-333333333333"
		hostID           = "44444444-4444-4444-4444-444444444444"
		sameFlavorID     = "66666666-6666-6666-6666-666666666666"
		otherFlavorID    = "77777777-7777-7777-7777-777777777777"
	)

	instance := func(id, resourceType string, vcpus, memoryMB, diskGB int32) orcv1alpha1.LeaseReservationStatus {
		return orcv1alpha1.LeaseReservationStatus{
			ID: id, FlavorID: id, ResourceType: resourceType,
			Vcpus: ptr.To(vcpus), MemoryMB: ptr.To(memoryMB), DiskGB: ptr.To(diskGB),
		}
	}
	big := instance(bigFlavorID, leases.ResourceTypeInstance, 16, 65536, 100)
	small := instance(smallFlavorID, leases.ResourceTypeInstance, 2, 4096, 20)
	sameFlavor := instance(sameFlavorID, leases.ResourceTypeFlavorInstance, 2, 4096, 20)
	sameFlavor.ResourceProperties = fmt.Sprintf(`{"id": %q, "name": "test-flavor", "vcpus": 2}`, flavorID)
	otherFlavor := instance(otherFlavorID, leases.ResourceTypeFlavorInstance, 2, 4096, 20)
	otherFlavor.ResourceProperties = `{"id": "other-flavor", "name": "other-flavor", "vcpus": 2}`
	smallWithAffinity := *small.DeepCopy()
	smallWithAffinity.ServerGroupID = reservationGroup
	host := orcv1alpha1.LeaseReservationStatus{ID: hostID, ResourceType: leases.ResourceTypeHost}

	lease := func(status string, available metav1.ConditionStatus, end time.Duration, reservations ...orcv1alpha1.LeaseReservationStatus) *orcv1alpha1.Lease {
		return &orcv1alpha1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: leaseName, Namespace: namespace},
			Status: orcv1alpha1.LeaseStatus{
				Conditions: []metav1.Condition{
					{Type: orcv1alpha1.ConditionAvailable, Status: available},
					{Type: orcv1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: orcv1alpha1.ConditionReasonProgressing},
				},
				Resource: &orcv1alpha1.LeaseResourceStatus{
					Status:       status,
					EndDate:      ptr.To(metav1.NewTime(time.Now().Add(end))),
					Reservations: reservations,
				},
			},
		}
	}
	active := func(reservations ...orcv1alpha1.LeaseReservationStatus) *orcv1alpha1.Lease {
		return lease("ACTIVE", metav1.ConditionTrue, time.Hour, reservations...)
	}
	failed := lease("ERROR", metav1.ConditionFalse, time.Hour)
	failed.Status.Conditions[1] = metav1.Condition{
		Type: orcv1alpha1.ConditionProgressing, Status: metav1.ConditionFalse,
		Reason: orcv1alpha1.ConditionReasonUnrecoverableError, Message: "test error",
	}

	tests := []struct {
		name        string
		gateOff     bool
		lease       *orcv1alpha1.Lease
		serverGroup *infrav1.ServerGroupParam
		wantFlavor  string
		wantHost    string
		wantGroup   string
		wantPending []string
		wantReason  string
	}{
		{
			name:       "Feature gate is disabled",
			gateOff:    true,
			lease:      active(small),
			wantReason: infrav1.InvalidMachineSpecReason,
		},
		{
			name:        "Lease does not exist",
			wantPending: []string{"Lease"},
		},
		{
			name:        "Lease has not started",
			lease:       lease("PENDING", metav1.ConditionFalse, time.Hour, small),
			wantPending: []string{"Lease"},
		},
		{
			name:       "Lease failed",
			lease:      failed,
			wantReason: infrav1.DependencyFailedReason,
		},
		{
			name:       "Lease is terminated",
			lease:      lease("TERMINATED", metav1.ConditionFalse, time.Hour, small),
			wantReason: infrav1.LeaseEndedReason,
		},
		{
			name:       "Lease has ended but ORC has not observed it",
			lease:      lease("ACTIVE", metav1.ConditionTrue, -time.Minute, small),
			wantReason: infrav1.LeaseEndedReason,
		},
		{
			name:       "Host reservation keeps the flavor of the server",
			lease:      active(host),
			wantFlavor: flavorID,
			wantHost:   hostID,
		},
		{
			name:       "Instance reservation with the size of the flavor",
			lease:      active(big, small),
			wantFlavor: smallFlavorID,
		},
		{
			name:       "Flavor reservation of the flavor, not of another flavor with the same size",
			lease:      active(otherFlavor, sameFlavor),
			wantFlavor: sameFlavorID,
		},
		{
			name:       "Flavor reservation of another flavor with the same size",
			lease:      active(otherFlavor),
			wantReason: infrav1.InvalidMachineSpecReason,
		},
		{
			name:       "Instance reservation is preferred over a host reservation",
			lease:      active(host, small),
			wantFlavor: smallFlavorID,
		},
		{
			name:       "Host reservation is used if no instance reservation has the size of the flavor",
			lease:      active(big, host),
			wantFlavor: flavorID,
			wantHost:   hostID,
		},
		{
			name:       "Server group of the reservation",
			lease:      active(smallWithAffinity),
			wantFlavor: smallFlavorID,
			wantGroup:  reservationGroup,
		},
		{
			name:        "Server group conflicts with the server group of the reservation",
			lease:       active(smallWithAffinity),
			serverGroup: &infrav1.ServerGroupParam{ID: ptr.To("55555555-5555-5555-5555-555555555555")},
			wantReason:  infrav1.InvalidMachineSpecReason,
		},
		{
			name:       "No reservation for the flavor",
			lease:      active(big),
			wantReason: infrav1.InvalidMachineSpecReason,
		},
		{
			name:       "Several reservations for the flavor",
			lease:      active(host, host),
			wantReason: infrav1.InvalidMachineSpecReason,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			featuregatetesting.SetFeatureGateDuringTest(t, feature.Gates, feature.BlazarLease, !tt.gateOff)

			scheme := runtime.NewScheme()
			g.Expect(orcv1alpha1.AddToScheme(scheme)).To(Succeed())
			clientBuilder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.lease != nil {
				clientBuilder.WithObjects(tt.lease)
			}

			mockScopeFactory := scope.NewMockScopeFactory(gomock.NewController(t), "")
			mockScopeFactory.ComputeClient.EXPECT().GetFlavor(flavorID).
				Return(&flavors.Flavor{ID: flavorID, Name: "test-flavor", VCPUs: 2, RAM: 4096, Disk: 20}, nil).AnyTimes()

			server := &infrav1alpha1.OpenStackServer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: namespace},
				Spec: infrav1alpha1.OpenStackServerSpec{
					FlavorID:    ptr.To(flavorID),
					Image:       infrav1.ImageParam{ID: ptr.To(imageID)},
					LeaseRef:    &infrav1.ResourceReference{Name: leaseName},
					Ports:       []infrav1.PortOpts{{Network: &infrav1.NetworkParam{ID: ptr.To(networkID)}}},
					ServerGroup: tt.serverGroup,
				},
			}

			_, done, pending, err := ResolveServerSpec(context.TODO(), scope.NewWithLogger(mockScopeFactory, testr.New(t)), clientBuilder.Build(), server)

			if tt.wantReason != "" {
				terminalError := &capoerrors.TerminalError{}
				g.Expect(errors.As(err, &terminalError)).To(BeTrue(), "expected a terminal error, got: %v", err)
				g.Expect(terminalError.Reason).To(Equal(tt.wantReason))
				g.Expect(server.Status.Resolved.FlavorID).To(BeEmpty())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pending).To(Equal(tt.wantPending))
			g.Expect(done).To(Equal(len(tt.wantPending) == 0))
			g.Expect(server.Status.Resolved.FlavorID).To(Equal(tt.wantFlavor))
			g.Expect(server.Status.Resolved.HostReservationID).To(Equal(tt.wantHost))
			g.Expect(server.Status.Resolved.ServerGroupID).To(Equal(tt.wantGroup))
		})
	}
}
