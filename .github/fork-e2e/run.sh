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

# create_flavor NAME
create_flavor() {
  kubectl apply -f - <<YAML
apiVersion: openstack.k-orc.cloud/v1alpha1
kind: Flavor
metadata:
  name: $1
spec:
  cloudCredentialsRef:
    secretName: openstack-clouds
    cloudName: devstack
  managementPolicy: unmanaged
  import:
    filter:
      name: $1
YAML
}

# create_server NAME FLAVOR_ID [LEASE]
create_server() {
  local name=$1 flavor=$2 lease=${3:-} lease_ref=""
  if [[ -n "$lease" ]]; then
    lease_ref="
  leaseRef:
    name: ${lease}"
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
      filter:
        name: fork-e2e${lease_ref}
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

# create_lease NAME RESERVATIONS_JSON START END
create_lease() {
  local name=$1 reservations=$2 start=$3 end=$4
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
    startDate: "$(date -u -d "$start" +%Y-%m-%dT%H:%M:00Z)"
    endDate: "$(date -u -d "$end" +%Y-%m-%dT%H:%M:00Z)"
    reservations: ${reservations}
YAML
}

# server_field NAME JSONPATH
server_field() {
  kubectl get "openstackserver/$1" -o jsonpath="{$2}"
}

# lease_field NAME JSONPATH
lease_field() {
  kubectl get "${LEASE}/$1" -o jsonpath="{$2}"
}

assert_equal() {
  echo "got '$1', want '$2'"
  [[ -n "$1" && "$1" == "$2" ]]
}

step "Import the image through ORC"
kubectl create secret generic openstack-clouds --from-file=clouds.yaml=/etc/openstack/clouds.yaml
images=$(openstack image list -f value -c Name)
create_image "$(grep -m1 '^cirros.*disk$' <<<"$images")"
kubectl wait images.openstack.k-orc.cloud/cirros --for=condition=Available --timeout=5m
flavor=$(openstack flavor show m1.tiny -f value -c id)

# The "private" network of this DevStack belongs to the admin project, so the unprivileged user cannot see it.
step "Create a network in the unprivileged project"
openstack --os-cloud devstack network create fork-e2e
openstack --os-cloud devstack subnet create --network fork-e2e --subnet-range 192.168.100.0/24 fork-e2e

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
create_lease host-lease '[{"host": {"min": 1, "max": 1, "hypervisorProperties": "[\">=\", \"$vcpus\", \"1\"]"}}]' "+1 minute" "+3 hours"
create_server host-reservation "$flavor" host-lease
wait_server_active host-reservation
assert_equal "$(server_field host-reservation .status.resolved.hostReservationID)" "$(lease_field host-lease '.status.resource.reservations[0].id')"
assert_equal "$(server_field host-reservation .status.resolved.flavorID)" "$flavor"
delete_server host-reservation
kubectl delete "${LEASE}/host-lease" --timeout=5m

step "A server starts in the reservation which matches its flavor"
create_lease two-sizes '[{"instance": {"amount": 1, "vcpus": 1, "memoryMB": 256, "diskGB": 1}}, {"instance": {"amount": 1, "vcpus": 1, "memoryMB": 512, "diskGB": 1}}]' "+1 minute" "+3 hours"
create_server matching-reservation "$flavor" two-sizes
wait_server_active matching-reservation
assert_equal "$(server_field matching-reservation .status.resolved.flavorID)" "$(lease_field two-sizes '.status.resource.reservations[?(@.memoryMB==512)].flavorID')"
delete_server matching-reservation
kubectl delete "${LEASE}/two-sizes" --timeout=5m

step "A server starts in the reservation of its flavor, not of another flavor with the same size"
openstack flavor create --ram "$(openstack flavor show m1.tiny -f value -c ram)" --disk 1 --vcpus 1 same-size
create_flavor m1.tiny
create_flavor same-size
create_lease two-flavors '[{"flavorInstance": {"amount": 1, "flavorRef": "same-size"}}, {"flavorInstance": {"amount": 1, "flavorRef": "m1.tiny"}}]' "+1 minute" "+3 hours"
create_server flavor-reservation "$flavor" two-flavors
wait_server_active flavor-reservation
want=$(kubectl get "${LEASE}/two-flavors" -o json |
  jq -r --arg id "$flavor" '.status.resource.reservations[] | select((.resourceProperties | fromjson | .id) == $id) | .flavorID')
assert_equal "$(server_field flavor-reservation .status.resolved.flavorID)" "$want"
delete_server flavor-reservation
kubectl delete "${LEASE}/two-flavors" --timeout=5m

step "A server waits for the start of its lease"
create_lease short-lease '[{"instance": {"amount": 1, "vcpus": 1, "memoryMB": 512, "diskGB": 1}}]' "+3 minutes" "+6 minutes"
create_server short-lived "$flavor" short-lease
kubectl wait openstackserver/short-lived --for=jsonpath='{.status.conditions[?(@.type=="InstanceReady")].message}'='Waiting for server dependencies to be resolved: [Lease]' --timeout=1m
wait_server_active short-lived

step "The end of the lease is reported"
kubectl wait openstackserver/short-lived --for=jsonpath='{.status.conditions[?(@.type=="InstanceReady")].reason}'=LeaseEnded --timeout=10m
assert_equal "$(server_field short-lived .status.instanceState)" DELETED
delete_server short-lived
kubectl delete "${LEASE}/short-lease" --timeout=5m

step "A server is not created after the end of its lease"
create_lease ended-lease '[{"instance": {"amount": 1, "vcpus": 1, "memoryMB": 512, "diskGB": 1}}]' "+1 minute" "+2 minutes"
kubectl wait "${LEASE}/ended-lease" --for=condition=Available --timeout=5m
sleep 90
create_server too-late "$flavor" ended-lease
kubectl wait openstackserver/too-late --for=jsonpath='{.status.conditions[?(@.type=="InstanceReady")].reason}'=LeaseEnded --timeout=2m
delete_server too-late
kubectl delete "${LEASE}/ended-lease" --timeout=5m

step "All tests passed"
