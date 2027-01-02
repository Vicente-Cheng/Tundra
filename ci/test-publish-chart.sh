#!/usr/bin/env bash
# Verify the real OCI round trip, but capture the GitHub CLI arguments offline.
set -euo pipefail
target="oci://127.0.0.1:${REGISTRY_PORT:-5000}/charts"
version=$(ci/release-version.sh)
ci/publish-chart.sh "$target"
out=bin/release
file="$out/tundra-$version.tgz"
helm show chart "$file" | grep -Fx "version: $version"
helm show chart "$file" | grep -Fx "appVersion: v$version"
helm template tundra "$target/tundra" --plain-http --version "$version" \
  -n tundra-system --include-crds > "$out/rendered.yaml"
python3 - "$out/rendered.yaml" <<'PY'
import os
from pathlib import Path
import sys
import yaml

objects = {o["kind"]: o for o in yaml.safe_load_all(Path(sys.argv[1]).read_text()) if o}
assert objects["CustomResourceDefinition"]["metadata"]["name"] == "nfsexports.storage.polr.io"
manager = objects["Deployment"]["spec"]["template"]["spec"]["containers"][0]
assert manager["image"] == Path("bin/controller-image.txt").read_text().strip()
env = {item["name"]: item["value"] for item in manager["env"]}
assert env["ARCTICWOLF_IMAGE"] == os.environ["TUNDRA_EXPORTER_IMAGE"]
assert env["ARCTICWOLF_CLIENTS"] == '["*"]'
PY

read -r arcticwolf _ < ci/arcticwolf-release
grep -Fx -- "- ArcticWolf $arcticwolf: \`$TUNDRA_EXPORTER_IMAGE\`" "$out/notes.md"
grep -Fx "helm show crds $target/tundra --version $version | kubectl apply -f -" "$out/notes.md"
grep -Fx "helm upgrade tundra $target/tundra --version $version -n tundra-system --wait" "$out/notes.md"
grep -F "/blob/v$version/README.md#nfsv3-locking" "$out/notes.md"
grep -F "/blob/v$version/docs/upgrade.md" "$out/notes.md"
if [[ "$version" == 0.3.0 ]]; then
  grep -F '/blob/v0.3.0/docs/v0.3.0.md' "$out/notes.md"
elif grep -Fq '/docs/v0.3.0.md' "$out/notes.md"; then
  echo "Unexpected v0.3.0 guide for $version" >&2
  exit 1
fi
ci/test-create-release.sh

# Retry the same publication, then attempt to replace it with a different revision.
original=$(sha256sum "$file")
ci/publish-chart.sh "$target"
[[ "$(sha256sum "$file")" == "$original" ]]
if GITHUB_SHA=0000000000000000000000000000000000000000 ci/publish-chart.sh "$target"; then
  echo "A conflicting chart was accepted" >&2
  exit 1
fi
helm pull "$target/tundra" --plain-http --version "$version" -d "$out"
[[ "$(sha256sum "$file")" == "$original" ]]
