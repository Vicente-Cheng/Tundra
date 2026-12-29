# Configure and troubleshoot exports

This guide covers the default Deployment-managed mode. For provider-managed
writers, see [Standard HA](standard-ha.md#controller-integration).

## Source and access policies

- You cannot change `spec.source.persistentVolumeClaim.claimName` or
  `spec.exportPath` after creation. For volumes that use `WaitForFirstConsumer`,
  Tundra creates the exporter so Kubernetes can schedule the Pod and bind the PVC.
- `spec.readOnly` defaults to `true` and applies to both the NFS server and
  the Pod's volume mount. `spec.squash` accepts `root` (default) or `all`.
  Updating these settings restarts the exporter. Enabling writes preserves
  the existing POSIX permissions on the volume.
- `spec.service.type` defaults to `ClusterIP`. For `LoadBalancer`, use the
  ingress IP or hostname reported in the export status. Restrict access to
  trusted CIDRs with `spec.service.loadBalancerSourceRanges` and verify that
  your provider enforces it. Allow TCP ports 111, 20048, and 2049 through
  the firewall for those clients.

For cross-client file locks on ClusterIP exports, see [NFSv3 locking](locking.md).

## ArcticWolf client access

ArcticWolf builds with [client filtering](https://github.com/polrstorage/arcticwolf/commit/32a17e64)
require a client list for every export. The Helm setting `exporter.clients`
applies to all exports managed by the controller. Use the client IPs or
CIDRs the server actually sees after network address translation. CSI
mounts usually originate on the nodes. Replace these example addresses
with your trusted clients in the Helm values file.

```yaml
exporter:
  clients: ["192.0.2.7", "2001:db8::/64"]
```

CI and charts packaged with the new exporter use `["*"]` to preserve the
previous host policy. This admits any host that can reach the exporter
from a reserved source port. Restrict access to trusted networks before
exposing a Service. Keep load balancer source ranges and squash settings
in place. Changing this setting rolls out the exporters.

The source chart defaults to `[]` for the legacy `a3d078d` image, which
rejects the new field. An empty list omits the field. Never use an empty
list to deny access. Keep older releases such as v0.1.0-rc2 paired with
their pinned exporter.

## Check recovery after a restart

Use the mounted `reports` share and `NS` from the [quick start](../README.md#export-an-existing-pvc).
Read a file on the client and record its checksum. From the machine with
cluster access, restart the exporter and wait for the rollout to finish.

```sh
ID=$(kubectl -n "$NS" get nfsexport reports -o jsonpath='{.metadata.uid}')
kubectl -n "$NS" rollout restart "deployment/nfs-$ID"
kubectl -n "$NS" rollout status "deployment/nfs-$ID"
```

Read the same file through the original mount and compare its checksum with
the one you recorded.

## Readiness and recovery

- The `Ready` condition in `status.conditions` tracks the exporter, Service
  endpoint, and address for the current generation. If the reason stays at
  `ExporterPending`, run
  `kubectl -n "$NS" describe pod -l "storage.polr.io/export-uid=$ID"`
  with the export UID from the restart example. Check scheduling and volume
  attachment events, then review the exporter logs.
- Tundra stores the file handle signing key in a Secret. Back up the
  Secret (`nfs-<NFSExport UID>`) with its export identity.
  If the key is lost, Tundra reports `HandleKeyLost` and stops the exporter.
  Restore the original key with the correct owner reference, or recreate
  the NFSExport and remount the share on each client.
- Tundra stops the exporter if the PVC disappears, starts terminating, or
  changes UID. Pods reference claims by name, and Kubernetes does not check
  the original UID while the controller is offline. Before reusing a claim
  name, unmount the share, delete the export, and wait for the old Pod to exit.
