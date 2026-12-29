#!/usr/bin/env bash
# Keep the reviewed release pair independent of the development head resolver.
set -euo pipefail
upstream=ghcr.io/polrstorage/arcticwolf
number='(0|[1-9][0-9]*)'
pattern="^v$number[.]$number[.]$number sha256:[a-f0-9]{64}$"
mapfile -t pin < ci/arcticwolf-release
if (( ${#pin[@]} != 1 )) || [[ ! ${pin[0]} =~ $pattern ]]; then
  echo "Expected one stable vX.Y.Z and SHA-256 digest in ci/arcticwolf-release" >&2
  exit 1
fi
read -r version digest <<< "${pin[0]}"
image="$upstream@$digest"

case "${1:-}" in
  pin) ;;  # Offline OCI publication rehearsal.
  verify)
    actual=$(docker buildx imagetools inspect "$upstream:$version" | awk '$1 == "Digest:" {print $2}')
    if [[ "$actual" != "$digest" ]]; then
      echo "$upstream:$version resolved to '$actual', expected $digest" >&2
      exit 1
    fi
    echo "Verified ArcticWolf $version at $digest" >&2
    ;;
  tested)
    if [[ "${TUNDRA_EXPORTER_IMAGE:-}" != "$image" ]]; then
      echo "The NFS test image must match the ArcticWolf $version pin $image" >&2
      exit 1
    fi
    ;;
  *) echo "Usage: $0 pin|verify|tested" >&2; exit 1 ;;
esac
echo "$image"
