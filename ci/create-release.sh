#!/usr/bin/env bash
# Create the release only after both packages have been verified.
set -euo pipefail
version=$(ci/release-version.sh)
cd bin/release
sha256sum --check SHA256SUMS
args=(--repo "$GITHUB_REPOSITORY" --verify-tag --title "Tundra v$version"
      --notes-file notes.md --generate-notes)
if [[ "$version" == *-* ]]; then
  args+=(--prerelease)
fi
gh release create "v$version" "tundra-$version.tgz" SHA256SUMS "${args[@]}"
