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
PY

gh() {
  case "$1 $2" in
    "api --paginate") echo '[]' ;;
    "release create") printf '%s\n' "$@" > release-args ;;
    *) return 1 ;;
  esac
}
export -f gh
ci/create-release.sh
grep -Fx "v$version" "$out/release-args"
grep -Fx "tundra-$version.tgz" "$out/release-args"
grep -Fx -- '--verify-tag' "$out/release-args"
if [[ "$version" == *-* ]]; then
  grep -Fx -- '--prerelease' "$out/release-args"
elif grep -Fxq -- '--prerelease' "$out/release-args"; then
  exit 1
fi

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
