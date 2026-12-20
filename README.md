# Tundra

Tundra exports an existing Kubernetes PersistentVolumeClaim (PVC) over NFSv3.
Create an `NFSExport` in the same namespace as the PVC. Tundra runs a dedicated
[ArcticWolf](https://github.com/polrstorage/arcticwolf) Pod for each export,
provides a stable Service address, and stores the file handle signing key in a
Secret. Deleting the export leaves the PVC and its data intact.

## Install with Helm

Use Helm 3.8 or later with OCI support, Linux amd64 nodes, and a kubeconfig
that allows you to create CRDs and ClusterRoles. Install one controller release
per cluster. It watches all namespaces.

### Install a published chart

Choose a version from [GitHub Releases](https://github.com/Vicente-Cheng/Tundra/releases).
The examples use `0.3.0-rc2` as a placeholder. Substitute an available
version. Use the [upgrade procedure](#upgrade-or-uninstall) for an existing
installation. A published chart includes the CRD, RBAC and
both tested images pinned by digest. Helm pulls it directly from GHCR.

```sh
CHART=oci://ghcr.io/vicente-cheng/charts/tundra
VERSION=0.3.0-rc2
helm install tundra "$CHART" --version "$VERSION" \
  --namespace tundra-system --create-namespace --wait --timeout 3m
kubectl -n tundra-system get deployment tundra
```

For a private chart, run `helm registry login ghcr.io` with a token that can
read packages. The cluster also needs access to both container images.
If you prefer to verify the archive locally, download `tundra-<version>.tgz`
and `SHA256SUMS` from the same GitHub Release. Run `sha256sum -c SHA256SUMS`
in the download directory and pass the verified file to Helm in place of
`"$CHART" --version "$VERSION"`.

### Install from source

Run the following commands from the repository root.

For a Linux amd64 development cluster, use the published controller and
ArcticWolf images. After the first successful publication, resolve both
`head` tags to digests before installing. This makes Helm roll out a new
controller when the image changes, even with `IfNotPresent`.

```sh
CONTROLLER_REPO=ghcr.io/vicente-cheng/tundra-controller
DIGEST=$(docker buildx imagetools inspect "$CONTROLLER_REPO:head" | awk '$1 == "Digest:" {print $2}')
CONTROLLER_IMAGE="$CONTROLLER_REPO@${DIGEST:?Unable to resolve the controller image}"
ARCTICWOLF_IMAGE=$(ci/exporter-image.sh)
# Replace this example with the client network seen by ArcticWolf.
CLIENT_NETWORK=192.0.2.0/24
```

The first GHCR publication may be private. For anonymous pulls, a maintainer
must make the controller package public in GitHub Packages. For private
access, log in to GHCR before resolving digests and configure pull secrets
on the cluster. You can also copy the full controller reference from the
[CI run summary](https://github.com/Vicente-Cheng/Tundra/actions/workflows/ci.yml).

If your test nodes already have the chart's default images
(`tundra-controller:v0.1.0` and `arcticwolf:a3d078d`), omit both
image overrides during installation. Also omit the `exporter.clients`
override for this legacy exporter and for the local build below.

#### Build the images locally (optional)

To build both images, replace `IMAGE_REPO` with your registry path. Build the
controller with the Dockerfile in this repository and ArcticWolf with its
upstream Earthly target. Use the same architecture as your cluster nodes.

```sh
export IMAGE_REPO=registry.example.com/storage
export CONTROLLER_IMAGE="$IMAGE_REPO/tundra-controller:v0.1.0"
export ARCTICWOLF_IMAGE="$IMAGE_REPO/arcticwolf:a3d078d"

docker build -t "$CONTROLLER_IMAGE" .
docker push "$CONTROLLER_IMAGE"

git clone https://github.com/polrstorage/arcticwolf /tmp/arcticwolf-build
git -C /tmp/arcticwolf-build checkout a3d078d43bfa40c896fb5fc602f3140a1df58771
make -C /tmp/arcticwolf-build image IMAGE_REPO="$IMAGE_REPO" IMAGE_TAG=a3d078d
docker push "$ARCTICWOLF_IMAGE"
```

For a private registry, set `controller.imagePullSecrets: [{name: regcred}]` in
your Helm values. The exporter runs in the PVC's namespace. Configure the pull
secret on the default ServiceAccount in that namespace.

#### Install the local chart

```sh
helm upgrade --install tundra ./charts/tundra \
  --namespace tundra-system --create-namespace \
  --set-string controller.image="$CONTROLLER_IMAGE" \
  --set-string exporter.image="$ARCTICWOLF_IMAGE" \
  --set-string "exporter.clients[0]=$CLIENT_NETWORK" \
  --wait --timeout 3m
kubectl -n tundra-system get deployment tundra
```

## Export an existing PVC

Use a filesystem that supports Linux kernel file handles, such as ext4 or XFS.
The namespace must allow the exporter to run as root with `DAC_READ_SEARCH`.
If a Pod already mounts a ReadWriteOnce (RWO) volume, the exporter must run
on the same node. For ReadWriteOncePod (RWOP), release the volume first.

Only grant permission to create exports to users you trust to share PVC data
in that namespace.

### Create the export

Set `NS` and `CLAIM` to the namespace and name of a PVC that contains data.
This example creates a read-only export named `reports` with root squash and
a ClusterIP Service. The last command prints the mount endpoint.

```sh
NS=analytics
CLAIM=reports-data
kubectl -n "$NS" get pvc "$CLAIM"
sed "s/claimName: reports-data/claimName: $CLAIM/" config/samples/storage_v1alpha1_nfsexport.yaml |
  kubectl -n "$NS" create -f -
kubectl -n "$NS" wait --for=condition=Ready nfsexport/reports --timeout=3m
kubectl -n "$NS" get nfsexport reports -o jsonpath='{.status.endpoint}{"\n"}'
```

### Mount from a Kubernetes Pod

Use the [static NFS CSI example](examples/nfs-csi/) to expose the existing
data through a separate ReadOnlyMany or ReadWriteMany claim. Install the
upstream driver independently. Tundra needs no extra PV permissions.

### Mount the share

On a Linux client that can reach the ClusterIP, install `nfs-utils` or
`nfs-common`. Replace the example IP with the `server` address from the
previous command. The command below assumes the default locking mode.
Use the options in `status.endpoint.mountOptions` for your export.

```sh
SERVER='10.96.0.10'  # Replace with status.endpoint.server
sudo mkdir -p /mnt/nfsexport-test
sudo mount -t nfs -o ro,nfsvers=3,tcp,nolock "$SERVER:/reports" /mnt/nfsexport-test
ls /mnt/nfsexport-test
```

### File locking across clients

Tundra defaults to `nolock`. For cross-client exclusion, configure
[NFSv3 locking](#nfsv3-locking) before mounting the export.

With NFSv3 `nolock`, two clients can both successfully acquire an exclusive
`flock()` or POSIX `fcntl()` lock on the same file. This applies to Pods
using a ReadWriteMany claim on different nodes. Applications that depend
on these locks for mutual exclusion risk lost updates or data corruption.
Use a single writer or give each writer separate files. Keep workloads
that need distributed file locks off these mounts.

The kind suite checks this limitation on the two direct worker mounts.
E32 tests `flock()` and E33 tests `fcntl(F_SETLK)`. A separate process
must fail to take the lock on the holder's mount, succeed on the other
client, and succeed locally once the holder closes the file. Both clients
check the same random file contents before attempting a lock.

### Check recovery after a restart

Read a file on the client and record its checksum. From the machine with
cluster access, restart the exporter and wait for the rollout to finish.

```sh
ID=$(kubectl -n "$NS" get nfsexport reports -o jsonpath='{.metadata.uid}')
kubectl -n "$NS" rollout restart "deployment/nfs-$ID"
kubectl -n "$NS" rollout status "deployment/nfs-$ID"
```

Read the same file through the original mount and compare its checksum with
the one you recorded.

## Upgrade or uninstall

### Upgrade to a locking-capable release

Helm installs CRDs on the first install and skips them on upgrade. Apply
the CRD from the same chart version before upgrading the controller. An
export created with v0.2 keeps `nfsvers=3,tcp,nolock` and needs no recovery
storage until you explicitly enable locking. Review any staged requests
with `locking.enabled: true` before upgrading a development build.

Review custom values, especially client restrictions and old image
overrides. Use the new chart's paired images. Avoid `--reuse-values`,
which can carry forward older image defaults. If you supply a new values
file, include every site-specific setting you need. The published client
default `["*"]` allows all reachable clients using reserved ports.

```sh
CHART=oci://ghcr.io/vicente-cheng/charts/tundra
VERSION=0.3.0-rc2  # Replace with the target release
helm get values tundra -n tundra-system
kubectl get nfsexports -A
helm show crds "$CHART" --version "$VERSION" | kubectl apply -f -
kubectl explain nfsexport.spec.locking
helm upgrade tundra "$CHART" --version "$VERSION" -n tundra-system --wait
kubectl -n tundra-system rollout status deployment/tundra
kubectl get nfsexports -A
```

On the first `kubectl apply`, a warning about adding the missing
last-applied annotation is expected for a Helm-installed CRD. For a
source installation, use `kubectl apply -f charts/tundra/crds/` and
repeat the local chart installation with the desired image references.
If another tool manages your CRDs, update the schema through that tool.

### Change locking mode or roll back

Before changing modes, stop all writers and unmount every consumer.
For CSI, [remove the static binding](examples/nfs-csi/README.md#cleanup-and-changes)
while keeping the NFSExport and its source PVC. Check the
[locking prerequisites](#nfsv3-locking) before enabling NLM.

```sh
NS=analytics
EXPORT=reports
kubectl -n "$NS" patch nfsexport "$EXPORT" --type=merge -p '{"spec":{"locking":{"enabled":true}}}'
GEN=$(kubectl -n "$NS" get nfsexport "$EXPORT" -o jsonpath='{.metadata.generation}')
kubectl -n "$NS" wait --for="jsonpath={.status.observedGeneration}=$GEN" "nfsexport/$EXPORT" --timeout=3m
kubectl -n "$NS" wait --for=condition=Ready "nfsexport/$EXPORT" --timeout=3m
kubectl -n "$NS" get nfsexport "$EXPORT" -o jsonpath='{.status.endpoint}{"\n"}{.status.statePVCName}{"\n"}'
```

Expect `nfsvers=3,tcp` and a state PVC name. Regenerate the CSI manifest
or mount with the new options before restarting clients. To return to
`nolock`, drain again, repeat the patch with `false` and verify that
`nolock` returns. Tundra retains the state PVC.

Before rolling back to a pre-NLM controller, disable locking on every
export and keep clients drained until rollback completes. Helm rollback
leaves the upgraded CRD in place. Keep the recovery claims and signing
Secrets. Deleting the CRD deletes all NFSExport objects.

### Uninstall

Uninstalling the controller leaves the CRD, existing NFSExport resources, and
exporters in place. To stop sharing the example PVC, first run
`sudo umount /mnt/nfsexport-test` on each client. Then delete the export,
verify that the PVC still exists, and uninstall the controller.

```sh
kubectl -n "$NS" delete nfsexport reports
kubectl -n "$NS" get pvc "$CLAIM"
helm uninstall tundra -n tundra-system
```

## Configure and troubleshoot exports

### Source and access policies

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

### NFSv3 locking

Starting with the v0.3 release line, set `spec.locking.enabled` to `true`
on a ClusterIP export to use the
NFSv3 Network Lock Manager (NLM). The default is `false`. Use a Tundra
controller with NLM serving support and an ArcticWolf image with
[lock recovery](https://github.com/polrstorage/arcticwolf/pull/113).
The legacy `arcticwolf:a3d078d` image lacks this support. Configure
[`exporter.clients`](#arcticwolf-client-access) for the client nodes.

The [writable CSI example](examples/nfs-csi/README.md#writable-export-with-nfsv3-locking)
uses a dedicated source PVC and requests managed recovery storage.

Tundra opens TCP 4045 on the Service and uses its ClusterIP as the
server identity for restart notifications. ArcticWolf sends those notices
as soon as it starts listening. To let existing clients reclaim locks
immediately, only locking-enabled Services publish Pod addresses before
the readiness probes finish. An unprivileged init container runs
`sleep 3` from the ArcticWolf image to allow the new Pod address to
propagate before notifications. This delay cannot guarantee that every
node has updated its routes. All Service ports can receive traffic during
startup. Wait for the NFSExport to become Ready before mounting. Tundra
checks the rollout and requires a serving, non-terminating endpoint.

Mount the ClusterIP with
`nfsvers=3,tcp`. The static CSI example takes these options from the
endpoint. Each Linux client node needs `rpcbind` and `rpc.statd` running.
Preserve client addresses without SNAT and allow the exporter to reach TCP
111 and the port registered by `rpc.statd` on each node. A ready exporter
cannot verify these callbacks. A failed status monitor check can cause
`ENOLCK` on the first lock.

**Drain and unmount all clients before changing locking mode.** The
exporter restarts. Wait for the current generation to become Ready, then
recreate static CSI bindings and remount with the new options. Existing
mounts keep their original locking behavior. On upgrade, previously staged
exports with `enabled: true` can begin serving automatically.

Choose one storage option under `spec.locking.state`.

- Omit `state` to create a ReadWriteOnce filesystem PVC named
  `nfs-<export UID>-state` in the export namespace. The request defaults
  to `64Mi` and the cluster default StorageClass. Set `size` and
  `storageClassName` to override these values before creation. Tundra
  leaves existing PVC specs unchanged.
- Set only `existingClaim` to use a dedicated writable filesystem PVC
  in the same namespace. Keep it separate from the source and all other
  exports. Tundra waits for the named PVC and never creates it.

The controller records `status.statePVCName` and `status.statePVCUID` even
for pending claims. A StorageClass with `WaitForFirstConsumer` may leave the
claim pending until the exporter Pod is scheduled. Both PVCs must be
mountable on the same node. The exporter mounts recovery storage at
`/var/lib/arcticwolf` outside the share, writable even for read-only
exports. Persistent state alone does not guarantee cross-node recovery.

If a pinned PVC disappears
or its UID changes, Tundra reports `StatePVCLost` or `StatePVCReplaced` and
stops the exporter to prevent use of empty recovery storage. Restore the original selection
if you see `StatePVCChanged`.

Disabling locking keeps the recorded identity. Deleting the NFSExport
leaves both PVCs in place. Check for dependent clients and back up recovery
records before manually removing a retained claim. The Helm ClusterRole
adds PVC creation permission across namespaces. Restrict who can create
or update exports and apply storage quotas where appropriate.

### ArcticWolf client access

ArcticWolf builds with [client filtering](https://github.com/polrstorage/arcticwolf/commit/32a17e64)
require a client list for every export. The Helm setting `exporter.clients`
applies to all exports managed by the controller. Use the client IPs or
CIDRs the server actually sees after network address translation. CSI
mounts usually originate on the nodes. For example, in a Helm values file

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

### Readiness and recovery

- The `Ready` condition in `status.conditions` tracks the exporter, Service
  endpoint, and address for the current generation. If the reason stays at
  `ExporterPending`, run
  `kubectl -n "$NS" describe pod -l "storage.polr.io/export-uid=$ID"`
  with the export UID from the restart example. Check scheduling and volume
  attachment events, then review the exporter logs.
- Back up the signing Secret (`nfs-<NFSExport UID>`) with its export identity.
  If the key is lost, Tundra reports `HandleKeyLost` and stops the exporter.
  Restore the original key with the correct owner reference, or recreate
  the NFSExport and remount the share on each client.
- Tundra stops the exporter if the PVC disappears, starts terminating, or
  changes UID. Pods reference claims by name, and Kubernetes does not check
  the original UID while the controller is offline. Before reusing a claim
  name, unmount the share, delete the export, and wait for the old Pod to exit.

## Contributing

See the [contributor guide](CONTRIBUTING.md) for local development and
pull request checks, [testing](docs/testing.md) for the NFS test matrix
and [releases](docs/releases.md) for chart and image publication.
