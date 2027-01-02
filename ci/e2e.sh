#!/usr/bin/env bash
# Target a disposable k3s or kind cluster on this Linux host.
set -euo pipefail
: "${KUBECONFIG:?Set KUBECONFIG to the test cluster admin config}"
if [[ $(id -u) == 0 || $(id -u) == 65534 ]]; then
  echo "Use an ordinary account with passwordless sudo for the squash tests" >&2
  exit 1
fi
cluster=${TUNDRA_CLUSTER:-k3s}
if [[ -n "${TUNDRA_RECOVERY_ROUNDS:-}" ]]; then
  : "${TUNDRA_STORAGE_NODE:?Set the storage node name}"
  : "${TUNDRA_HOLDER_NODE:?Set the remote holder node name}"
  : "${TUNDRA_RELEASE_CHART:?Set the published chart archive}"
fi
case "$cluster" in
  k3s|kind) ;;
  *) echo "Expected TUNDRA_CLUSTER=k3s or kind" >&2; exit 2 ;;
esac
if [[ -n "${TUNDRA_RELEASE_CHART:-}" && ( "$cluster" != k3s || ! -f "$TUNDRA_RELEASE_CHART" ) ]]; then
  echo "Release tests require k3s and a local chart archive" >&2
  exit 2
fi
if [[ -n "${TUNDRA_UPGRADE_FROM:-}" && ( "$cluster" != k3s || ! -f "$TUNDRA_UPGRADE_FROM" || -n "${TUNDRA_RECOVERY_ROUNDS:-}" ) ]]; then
  echo "Upgrade tests require k3s, a baseline chart archive and no recovery loop" >&2
  exit 2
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
  if [[ -n "${TUNDRA_RECOVERY_ROUNDS:-}" ]]; then
    sudo -n dmesg --time-format iso | grep -Ei 'nfs|lockd|nlm|nsm|sunrpc' > "$logs/kernel.log"
    if (( status != 0 )); then
      kubectl -n tundra-e2e logs holder > "$logs/holder.log"
      for pod in holder peer; do
        timeout 10s kubectl -n tundra-e2e exec "$pod" -- cat /proc/self/mountstats > "$logs/$pod.mountstats"
      done
    fi
  fi
  if (( status != 0 )); then
    kubectl get csinodes -o yaml > "$logs/csinodes.yaml"
    kubectl -n kube-system get pods -o wide > "$logs/system-pods.txt"
    kubectl -n kube-system get events > "$logs/system-events.txt"
    kubectl -n kube-system logs -l app=csi-nfs-node -c nfs --prefix --tail=200 > "$logs/csi-node.log"
    kubectl get nodes -o wide > "$logs/nodes.txt"
    kubectl get pv -o wide > "$logs/volumes.txt"
    kubectl -n tundra-e2e get pvc -o wide > "$logs/claims.txt"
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

overrides=()
if [[ -n "${TUNDRA_RELEASE_CHART:-}" ]]; then
  export TUNDRA_CHART="$TUNDRA_RELEASE_CHART"
  if [[ -n "${TUNDRA_RECOVERY_ROUNDS:-}" && -n "${TUNDRA_EXPORTER_IMAGE:-}" ]]; then
    exporter=$(ci/exporter-image.sh)
    echo "$exporter" | tee "$logs/image.txt"
    overrides=(--set-string exporter.image="$exporter")
  fi
else
  exporter=$(ci/exporter-image.sh)
  echo "$exporter" | tee "$logs/image.txt"
  revision=$(git rev-parse HEAD)
  controller="tundra-controller:$revision"
  docker build --provenance=false \
    --build-arg SOURCE_DATE_EPOCH="$(git show -s --format=%ct HEAD)" \
    --label "org.opencontainers.image.source=https://github.com/${GITHUB_REPOSITORY:-Vicente-Cheng/Tundra}" \
    --label "org.opencontainers.image.revision=$revision" \
    --label org.opencontainers.image.licenses=Apache-2.0 \
    -t "$controller" .
  if [[ "$cluster" == kind ]]; then
    kind load docker-image --name tundra "$controller"
  else
    sudo -n k3s crictl pull "$exporter"
    docker save -o bin/controller.tar "$controller"
    sudo -n k3s ctr images import bin/controller.tar
  fi
  if [[ -n "${TUNDRA_UPGRADE_FROM:-}" ]]; then
    # Stage the candidate with release defaults and the preloaded local image.
    GITHUB_REPOSITORY="${GITHUB_REPOSITORY:-Vicente-Cheng/Tundra}" GITHUB_SHA="$revision" \
      ci/package-chart.sh 0.3.0-dev "$controller" "$exporter" bin
    export TUNDRA_CHART="$PWD/bin/tundra-0.3.0-dev.tgz"
  else
    helm package charts/tundra -d bin
    version=$(helm show chart charts/tundra | awk '/^version:/ {print $2}')
    export TUNDRA_CHART="$PWD/bin/tundra-$version.tgz"
    overrides=(--set-string controller.image="$controller" --set-string exporter.image="$exporter"
               --set-json 'exporter.clients=["*"]')
  fi
fi
helm install tundra "${TUNDRA_UPGRADE_FROM:-$TUNDRA_CHART}" -n tundra-system --create-namespace \
  "${overrides[@]}" --atomic --wait --timeout 3m
release_created=true
run_suite() {
  local limit=20m
  # Ten E38 cycles can each spend two minutes in fsync on a hard mount.
  if [[ "$1" == independent-kernels ]]; then
    limit=28m
    if [[ ${TUNDRA_CONNTRACK_AB:-} == true ]]; then limit=55m; fi
  fi
  go test -tags=e2e -count=1 -timeout="$limit" -v ./test/e2e -ginkgo.v -ginkgo.label-filter="$1" -ginkgo.fail-on-empty
}

# Run CSI before the direct mounts because E13 uninstalls Tundra.
ci/setup-nfs-csi.sh
# Only published 0.1.x and 0.2.x predate NLM. A missing locking field in a
# newer chart must fail the tests, including on prerelease tags.
version=$(helm show chart "$TUNDRA_CHART" | awk '/^version:/ {print $2}')
if [[ -n "${TUNDRA_RELEASE_CHART:-}" && "$version" =~ ^0\.[12]\. ]]; then
  if [[ -n "${TUNDRA_RECOVERY_ROUNDS:-}" ]]; then
    echo "E38 requires a locking-capable chart" >&2
    exit 1
  fi
  echo "Skipping E34–E36 for pre-NLM chart $version"
else
  ci/nlm/setup-clients.sh "$cluster"
  if [[ -n "${TUNDRA_RECOVERY_ROUNDS:-}" ]]; then
    run_suite independent-kernels
    exit 0
  fi
  if [[ -n "${TUNDRA_UPGRADE_FROM:-}" ]]; then
    if [[ -n "${TUNDRA_RELEASE_CHART:-}" ]]; then
      export TUNDRA_EXPECTED_EXPORTER
      TUNDRA_EXPECTED_EXPORTER=$(ci/release-exporter.sh pin)
      run_suite upgrade-rc2
    else
      run_suite upgrade
    fi
  fi
  run_suite state-pvc
fi

run_suite "csi-$cluster"
run_suite "$cluster"
