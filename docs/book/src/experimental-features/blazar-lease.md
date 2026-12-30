# Blazar Lease

> **Note:** BlazarLease is available in >= 0.16. It requires ORC >= 3.0.

The `BlazarLease` feature flag enables `leaseRef`, which creates machines in capacity that was reserved with [Blazar](https://docs.openstack.org/blazar/latest/).

## Enabling BlazarLease

You can enable `BlazarLease` using the following.

- Environment variable: `EXP_CAPO_BLAZAR_LEASE=true`
- clusterctl.yaml variable: `EXP_CAPO_BLAZAR_LEASE: true`
- --feature-gates argument: `BlazarLease=true`

> **Warning:** CAPO does not start with this feature flag if the installed version of ORC does not provide the `Lease` resource.

To move the `Lease` with `clusterctl move`, label its CRD:

```bash
kubectl label crd leases.openstack.k-orc.cloud clusterctl.cluster.x-k8s.io/move=""
```

## Using a Lease

Create an ORC `Lease` in the namespace of the machines. Its `cloudCredentialsRef` must refer to the same OpenStack project as the `identityRef` of the cluster:

```yaml
apiVersion: openstack.k-orc.cloud/v1alpha1
kind: Lease
metadata:
  name: gpu-lease
spec:
  cloudCredentialsRef:
    secretName: my-cluster-cloud-config
    cloudName: openstack
  managementPolicy: managed
  resource:
    startDate: "2027-03-01T08:00:00Z"
    endDate: "2027-03-08T08:00:00Z"
    reservations:
    - flavorInstance:
        amount: 3
        flavorRef: <orc-flavor-name>
```

Refer to it with `leaseRef`:

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
kind: OpenStackMachineTemplate
metadata:
  name: <cluster-name>-gpu
  namespace: <cluster-name>
spec:
  template:
    spec:
      flavor:
        filter:
          name: <flavor-name>
      leaseRef:
        name: gpu-lease
      ...
```

* CAPO creates the servers once the `Lease` has started. Until then, the `InstanceReady` condition of the machine shows that it waits for the `Lease`.
* CAPO uses the `flavorInstance` reservation of the machine's flavor, or the `instance` reservation with the same vCPUs, memory and disk. If there is none, it uses the `host` reservation. If more than one reservation matches, the machine reports an error.
* Use `flavorInstance` for flavors with special hardware such as GPUs. An `instance` reservation does not include it, and CAPO cannot tell flavors of the same size apart.
* Blazar deletes the servers at the end of the `Lease`. The machines then report the reason `LeaseEnded`, and CAPO does not create the servers again. Do not use a `Lease` for control plane machines of a cluster which has to outlive it.
* A `Lease` without free capacity has no room for an additional machine during a rollout. Set `maxSurge: 0` in the `MachineDeployment` in this case.
* Blazar moves reserved hosts to an availability zone of their own. Do not set a failure domain for machines which use a `host` reservation.
