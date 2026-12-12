#!/usr/bin/env bash
# Target a disposable single-node k3s cluster on this Linux host.
set -euo pipefail
: "${KUBECONFIG:?Set KUBECONFIG to the test k3s admin config}"
if [[ $(id -u) == 0 || $(id -u) == 65534 ]]; then
  echo "Use an ordinary account with passwordless sudo for the squash tests" >&2
  exit 1
fi
sudo -n true
mkdir -p bin
export TUNDRA_MOUNT_ROOT
TUNDRA_MOUNT_ROOT=$(mktemp -d)
logs="$PWD/bin/e2e-logs"
mkdir -p "$logs"
release_created=false
if kubectl get crd nfsexports.storage.polr.io >/dev/null 2>&1; then
  echo "Use a test cluster without an existing NFSExport installation" >&2
  exit 1
fi
kubectl create namespace tundra-e2e

cleanup() {
  status=$?
  set +e
  if (( status != 0 )); then
    helm get manifest tundra -n tundra-system > "$logs/manager.yaml"
    kubectl -n tundra-e2e get nfsexports -o yaml > "$logs/exports.yaml"
    kubectl -n tundra-e2e get pods -o wide > "$logs/pods.txt"
    kubectl -n tundra-e2e get events --sort-by=.metadata.creationTimestamp > "$logs/events.txt"
    kubectl -n tundra-system get events > "$logs/manager-events.txt"
    kubectl -n tundra-system logs deployment/tundra > "$logs/manager.log"
    kubectl -n tundra-e2e logs -l storage.polr.io/export-uid --prefix --tail=500 > "$logs/exporters.log"
  fi
  for share in "$TUNDRA_MOUNT_ROOT"/*; do
    if mountpoint -q "$share"; then
      sudo -n umount -lf "$share"
    fi
    rmdir "$share" 2>/dev/null
  done
  rmdir "$TUNDRA_MOUNT_ROOT"
  if [[ "$release_created" == true ]] && helm status tundra -n tundra-system >/dev/null 2>&1; then
    helm uninstall tundra -n tundra-system --wait
  fi
  kubectl delete namespace tundra-e2e --timeout=90s
  exit "$status"
}
trap cleanup EXIT

# Resolve the mutable upstream tag once for the whole run.
upstream=ghcr.io/polrstorage/arcticwolf
digest=$(docker buildx imagetools inspect "$upstream:head" | awk '$1 == "Digest:" {print $2}')
[[ "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]
exporter="$upstream@$digest"
echo "$exporter" | tee "$logs/image.txt"
sudo -n k3s crictl pull "$exporter"
controller="tundra-controller:$(git rev-parse HEAD)"
docker build -t "$controller" .
docker save "$controller" | sudo -n k3s ctr images import -
helm package charts/tundra -d bin
version=$(helm show chart charts/tundra | awk '/^version:/ {print $2}')
helm install tundra "bin/tundra-$version.tgz" -n tundra-system --create-namespace \
  --set-string controller.image="$controller" --set-string exporter.image="$exporter" \
  --atomic --wait --timeout 3m
release_created=true
go test -tags=e2e -count=1 -timeout=20m -v ./test/e2e -ginkgo.v
