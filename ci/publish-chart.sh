#!/usr/bin/env bash
# Stage a versioned chart without editing the source chart or resolving head again.
set -euo pipefail
target=${1:?Expected an OCI registry path ending in /charts}
version=$(ci/release-version.sh)
controller=$(cat bin/controller-image.txt)
[[ "$controller" =~ ^[a-z0-9./:-]+@sha256:[0-9a-f]{64}$ ]]
: "${TUNDRA_EXPORTER_IMAGE:?Missing exporter digest from the NFS tests}"
exporter=$(ci/exporter-image.sh)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
ci/package-chart.sh "$version" "$controller" "$exporter" "$work"
file="tundra-$version.tgz"
helm lint --strict "$work/$file"
helm template tundra "$work/$file" --include-crds -n tundra-system > "$work/rendered.yaml"
grep -Fq "$controller" "$work/rendered.yaml"
grep -Fq "$exporter" "$work/rendered.yaml"

flags=()
if [[ "$target" == oci://127.0.0.1:* ]]; then
  flags+=(--plain-http)
fi
out=bin/release
mkdir -p "$out"
pull=(helm pull "$target/tundra" --version "$version" -d "$out" "${flags[@]}")
if "${pull[@]}" 2>"$work/pull.log"; then
  # Helm archives include timestamps. Compare file contents and reuse the original bytes.
  mkdir "$work/local" "$work/remote"
  tar -xzf "$work/$file" -C "$work/local"
  tar -xzf "$out/$file" -C "$work/remote"
  diff -qr "$work/local" "$work/remote"
elif grep -Fq "/tundra:$version: not found" "$work/pull.log"; then
  helm push "$work/$file" "$target" "${flags[@]}"
  "${pull[@]}"
  cmp "$work/$file" "$out/$file"
else
  cat "$work/pull.log" >&2
  exit 1
fi
(cd "$out" && sha256sum "$file" > SHA256SUMS)
cat > "$out/notes.md" <<NOTES
## Install Tundra

\`\`\`sh
helm upgrade --install tundra $target/tundra --version $version --namespace tundra-system --create-namespace --wait
\`\`\`

- Controller: \`$controller\`
- ArcticWolf: \`$exporter\`
NOTES
cat "$out/notes.md" >> "$GITHUB_STEP_SUMMARY"
