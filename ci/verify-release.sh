#!/usr/bin/env bash
# Fetch the chart as a public consumer and save the exact archive checked below.
set -euo pipefail
tag=${1:?Expected a release tag}
output=${2:?Expected an output archive path}
version=$(GITHUB_REF="refs/tags/$tag" ci/release-version.sh)
repo="https://github.com/$GITHUB_REPOSITORY"
registry="ghcr.io/${GITHUB_REPOSITORY_OWNER,,}"
chart="tundra-$version.tgz"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Compare the checksum for this file only. Never interpret paths from a release asset.
for file in "$chart" SHA256SUMS; do
  curl -fsSL --retry 3 "$repo/releases/download/$tag/$file" -o "$work/$file"
done
(cd "$work" && sha256sum "$chart" | cmp - SHA256SUMS)
mkdir "$work/oci"
helm pull "oci://$registry/charts/tundra" --version "$version" -d "$work/oci"
cmp "$work/$chart" "$work/oci/$chart"
helm lint --strict "$work/oci/$chart"

# Prefer the peeled commit for annotated tags.
revision=$(git ls-remote --exit-code "$repo.git" "refs/tags/$tag" "refs/tags/$tag^{}" |
  tail -n1 | cut -f1)
controller="$registry/tundra-controller"
digest=$(docker buildx imagetools inspect "$controller:$tag" | awk '$1 == "Digest:" {print $2}')
[[ "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]
helm show chart "$work/oci/$chart" > "$work/metadata.yaml"
helm template tundra "$work/oci/$chart" -n tundra-system --include-crds > "$work/rendered.yaml"
python3 - "$work" "$version" "$revision" "$controller@$digest" "${TUNDRA_EXPORTER_IMAGE:-}" <<'PY'
from pathlib import Path
import re
import sys
import yaml

_, directory, version, revision, controller, tested_exporter = sys.argv
work = Path(directory)
metadata = yaml.safe_load((work / "metadata.yaml").read_text())
assert metadata["version"] == version and metadata["appVersion"] == "v" + version, metadata
assert metadata["annotations"]["org.opencontainers.image.revision"] == revision, metadata
objects = {o["kind"]: o for o in yaml.safe_load_all((work / "rendered.yaml").read_text()) if o}
assert objects["CustomResourceDefinition"]["metadata"]["name"] == "nfsexports.storage.polr.io"
manager = objects["Deployment"]["spec"]["template"]["spec"]["containers"][0]
assert manager["image"] == controller, manager["image"]
exporter = next(e["value"] for e in manager["env"] if e["name"] == "ARCTICWOLF_IMAGE")
assert re.fullmatch(r"ghcr\.io/polrstorage/arcticwolf@sha256:[a-f0-9]{64}", exporter), exporter
if tested_exporter:
    assert exporter == tested_exporter, exporter
print(f"Verified Tundra {version} at {revision}\nController: {controller}\nArcticWolf: {exporter}")
PY
cp "$work/oci/$chart" "$output"
