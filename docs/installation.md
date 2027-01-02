# Install with Helm

Use Helm 3.8 or later with OCI support, Linux amd64 nodes, and a kubeconfig
that allows you to create CRDs and ClusterRoles. Install one controller release
per cluster. It watches all namespaces. Review [client access](exports.md#arcticwolf-client-access)
before sharing data. The published chart allows all reachable clients using
reserved source ports by default.

## Install a published chart

Choose a version from [GitHub Releases](https://github.com/Vicente-Cheng/Tundra/releases).
The example targets [v0.3.0 with ArcticWolf v0.1.0](v0.3.0.md).
Set `VERSION` to an available chart version without the leading `v`.
Use the [upgrade procedure](upgrade.md) for an existing
installation. A published chart includes the CRD, RBAC and
both tested images pinned by digest. Helm pulls it directly from GHCR.

```sh
CHART=oci://ghcr.io/vicente-cheng/charts/tundra
VERSION=0.3.0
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

## Install from source

Run the following commands from the repository root. For a release with
pinned images, use the [published chart](#install-a-published-chart) instead.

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

### Build the images locally (optional)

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

### Install the local chart

```sh
helm upgrade --install tundra ./charts/tundra \
  --namespace tundra-system --create-namespace \
  --set-string controller.image="$CONTROLLER_IMAGE" \
  --set-string exporter.image="$ARCTICWOLF_IMAGE" \
  --set-string "exporter.clients[0]=$CLIENT_NETWORK" \
  --wait --timeout 3m
kubectl -n tundra-system get deployment tundra
```

Next, [export an existing PVC](../README.md#export-an-existing-pvc).

For clients affected by long reconnect delays, review the
[optional conntrack DaemonSet](conntrack.md) before enabling host network access.
