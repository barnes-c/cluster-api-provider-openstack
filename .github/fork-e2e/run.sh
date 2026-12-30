#!/usr/bin/env bash

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# 	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Creates servers through CAPO, with and without a Blazar reservation.

set -o errexit -o nounset -o pipefail

# The openstack client runs as admin. CAPO and ORC use the unprivileged "devstack" cloud.
export OS_CLOUD=devstack-admin

# "lease" alone would select the coordination.k8s.io Lease.
LEASE=leases.openstack.k-orc.cloud

step() {
  echo
  echo "=== $*"
}

create_image() {
  local openstack_name=$1
  kubectl apply -f - <<YAML
apiVersion: openstack.k-orc.cloud/v1alpha1
kind: Image
metadata:
  name: cirros
spec:
  cloudCredentialsRef:
    secretName: openstack-clouds
    cloudName: devstack
  managementPolicy: unmanaged
  import:
    filter:
      name: ${openstack_name}
YAML
}

# create_server NAME FLAVOR_ID [RESERVATION_ID]
# Selects the network by ID, or by the NETWORK_FILTER name if that is set.
create_server() {
  local name=$1 flavor=$2 reservation=${3:-} hints="" network_param="id: ${network}"
  if [[ -n "${NETWORK_FILTER:-}" ]]; then
    network_param="filter: {name: ${NETWORK_FILTER}}"
  fi
  if [[ -n "$reservation" ]]; then
    hints="
  schedulerHintAdditionalProperties:
  - name: reservation
    value:
      type: String
      string: ${reservation}"
  fi
  kubectl apply -f - <<YAML
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: OpenStackServer
metadata:
  name: ${name}
spec:
  identityRef:
    name: openstack-clouds
    cloudName: devstack
  image:
    imageRef:
      name: cirros
  flavorID: "${flavor}"
  sshKeyName: ""
  ports:
  - network:
      ${network_param}${hints}
YAML
}

wait_server_active() {
  kubectl wait "openstackserver/$1" --for=jsonpath='{.status.instanceState}'=ACTIVE --timeout=10m
  openstack server list --all-projects --long
}

delete_server() {
  local servers
  kubectl delete "openstackserver/$1" --timeout=5m
  servers=$(openstack server list --all-projects -f value -c Name)
  if grep -qx "$1" <<<"$servers"; then
    echo "server $1 still exists in OpenStack" >&2
    return 1
  fi
}

# create_lease NAME RESERVATION_JSON
create_lease() {
  local name=$1 reservation=$2 end
  end=$(date -u -d '+3 hours' +%Y-%m-%dT%H:%M:00Z)
  kubectl apply -f - <<YAML
apiVersion: openstack.k-orc.cloud/v1alpha1
kind: Lease
metadata:
  name: ${name}
spec:
  cloudCredentialsRef:
    secretName: openstack-clouds
    cloudName: devstack
  managementPolicy: managed
  resource:
    endDate: "${end}"
    reservations:
    - ${reservation}
YAML
  kubectl wait "${LEASE}/${name}" --for=condition=Available --timeout=5m
}

reservation_field() {
  kubectl get "${LEASE}/$1" -o jsonpath="{.status.resource.reservations[0].$2}"
}

step "Import the image through ORC"
kubectl create secret generic openstack-clouds --from-file=clouds.yaml=/etc/openstack/clouds.yaml
images=$(openstack image list -f value -c Name)
create_image "$(grep -m1 '^cirros.*disk$' <<<"$images")"
kubectl wait images.openstack.k-orc.cloud/cirros --for=condition=Available --timeout=5m
flavor=$(openstack flavor show m1.tiny -f value -c id)

step "Networks as seen by the admin and by the unprivileged user"
openstack network list --long
openstack --os-cloud devstack network list --long
network=$(openstack --os-cloud devstack network list --name private -f value -c ID)

step "Probe: does CAPO find the network by name?"
NETWORK_FILTER=private create_server probe "$flavor"
sleep 20
kubectl get openstackserver/probe -o jsonpath='{.status.conditions[?(@.type=="InstanceReady")]}{"\n"}'
logs=$(kubectl logs -n capo-system deployment/capo-controller-manager --tail=-1)
grep -m5 -A25 'v2.0/networks' <<<"$logs" || echo "no network request in the CAPO log"
kubectl delete openstackserver/probe --timeout=5m

step "A normal server starts and is deleted"
create_server normal "$flavor"
wait_server_active normal
delete_server normal

step "Hand the compute host to Blazar"
openstack reservation host create "$(openstack hypervisor list -f value -c 'Hypervisor Hostname')"

step "A server without a reservation is refused"
create_server no-reservation "$flavor"
kubectl wait openstackserver/no-reservation --for=jsonpath='{.status.instanceState}'=ERROR --timeout=10m
delete_server no-reservation

step "A server starts in a host reservation"
# shellcheck disable=SC2016 # Blazar expands $vcpus
create_lease host-lease '{"host": {"min": 1, "max": 1, "hypervisorProperties": "[\">=\", \"$vcpus\", \"1\"]"}}'
create_server host-reservation "$flavor" "$(reservation_field host-lease id)"
wait_server_active host-reservation
delete_server host-reservation
kubectl delete "${LEASE}/host-lease" --timeout=5m

step "A server starts in an instance reservation"
create_lease instance-lease '{"instance": {"amount": 1, "vcpus": 1, "memoryMB": 512, "diskGB": 1}}'
create_server instance-reservation "$(reservation_field instance-lease flavorID)"
wait_server_active instance-reservation
delete_server instance-reservation
kubectl delete "${LEASE}/instance-lease" --timeout=5m

step "All tests passed"
