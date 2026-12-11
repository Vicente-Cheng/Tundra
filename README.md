# Tundra

Tundra exports an existing Kubernetes PersistentVolumeClaim (PVC) over NFSv3.
Create an `NFSExport` in the same namespace as the PVC. Tundra runs a dedicated
[ArcticWolf](https://github.com/polrstorage/arcticwolf) Pod for each export,
provides a stable Service address, and stores the file handle signing key in a
Secret. Deleting the export leaves the PVC and its data intact.

## Install with Helm

Run the commands from the repository root. You need Helm 3, a kubeconfig that
allows you to create CRDs and ClusterRoles, and two images that your nodes can
pull. Install one controller release per cluster. It watches all namespaces.

### Prepare the images

Set `CONTROLLER_IMAGE` and `ARCTICWOLF_IMAGE` to the full image references.
If your test nodes already have the chart's default images
(`tundra-controller:v0.1.0` and `arcticwolf:a3d078d`), omit both
`--set-string` flags during installation.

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

### Install the controller

```sh
helm upgrade --install tundra ./charts/tundra \
  --namespace tundra-system --create-namespace \
  --set-string controller.image="$CONTROLLER_IMAGE" \
  --set-string exporter.image="$ARCTICWOLF_IMAGE" \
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

### Mount the share

On a Linux client that can reach the ClusterIP, install `nfs-utils` or
`nfs-common`. Replace the example IP with the `server` address from the
previous command. With `nolock`, file locks are local to each client. Clients
on different machines cannot use them to coordinate writes.

```sh
SERVER='10.96.0.10'  # Replace with status.endpoint.server
sudo mkdir -p /mnt/nfsexport-test
sudo mount -t nfs -o ro,nfsvers=3,tcp,nolock "$SERVER:/reports" /mnt/nfsexport-test
ls /mnt/nfsexport-test
```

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

Helm installs the CRD on the first installation. If a new chart changes the
schema, apply the CRD from the new chart before running `helm upgrade` with
the image references for that release.

```sh
kubectl apply --server-side -f charts/tundra/crds/
```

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
updates. `make test` runs envtest with Kubernetes 1.33.

```sh
make generate manifests build test
helm lint --strict charts/tundra
helm template tundra charts/tundra --namespace tundra-system --include-crds
```
