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

## Development

Use Go 1.24 and Kubebuilder v4. After changing API or RBAC markers, run
`make generate manifests` and commit the generated files, including the chart
updates. `make test` runs envtest with Kubernetes 1.37.

```sh
make generate manifests build test
helm lint --strict charts/tundra
helm template tundra charts/tundra --namespace tundra-system --include-crds
```

### Controller image publication

CI builds a Linux amd64 controller and imports the image archive into k3s.
After the CSI and direct NFS tests pass, a separate job loads that archive,
checks the revision label, pushes the image to `ghcr.io/<owner>/tundra-controller`, and pulls it
back by digest to verify its image ID. Only the publish job has
`packages: write`. The workflow uses the repository's `GITHUB_TOKEN`.

| Event | Controller image tags |
| --- | --- |
| Push to `main`, manual CI on `main`, or daily CI at 03:17 Taipei time | `sha-<full commit SHA>` and `head` if the revision is still current |
| Push a version tag such as `v1.2.3` or `v1.2.3-rc.1` | The matching version tag only |
| Pull request | Test publication against a temporary registry on the runner. No GHCR push. |

### Publish a release

A maintainer chooses the version and pushes a **new Git tag** on a tested
commit. Regular main pushes, schedules and manual runs publish development
images only. A tag such as `v0.1.0-rc.1` creates a prerelease. Use a separate
tag such as `v0.1.0` for the stable release. Use SemVer without build metadata.
To publish from the command line, use the release repository as `origin`.

```sh
git fetch origin main
git log -1 --oneline origin/main
TAG=v0.1.0-rc.1
git tag -a "$TAG" origin/main -m "Tundra $TAG"
git push origin "refs/tags/$TAG"
```

You can also use **Draft a new release** on GitHub. Create a **new tag**
on the tested commit, select **Set as a pre-release** for a release candidate
such as `v0.1.0-rc2`, and publish. The tag creation triggers CI. Editing an
existing release does not trigger another run.

For the command-line example, [CI](.github/workflows/ci.yml) performs these steps.

1. Run the controller, lint, Helm and single-node NFS checks. The release
   uses the ArcticWolf digest resolved from `head` for this run.
2. Publish the tested controller as `ghcr.io/vicente-cheng/tundra-controller:v0.1.0-rc.1`
   and verify its digest. The `head` tag stays unchanged.
3. Stage a copy of the chart with version `0.1.0-rc.1`, appVersion
   `v0.1.0-rc.1` and both image digests. Run Helm lint and render checks,
   push to `oci://ghcr.io/vicente-cheng/charts`, then pull
   `charts/tundra` back and compare the archive. The source chart is unchanged.
4. Create a GitHub prerelease with generated notes, the install command,
   both image references, `tundra-0.1.0-rc.1.tgz` and `SHA256SUMS`.
   Stable tags follow the same process without the prerelease flag.

If GitHub already has a published release for the tag, CI preserves its
title, notes and prerelease setting. It adds the install instructions and
image references once, checks existing assets byte for byte and uploads
only missing files. A conflicting file stops the job before any uploads.
If the release is still a draft, publish it and rerun the failed job.

Only the package job needs `packages: write`. The GitHub Release job has
`contents: write` and runs after the package job succeeds. Both use the
built-in `GITHUB_TOKEN`. After the first release, check the chart and image
package visibility separately before advertising anonymous installs.

If a step fails, inspect the run and rerun failed jobs while the artifacts
are available. A retry verifies existing versions and refuses to replace
different content. If the source or image digests must change, publish a new
version. Pull requests test the OCI round trip in a temporary registry and
simulate GitHub release creation and retries with a local GitHub CLI stub.

### Verify a published release

After the GitHub Release job succeeds, [Verify release](.github/workflows/verify-release.yml)
runs on a fresh Ubuntu VM with read-only repository access. It downloads the
public chart and checksum from GitHub, pulls the same version from GHCR
without logging in, and compares the archives byte for byte. It checks the
chart version, Git revision, controller tag digest and ArcticWolf digest.
For a new release, the ArcticWolf digest must match the pre-publication run.

The job installs the verified OCI archive on a fresh k3s cluster with the
chart's default images and runs the CSI and direct NFS suites. Starting
with 0.3.0 prereleases, it also checks state storage, lock exclusion and
reclaim after an exporter restart (E34–E36). This catches
missing permissions for public pulls and failures in the published package. A failed check
leaves the release and packages in place.

To repeat the check, open [Verify release](https://github.com/Vicente-Cheng/Tundra/actions/workflows/verify-release.yml),
choose **Run workflow** on `main` and enter a published tag such as
`v0.1.0-rc2`. This runs the current tests against that version without
publishing anything. Pull requests that change the verification workflow,
its script or the shared end-to-end runner test the most recent published
release, including prereleases, when one is available.

### Pull request checks

GitHub Actions checks the controller, generated files, Helm chart, and
single-node NFSv3 behavior on pull requests, pushes to `main`, and manual
runs. For each non-merge commit in a pull request, CI also checks the
`type(scope): subject` format, a short body, and the author's DCO sign-off.
It warns if the body reaches 100 characters.

On Linux amd64, run these commands to use the same tool versions as CI.

```sh
ci/install-tool.sh golangci-lint
ci/install-tool.sh helm
ci/install-tool.sh kubeconform
make lint
PATH="$PWD/bin:$PATH" ci/check-chart.sh
```

### End-to-end NFS tests on Linux

Use a fresh, disposable Ubuntu 24.04 amd64 VM with loop devices, ext4, and
kernel NFSv3 client support. Run as a regular user with passwordless sudo.
Install Docker, Go, Make, Git, Python 3 with PyYAML, and the Helm version
used in CI. The setup script installs k3s and system packages and mounts a test disk. Discard
the VM after testing.

```sh
ci/setup-k3s.sh
PATH="$PWD/bin:$PATH" KUBECONFIG="$PWD/bin/kubeconfig" make test-e2e
```

On k3s and kind, the runner installs the upstream NFS CSI chart 4.13.6
as a separate release using a verified archive and digest-pinned images. It runs the
[static CSI example](examples/nfs-csi/) before the direct mount tests
because E13 uninstalls Tundra. The driver stays on the disposable VM.

Each run resolves `ghcr.io/polrstorage/arcticwolf:head` once and records the
digest in `bin/e2e-logs/image.txt`. All tests use that digest and a controller
built from the current checkout. If a run fails, download the `e2e-nfs`
artifact from GitHub Actions for NFSExport status, events, and Pod logs.

| Tests | What they verify |
| --- | --- |
| E01–E04 | A Pod seeds the PVC. A Linux client mounts the share, verifies the checksum, and confirms that the read-only export rejects writes. |
| E05–E08 | Access updates take effect, root and all squash map UIDs correctly, and two PVCs keep their data separate. |
| E09–E10 | Direct I/O through the same open file descriptor succeeds after exporter and controller restarts. |
| E11–E13 | Deleting an export removes its child resources and preserves the PVC UID and data. Uninstalling the chart preserves the CRD, the other export, and the source data. |
| E20–E23 | Check CSI registration, bind the example PV/PVC, verify the original bytes in a Pod and reject writes on a read-only mount. |
| E24–E26 | Write through a ReadWriteMany claim, check the data directly on the original PVC and share it between two Pods. |
| E31 | Release the retained PV and verify the source PVC UID and both checksums after deleting the export. |
| E34 | Bind a managed state PVC, disable locking, check Service ports and mount options, and verify PVC retention. |
| E35 | Use an existing state PVC and verify that CSI clients exclude competing `flock` and `fcntl` locks until release. |
| E36 | Verify NLM reclaim through CSI and a direct mount after replacing the exporter on the same node. |
| E37 | Upgrade a v0.2.0-rc1 export with an open file, verify the original nolock endpoint, then enable and disable locking. |
| E38 | Verify remote CSI lock recovery across exporter replacements on two independent Linux kernels. |

E34–E36 run against the source chart and published charts from 0.3.0
prereleases onward. Published 0.1.x and 0.2.x charts retain the original
21 k3s tests.

#### Lock recovery after an exporter restart

E36 keeps a CSI Pod's two file descriptors open across a Recreate rollout
of the Tundra-managed exporter. The holder takes each lock once. A second
CSI Pod and a direct Linux mount must see both locks as busy before the
rollout and after the grace period, then acquire them after release.

On k3s, the clients share a kernel lock table. To verify recovery on the
server, the test reads the replacement Pod's ArcticWolf grace-period log.
It requires all recorded clients to be notified (one on k3s, two on kind),
two granted reclaims and zero refusals. The test also checks that the
endpoint, source and state PVC identities, and signing key digest stay
the same. This covers a planned restart on the same node. Node loss and
storage migration remain untested.

The [standalone recovery test](ci/nlm/) separately checks ArcticWolf
metrics with a pinned image and no Tundra controller.

#### Independent kernel recovery

[NLM stability](.github/workflows/nlm-stability.yml) runs E38 daily at
04:15 Taipei time, on manual dispatch and on changes to its test inputs.
Both jobs verify the published v0.3.0-rc2 archive against its pinned SHA-256
checksum. The baseline uses the chart defaults. The comparison job overrides
only the exporter with the resolved ArcticWolf head digest. Each job keeps
one holder running through ten consecutive exporter replacements.

The runner hosts the exporter and both probes. An Ubuntu VM holds the locks
across a private TAP link. Each node has its own kernel and rpc.statd.
E38 checks the boot IDs, early endpoint publication and the three-second
init delay. Each replacement must notify two clients, grant both reclaims,
refuse none and exclude both probes after grace. Both probes must succeed
after release. A failed cycle stops the run. Setup failures provide no
recovery evidence.

Ten replacements exercise Pod IP rotation beyond the four addresses that
ArcticWolf can record per client. RC2 includes the
[stale address fix](https://github.com/polrstorage/arcticwolf/pull/121).
The job summary reports time spent on rollout and reclaim checks, holder
identity verification, the CSI probe and the direct mount probe. The total
includes test overhead and cannot be used to measure NFS downtime.

To repeat E38 on two disposable Linux machines, use a fresh k3s cluster
with local-path storage, routable node IPs and NFS client support. Start
rpcbind and rpc-statd on both machines. From the storage node, follow the
k3s test prerequisites above and run the following with node names matching
their Kubernetes hostname labels. The script installs Tundra and the CSI
driver. Discard the cluster after testing.

```bash
helm pull oci://ghcr.io/vicente-cheng/charts/tundra --version 0.3.0-rc2
unset TUNDRA_EXPORTER_IMAGE
TUNDRA_STORAGE_NODE=storage TUNDRA_HOLDER_NODE=client TUNDRA_RECOVERY_ROUNDS=10 \
  TUNDRA_RELEASE_CHART="$PWD/tundra-0.3.0-rc2.tgz" ci/e2e.sh
```

To test head with the same controller, add
`export TUNDRA_EXPORTER_IMAGE="$(ci/exporter-image.sh)"` after the `unset` line.

### Nightly NFS matrix

[Nightly NFS](.github/workflows/nightly.yml) runs daily at 04:00 Taipei time
(20:00 UTC), on manual dispatch, and on pull requests that change the workflow,
cluster setup, or end-to-end tests. It resolves the ArcticWolf head tag once
and uses the same digest across all four jobs. A failure in one job leaves
the others running.

The nightly k3s jobs track the [stable Kubernetes release](https://dl.k8s.io/release/stable.txt)
(N) and the two preceding minor versions. Each run selects the latest stable
patch from each [k3s channel](https://update.k3s.io/v1-release/channels) and
uses the corresponding `1.<minor>.0` envtest assets. If the newest channel
is not available yet, CI warns and uses the previous minor as N. Missing
versions within the window fail the run. Run `python3 ci/kubernetes_matrix.py`
to see the current selection. The workflow summary records the exact versions.

The regular CI jobs use fixed Kubernetes 1.37 versions. The multi-node job
uses the node image pinned by digest in `ci/kind-image` independently of the
rolling k3s matrix.

| Cluster | Kubernetes | Coverage |
| --- | --- | --- |
| Single-node k3s | N, N-1, N-2 | Controller tests with the matching envtest minor version, E01–E13, E20–E26, E31 and E34–E36 |
| kind with two workers | 1.37.0 | E14–E19 and E32–E33 on worker networks, E27–E30 with CSI consumer Pods and E34–E36 |

The newest k3s job also runs E37. It checks the SHA-256 of the published
v0.2.0-rc1 archive, installs that version, and upgrades to a local
`0.3.0-dev` chart with the preloaded controller and resolved ArcticWolf
image. The other jobs exercise fresh installs. No candidate is published.

Each k3s job installs a cluster directly on its own GitHub-hosted Ubuntu VM.
The multi-node job runs two kind workers on a separate VM. Both workers
share that VM's Linux kernel. Each worker has its own network namespace
and ext4 storage directory. The runner uses `nsenter` to
mount the Service through each worker's network. This exercises cross-node
routing and PVC placement. For CSI tests, kubelet mounts one RWX claim
into Pods scheduled on different workers. These tests check separate
node plugins and network paths. They do not simulate independent host
failures.

| Tests | What they verify |
| --- | --- |
| E14–E15 | The exporter runs on the node that first mounted the RWO claim. Both workers can read the seeded data. |
| E16 | Each client writes a separate 16 MiB file and verifies the peer's file by SHA-256. |
| E17 | A client writes through one descriptor during exporter replacement. The other client checks the complete sequence after recovery. |
| E18 | A Helm upgrade of the same chart changes the controller pull policy and rolls out the manager. A new export generation reconciles while the original file handle stays usable. |
| E19 | Three more create/delete cycles clean up child resources and preserve the PVC UID and original data. |
| E27–E28 | Two Pods on different workers share one static CSI claim, compare checksums and exchange a new file after exporter replacement. |
| E29–E30 | A consumer moves to the other worker. After CSI node plugin replacement, a new Pod mounts the claim on the vacated worker and writes data visible to its peer. |

To reproduce a job, use a fresh VM as described above. Copy the full image
reference from the workflow summary or the job's `image.txt` artifact into
`TUNDRA_EXPORTER_IMAGE` and export it. Leave it unset to resolve the latest
head image. Install Helm with `ci/install-tool.sh helm`, then set the paths.

```sh
export PATH="$PWD/bin:$PATH"
export KUBECONFIG="$PWD/bin/kubeconfig"
```

For a single-node run, select the k3s release and matching envtest minor.

```sh
make test ENVTEST_K8S_VERSION=1.37.0
K3S_VERSION=v1.37.3+k3s1 ci/setup-k3s.sh
make test-e2e
```

For a multi-node run, use a separate VM with Python 3, kubectl, nsenter,
and Docker running in rootful mode.

```sh
ci/install-tool.sh kind
ci/setup-kind.sh
TUNDRA_CLUSTER=kind make test-e2e
```
