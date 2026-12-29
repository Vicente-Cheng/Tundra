#!/usr/bin/env bash
# Exercise release selection without depending on a live upstream tag.
set -euo pipefail
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/ci"
cp ci/{release-exporter.sh,arcticwolf-release,release-version.sh,publish-controller.sh,publish-chart.sh} "$work/ci/"
cd "$work"

reject() {
  if "$@" > "$work/out" 2>&1; then
    echo "Unexpected success: $*" >&2
    exit 1
  fi
}

upstream=ghcr.io/polrstorage/arcticwolf
read -r version digest < ci/arcticwolf-release
image="$upstream@$digest"
[[ $(ci/release-exporter.sh pin) == "$image" ]]
export expected="$upstream:$version" log="$work/inspect"
docker() {
  echo "$*" >> "$log"
  [[ "$*" == "buildx imagetools inspect $expected" ]] || return 1
  printf '%s\n' "$response"
  return "$status"
}
export -f docker
export status=0 response="Digest: $digest"
# Even a preset image must not bypass the upstream release check.
export TUNDRA_EXPORTER_IMAGE="$image"
selected=$(ci/release-exporter.sh verify 2>"$work/mock.log")
[[ "$selected" == "$image" ]]
[[ $(cat "$log") == "buildx imagetools inspect $expected" ]]
: > "$log"
[[ $(ci/release-exporter.sh tested) == "$image" ]]
other=sha256:$(printf '%064d' 1)
for bad in "" "$upstream:head" "$upstream@$other" "other/repo@$digest"; do
  TUNDRA_EXPORTER_IMAGE="$bad" reject ci/release-exporter.sh tested
done
# Stop before docker load or helm package, even on a publication retry.
mkdir bin
echo "example.org/controller@$other" > bin/controller-image.txt
export GITHUB_SHA=abc GITHUB_REF=refs/tags/v0.3.0-rc3
for script in ci/publish-controller.sh ci/publish-chart.sh; do
  TUNDRA_EXPORTER_IMAGE="$upstream@$other" reject "$script" unused
  grep -Fq "The NFS test image must match" "$work/out"
done
[[ ! -s "$log" ]]
for bad in "" "Digest: $other" "Digest: invalid" "Digest: $digest"$'\n'"Digest: $digest"; do
  response="$bad" reject ci/release-exporter.sh verify
done
status=1 reject ci/release-exporter.sh verify
for bad in "" "head $digest" "v1.2.3-rc1 $digest" "v01.2.3 $digest" "$version sha256:1234" \
           "$version $digest extra" "$version $digest"$'\n'"$version $digest"; do
  echo "$bad" > ci/arcticwolf-release
  reject ci/release-exporter.sh pin
done
: > ci/arcticwolf-release
reject ci/release-exporter.sh pin
echo "Verified release pin format, registry checks and NFS test digest handoff"
