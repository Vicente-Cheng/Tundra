# Tundra

**Share your Kubernetes data without moving it.**

Tundra is a thin NFSv3 sharing layer for existing Kubernetes volumes.
Keep your storage provider, StorageClass and PersistentVolumeClaim (PVC).
Create an `NFSExport` to share the files already on that PVC.

For example, a reporting job writes to a ReadWriteOnce volume on one node.
Pods on other nodes can read the reports over NFS without attaching the
source volume or copying the dataset. The original PVC stays ReadWriteOnce.

[Watch the full demo](demo/tundra.mp4?raw=true) ·
[Run it on two kind workers](demo/)

<details>
<summary>Preview the six steps</summary>

![A writer saves a report on an existing PVC. After Tundra exports it, a reader on another node sees both the original report and a new one through the separately installed NFS CSI driver.](demo/preview.gif)

</details>

## Export an existing PVC

This `NFSExport` shares the contents of `reports-data` at `/reports` with
read-only access and root squash. Save it as `reports.yaml` for the
[quick start](#quick-start), changing `claimName` to match your PVC.

```yaml
apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: reports
spec:
  source:
    persistentVolumeClaim:
      claimName: reports-data
  exportPath: /reports
  readOnly: true
  squash: root
  service:
    type: ClusterIP
```

## How it works

Your storage provider manages the volume. Tundra creates a dedicated
[ArcticWolf](https://github.com/polrstorage/arcticwolf) server and a stable
Service endpoint for each export. Deleting the export leaves the source
PVC and data intact.

**The NFS CSI driver is optional and installed separately.** The Tundra
Helm chart does not include it. Linux clients can mount the share directly.
For a Pod using CSI, the driver sets up the NFS mount on the client node.
Tundra does not create the consumer PV or PVC.

![Tundra manages the Service and ArcticWolf server. A Pod can use the separately installed NFS CSI driver to mount the share. A Linux client can mount it directly.](docs/images/tundra-flow.png)

## Dependencies

| Component | Required for | Who provides it |
| --- | --- | --- |
| Kubernetes cluster | All exports | Cluster administrator |
| Existing filesystem PVC | All exports | You and your storage provider |
| ArcticWolf server and Service | All exports | Tundra creates and manages both |
| [NFS CSI driver](examples/nfs-csi/README.md#install-the-driver-once-per-cluster) | CSI mounts only | Cluster administrator installs it separately |
| [Static PV and consumer PVC](examples/nfs-csi/README.md#bind-a-consumer-claim) | The CSI example | You create the PV and bind the PVC to it |

## Quick start

Use a trusted test cluster with Linux amd64 nodes, Helm 3.8 or later and
`kubectl`. You need permission to install CRDs and ClusterRoles. Choose a
PVC backed by a filesystem with Linux file handle support, such as ext4 or XFS.

- The exporter runs as root with `DAC_READ_SEARCH`. Only grant export
  permissions to users you trust to share data in that namespace.
- If a Pod already mounts a ReadWriteOnce volume, the exporter must run on
  the same node. Release a ReadWriteOncePod volume before exporting it.
- The published chart allows all reachable clients using reserved source
  ports by default. [Restrict client access](docs/exports.md#arcticwolf-client-access)
  before sharing sensitive data.

### Install with Helm

Install once per cluster. [Tundra v0.3.0](docs/v0.3.0.md) pairs with
ArcticWolf v0.1.0. Check [published versions](https://github.com/Vicente-Cheng/Tundra/releases)
before installing. If only the prerelease is available, use `0.3.0-rc2`
for evaluation. For an existing installation, follow the [upgrade guide](docs/upgrade.md).

```sh
helm install tundra oci://ghcr.io/vicente-cheng/charts/tundra \
  --version 0.3.0 --namespace tundra-system --create-namespace \
  --wait --timeout 3m
```

### Create the export

Set `NS` to the namespace of the source PVC. Check that the name `reports`
is available for the [export](#export-an-existing-pvc) in that namespace.

```sh
NS=analytics
kubectl -n "$NS" create -f reports.yaml
kubectl -n "$NS" wait --for=condition=Ready nfsexport/reports --timeout=3m
kubectl -n "$NS" get nfsexport reports -o jsonpath='{.status.endpoint}{"\n"}'
```

Once the export is ready, the last command prints an endpoint like this
one. The server address is the ClusterIP assigned by your cluster.

```json
{"server":"10.96.0.10","share":"/reports","mountOptions":["nfsvers=3","tcp","nolock"]}
```

If the export stays pending, [check the exporter and PVC](docs/exports.md#readiness-and-recovery).

### Read the files

#### From a Pod using NFS CSI

1. Check for the driver with `kubectl get csidriver nfs.csi.k8s.io`.
   If it is absent, [install it once per cluster](examples/nfs-csi/README.md#install-the-driver-once-per-cluster).
2. Follow the [static binding example](examples/nfs-csi/README.md#bind-a-consumer-claim)
   to create a PersistentVolume (PV) for the export and bind a separate
   consumer PVC named `reports-nfs` to it.
3. Mount `reports-nfs` in your workload. The exporter continues to mount
   the original `reports-data` PVC.

#### From Linux without CSI

Use a client that can reach the ClusterIP and has `nfs-utils` or
`nfs-common` installed. Run these commands in the shell where you set
`NS`. The listing should show the files on your PVC.

```sh
SERVER=$(kubectl -n "$NS" get nfsexport reports -o jsonpath='{.status.endpoint.server}')
sudo mkdir -p /mnt/nfsexport-test
sudo mount -t nfs -o ro,nfsvers=3,tcp,nolock "${SERVER:?Missing server}:/reports" /mnt/nfsexport-test
ls -la /mnt/nfsexport-test
```

### Stop sharing

Unmount every client first. For CSI, [remove the consumer binding](examples/nfs-csi/README.md#cleanup-and-changes).
For the Linux example, run `sudo umount /mnt/nfsexport-test`. Then delete the export.

```sh
kubectl -n "$NS" delete nfsexport reports
```

## NFSv3 locking

The default `nolock` option allows clients on different nodes to acquire
conflicting locks on the same file. Before sharing writable data between
applications that rely on `flock` or `fcntl`, review the
[network and recovery storage requirements](docs/locking.md) and enable
`spec.locking.enabled` on a ClusterIP export. Use the mount options from
`status.endpoint`. Tundra tests lock recovery on the same server node.
v0.3.0 has no automatic fencing or [cross-node HA](docs/v0.3.0.md#recovery-boundaries).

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
