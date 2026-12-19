# Mount a Tundra export with the NFS CSI driver

Use an existing filesystem PVC and a ready, in-cluster `NFSExport`. The
consumer receives the exported data at the root of its volume. A dynamic
StorageClass would normally create a new subdirectory. This example creates
one static PV per export and a separate consumer PVC in the export namespace.

## Install the driver once per cluster

Check for an existing `nfs.csi.k8s.io` driver first. Skip installation if
your cluster already provides it. Otherwise, a cluster administrator can
install the [upstream chart](https://github.com/kubernetes-csi/csi-driver-nfs/tree/v4.13.6/charts)
as a separate Helm release. The example assumes Linux nodes, the default
kubelet directory and no snapshot controller dependency.

```sh
kubectl get csidriver nfs.csi.k8s.io
# On a cluster without this driver
helm install csi-driver-nfs csi-driver-nfs \
  --repo https://raw.githubusercontent.com/kubernetes-csi/csi-driver-nfs/master/charts \
  --version 4.13.6 --namespace kube-system \
  --set controller.enableSnapshotter=false --wait --timeout 5m
kubectl get csinode -o custom-columns='NODE:.metadata.name,DRIVERS:.spec.drivers[*].name'
```

Each consumer node needs the driver registered, NFSv3 kernel support and
connectivity to the Service on TCP ports 111, 20048 and 2049.
For [NFSv3 locking](../../README.md#nfsv3-locking), also allow TCP 4045
and configure `rpcbind`, `rpc.statd` and callback access on each node.
The renderer copies `nfsvers=3,tcp` from the endpoint for these exports.
The default configuration adds `nolock`.

## Bind a consumer claim

Follow [Export an existing PVC](../../README.md#export-an-existing-pvc)
to create the read-only `reports` export. Use Python 3 with PyYAML and a
kubectl context authorized to read the export and source PVC and create
cluster-scoped PVs and namespaced PVCs. Review the server, share, mount
options and claim names before creating the resources.

```sh
NS=analytics
kubectl -n "$NS" wait --for=condition=Ready nfsexport/reports --timeout=3m
python3 examples/nfs-csi/render.py "$NS" reports reports-nfs > reports-nfs.yaml
cat reports-nfs.yaml
kubectl create -f reports-nfs.yaml
kubectl -n "$NS" wait --for=jsonpath='{.status.phase}'=Bound pvc/reports-nfs --timeout=2m
kubectl -n "$NS" create -f examples/nfs-csi/consumer.yaml
kubectl -n "$NS" wait --for=condition=Ready pod/reports-reader --timeout=3m
kubectl -n "$NS" exec reports-reader -- ls -la /reports
```

The renderer checks the export generation and original PVC UID. It copies
the endpoint and capacity, uses the export UID for the PV and CSI handle,
and pre-binds both resources with an empty storage class. The capacity
is for binding only. The consumer shares the source filesystem's free space.

A read-only export produces a ReadOnlyMany claim. For ReadWriteMany, use
a writable export, remove both `readOnly: true` settings from the consumer
Pod and ensure the client UID can write. Preserve root squash. The PV sets
`mountPermissions: "0"` to skip driver chmod. Avoid `fsGroup` on the
consumer if ownership must remain unchanged. With `nolock`, clients on
different nodes cannot coordinate writes using file locks.

## Writable export with NFSv3 locking

Use this example with a locking-capable controller and a writable
filesystem PVC named `shared-data` in `analytics`. Give the application
UID write access first. Check the [node and callback requirements](../../README.md#nfsv3-locking)
and make sure the default StorageClass can provision a 64Mi recovery PVC
on the source node. Keep the source dedicated to this export.

```sh
NS=analytics
kubectl -n "$NS" get pvc shared-data
kubectl -n "$NS" create -f examples/nfs-csi/locking.yaml
kubectl -n "$NS" wait --for=condition=Ready nfsexport/shared-files --timeout=3m
kubectl -n "$NS" get nfsexport shared-files -o jsonpath='{.status.endpoint}{"\n"}{.status.statePVCName}{"\n"}'
python3 examples/nfs-csi/render.py "$NS" shared-files shared-nfs > shared-nfs.yaml
cat shared-nfs.yaml
```

Confirm `ReadWriteMany`, `nfsvers=3,tcp` without `nolock`, and a nonempty
state PVC name before creating the binding. An older CRD may drop
unknown fields. Upgrade the CRD and controller first if any check fails.

```sh
kubectl create -f shared-nfs.yaml
kubectl -n "$NS" wait --for=jsonpath='{.status.phase}'=Bound pvc/shared-nfs --timeout=2m
```

Use `shared-nfs` in your workload. Keep the recovery PVC separate from
the consumer claim. For cleanup below, substitute `shared-nfs` for
`reports-nfs` and stop your own consumer Pods.

## Cleanup and changes

Stop all consumers before removing the claim. The PV uses `Retain`.
Delete only the resources in the saved manifest, then remove the export
if it is no longer needed. The original PVC and its data remain in place.

```sh
PV=$(kubectl -n "$NS" get pvc reports-nfs -o jsonpath='{.spec.volumeName}')
kubectl -n "$NS" delete pod reports-reader
kubectl -n "$NS" delete pvc reports-nfs
kubectl delete pv "$PV"
```

The static PV is a snapshot of the endpoint and access settings. If the
Service address, export identity, locking mode or access mode changes, drain the clients,
remove the old binding and render a fresh manifest before remounting.
