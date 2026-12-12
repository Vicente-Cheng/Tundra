#!/usr/bin/env bash
# Load the exact archive imported into k3s, then verify every pushed tag.
set -euo pipefail
image=${1:?Registry and image name required}
source_image="tundra-controller:$GITHUB_SHA"

case "$GITHUB_REF" in
  refs/heads/main)
    tags=("sha-$GITHUB_SHA")
    if [[ "$GITHUB_SHA" == "${MAIN_SHA:?Current main revision required}" ]]; then
      tags+=(head)
    else
      echo "Skipping head because main has advanced to $MAIN_SHA."
    fi
    ;;
  refs/tags/v*)
    version=${GITHUB_REF#refs/tags/}
    if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?$ ]]; then
      echo "Invalid release tag: $version" >&2
      exit 1
    fi
    tags=("$version")
    ;;
  *) echo "Ref is not eligible for publication: $GITHUB_REF" >&2; exit 1 ;;
esac

docker load -i bin/controller.tar
revision=$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$source_image")
[[ "$revision" == "$GITHUB_SHA" ]]
id=$(docker image inspect -f '{{.Id}}' "$source_image")
for tag in "${tags[@]}"; do
  ref="$image:$tag"
  docker tag "$source_image" "$ref"
  docker push "$ref"
  digest=$(docker buildx imagetools inspect "$ref" | awk '$1 == "Digest:" {print $2}')
  [[ "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]
  docker pull "$image@$digest"
  [[ "$(docker image inspect -f '{{.Id}}' "$image@$digest")" == "$id" ]]
  printf 'Published `%s` as `%s@%s`\n' "$ref" "$image" "$digest" | tee -a "$GITHUB_STEP_SUMMARY"
done
