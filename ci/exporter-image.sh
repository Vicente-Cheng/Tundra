#!/usr/bin/env bash
# A matrix run passes the same resolved image to every cluster.
set -euo pipefail
upstream=ghcr.io/polrstorage/arcticwolf
image=${TUNDRA_EXPORTER_IMAGE:-}
if [[ -z "$image" ]]; then
  digest=$(docker buildx imagetools inspect "$upstream:head" | awk '$1 == "Digest:" {print $2}')
  image="$upstream@$digest"
fi
digest=${image#"$upstream@"}
if [[ "$image" != "$upstream@$digest" || ! "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]; then
  echo "Expected $upstream pinned by SHA-256 digest" >&2
  exit 1
fi
echo "$image"
