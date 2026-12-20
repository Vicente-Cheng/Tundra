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

For local builds, follow the [source installation guide](docs/installation.md#install-from-source).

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

## NFSv3 locking

The default `nolock` option allows clients on different nodes to acquire
conflicting locks on the same file. Before sharing writable data between
applications that rely on `flock` or `fcntl`, review the
[network and recovery storage requirements](docs/locking.md) and enable
`spec.locking.enabled` on a ClusterIP export. Use the mount options from
`status.endpoint`. Recovery tests cover planned restarts on the same node.

## Upgrade or uninstall

Helm skips CRD updates on upgrade. [Apply the matching CRD](docs/upgrade.md)
before upgrading the controller. [Uninstalling the controller](docs/upgrade.md#uninstall)
leaves existing exporters running.

## Documentation

| Guide | What you'll find |
| --- | --- |
| [Installation](docs/installation.md) | Published charts, private registries and source builds |
| [Export configuration](docs/exports.md) | Access controls, Service types, readiness and troubleshooting |
| [NFS CSI integration](examples/nfs-csi/) | Read-only and writable consumer claims |
| [File locking](docs/locking.md) | Client setup, persistent state and restart recovery |
| [Operations](docs/upgrade.md) | Upgrades, rollback and cleanup |
| [Contributing](CONTRIBUTING.md) | Development setup, [tests](docs/testing.md) and [releases](docs/releases.md) |

Licensed under the [Apache License 2.0](LICENSE).
