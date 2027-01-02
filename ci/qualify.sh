#!/usr/bin/env bash
# Run after cluster setup, using the controller archive from the primary E2E job.
set -euo pipefail
mode=${1:?Expected a qualification mode}
test "$(kubectl get --raw /version | jq -r .gitVersion)" = "$EXPECTED_VERSION"
controller="tundra-controller:$GITHUB_SHA"
docker load -i bin/controller.tar
revision=$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$controller")
[[ "$revision" == "$GITHUB_SHA" ]]
if [[ "$TUNDRA_CLUSTER" == kind ]]; then
  kind load docker-image --name tundra "$controller"
else
  sudo -n k3s ctr images import bin/controller.tar
fi

version=0.3.0-dev
if [[ "$GITHUB_REF_TYPE" == tag ]]; then version=$(ci/release-version.sh); fi
exporter=$(ci/release-exporter.sh pin)
ci/package-chart.sh "$version" "$controller" "$exporter" bin
export TUNDRA_RELEASE_CHART="$PWD/bin/tundra-$version.tgz"
echo "TUNDRA_RELEASE_CHART=$TUNDRA_RELEASE_CHART" >> "$GITHUB_ENV"
mkdir -p bin/e2e-logs
helm show values "$TUNDRA_RELEASE_CHART" | tee bin/e2e-logs/values.yaml
actual=$(python3 -c 'import yaml, sys; print(yaml.safe_load(sys.stdin)["exporter"]["image"])' < bin/e2e-logs/values.yaml)
TUNDRA_EXPORTER_IMAGE="$actual" ci/release-exporter.sh tested

case "$mode" in
  fresh) ;;
  upgrade)
    export TUNDRA_UPGRADE_FROM="$PWD/bin/rc2.tgz"
    curl -fsSL --retry 3 -o "$TUNDRA_UPGRADE_FROM" \
      https://github.com/Vicente-Cheng/Tundra/releases/download/v0.3.0-rc2/tundra-0.3.0-rc2.tgz
    echo "e1d4ccdc905b1cd33208726c7a6b75adf9076164d761de4a828c9dbc8ff4994d  bin/rc2.tgz" | sha256sum -c -
    ;;
  recovery)
    # The manager may land on either node. Never fall back to a registry tag.
    guest=${TUNDRA_RECOVERY_GUEST:?Expected the independent-kernel guest}
    ssh -i "$guest/id" -o BatchMode=yes -o StrictHostKeyChecking=yes \
      -o "UserKnownHostsFile=$guest/known_hosts" ubuntu@192.168.241.2 \
      'sudo k3s ctr images import -' < bin/controller.tar
    export TUNDRA_STORAGE_NODE=tundra-server TUNDRA_HOLDER_NODE=tundra-agent
    export TUNDRA_RECOVERY_ROUNDS=10
    ;;
  *) echo "Unknown qualification mode: $mode" >&2; exit 2 ;;
esac
ci/e2e.sh 2>&1 | tee bin/e2e-logs/qualification.log
