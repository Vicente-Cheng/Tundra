#!/usr/bin/env bash
# Use a disposable registry on the runner. No GHCR credentials are needed.
set -euo pipefail
registry="127.0.0.1:${REGISTRY_PORT:-5000}"
curl -fsS --retry 5 --retry-connrefused "http://$registry/v2/" > /dev/null

check_tags() {
  local actual
  actual=$(curl -fsS "http://$registry/v2/$1/tags/list" | jq -r '.tags | sort | join(" ")')
  if [[ "$actual" != "$2" ]]; then
    echo "Expected $2 on $1, got $actual" >&2
    exit 1
  fi
}

export GITHUB_REF=refs/heads/main
MAIN_SHA="$GITHUB_SHA" ci/publish-controller.sh "$registry/current"
check_tags current "head sha-$GITHUB_SHA"
MAIN_SHA=0000000000000000000000000000000000000000 ci/publish-controller.sh "$registry/stale"
check_tags stale "sha-$GITHUB_SHA"

# PR NFS tests follow head. Simulate release publication with the reviewed pin.
TUNDRA_EXPORTER_IMAGE=$(ci/release-exporter.sh pin)
export TUNDRA_EXPORTER_IMAGE
# A candidate manifest can be public before the stable tag exists.
docker buildx imagetools inspect "$TUNDRA_EXPORTER_IMAGE"
for version in v0.3.0 v1.2.4-rc.1; do
  GITHUB_REF="refs/tags/$version"
  ci/publish-controller.sh "$registry/release"
  ci/test-publish-chart.sh
done
check_tags release "v0.3.0 v1.2.4-rc.1"

for ref in refs/pull/3/merge refs/heads/topic refs/tags/v1.2.invalid refs/tags/v01.2.3 refs/tags/v1.2.3-01; do
  if GITHUB_REF="$ref" ci/publish-controller.sh "$registry/rejected"; then
    echo "Unexpectedly accepted $ref" >&2
    exit 1
  fi
done
