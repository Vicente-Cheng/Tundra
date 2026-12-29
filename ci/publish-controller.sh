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
    version=$(ci/release-version.sh)
    ci/release-exporter.sh tested > /dev/null
    tags=("v$version")
    ;;
  *) echo "Ref is not eligible for publication: $GITHUB_REF" >&2; exit 1 ;;
esac

docker load -i bin/controller.tar
revision=$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$source_image")
[[ "$revision" == "$GITHUB_SHA" ]]
id=$(docker image inspect -f '{{.Id}}' "$source_image")
for tag in "${tags[@]}"; do
  ref="$image:$tag"
  # A retry can reuse an existing version, but must never replace it.
  if [[ "$tag" == v* ]] && existing=$(docker buildx imagetools inspect "$ref" 2>&1); then
    echo "Verifying existing release image $ref"
  else
    if [[ "$tag" == v* && "$existing" != *": not found" ]]; then
      echo "$existing" >&2
      exit 1
    fi
    docker tag "$source_image" "$ref"
    docker push "$ref"
  fi
  digest=$(docker buildx imagetools inspect "$ref" | awk '$1 == "Digest:" {print $2}')
  [[ "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]
  docker pull "$image@$digest"
  if [[ "$(docker image inspect -f '{{.Id}}' "$image@$digest")" != "$id" ]]; then
    echo "The remote image for $tag differs from the tested controller." >&2
    exit 1
  fi
  echo "$image@$digest" > bin/controller-image.txt
  printf 'Published `%s` as `%s@%s`\n' "$ref" "$image" "$digest" | tee -a "$GITHUB_STEP_SUMMARY"
done
