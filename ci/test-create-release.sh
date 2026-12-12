#!/usr/bin/env bash
# Exercise the GitHub release paths against the chart from the OCI test.
set -euo pipefail
version=$(ci/release-version.sh)
tag="v$version"
chart="tundra-$version.tgz"
mock=$(mktemp -d)
trap 'rm -rf "$mock"' EXIT
export mock

gh() {
  case "$1 $2" in
    "api --paginate")
      [[ -f "$mock/releases.json" ]] || return 1
      cat "$mock/releases.json" ;;
    "release create") printf '%s\n' "$@" > "$mock/create" ;;
    "release download")
      [[ "$6" == --pattern && "$8 $9" == "--output -" ]] || return 1
      cat "$mock/$7" ;;
    "release upload") echo "$@" >> "$mock/uploads" ;;
    "api --method")
      [[ "$3 $4" == "PATCH repos/$GITHUB_REPOSITORY/releases/42" ]]
      cat > "$mock/patch.json" ;;
    *) echo "Unexpected gh $*" >&2; return 1 ;;
  esac
}
export -f gh

update_release() {
  jq "$@" "$mock/releases.json" > "$mock/updated.json"
  mv "$mock/updated.json" "$mock/releases.json"
}

# An unrelated release should not prevent creation.
echo '[{"tag_name":"v0.0.1"}]' > "$mock/releases.json"
ci/create-release.sh
grep -Fx "$tag" "$mock/create"
grep -Fx "$chart" "$mock/create"
grep -Fx -- '--verify-tag' "$mock/create"
if [[ "$version" == *-* ]]; then
  grep -Fx -- '--prerelease' "$mock/create"
elif grep -Fxq -- '--prerelease' "$mock/create"; then
  exit 1
fi
mv "$mock/create" "$mock/first-create"

# A release published via the GitHub UI has notes but no assets.
jq -n --arg tag "$tag" '[{id: 42, tag_name: $tag, draft: false,
  body: "## Changes\r\nExisting notes", assets: []}]' > "$mock/releases.json"
ci/create-release.sh
[[ $(cat "$mock/uploads") == "release upload $tag --repo $GITHUB_REPOSITORY $chart SHA256SUMS" ]]
jq -e --rawfile notes bin/release/notes.md \
  '. == {body: ($notes + "\n## Changes\r\nExisting notes")}' "$mock/patch.json"

# A retry with CRLF notes and one missing file uploads only that file.
update_release --slurpfile patch "$mock/patch.json" --arg chart "$chart" '
  .[0].body = ($patch[0].body | gsub("\r?\n"; "\r\n")) |
  .[0].assets = [{name: $chart}]'
mv "$mock/patch.json" "$mock/first-patch"
mv "$mock/uploads" "$mock/first-upload"
cp "bin/release/$chart" bin/release/SHA256SUMS "$mock/"
ci/create-release.sh
[[ $(cat "$mock/uploads") == "release upload $tag --repo $GITHUB_REPOSITORY SHA256SUMS" ]]
mv "$mock/uploads" "$mock/second-upload"

# A complete release needs no writes.
update_release '.[0].assets += [{name: "SHA256SUMS"}]'
ci/create-release.sh

# Even if the chart is missing, a conflicting checksum must stop all writes.
update_release '.[0].assets = [{name: "SHA256SUMS"}] | .[0].body = null'
echo conflict > "$mock/SHA256SUMS"
if ci/create-release.sh > "$mock/log" 2>&1; then
  echo "Accepted a conflicting release asset" >&2
  exit 1
fi
grep -Fq "Could not verify SHA256SUMS" "$mock/log"

# A draft or a failed lookup must not trigger publication.
update_release '.[0].draft = true'
if ci/create-release.sh > "$mock/log" 2>&1; then
  echo "Changed a draft release" >&2
  exit 1
fi
grep -Fq "draft release" "$mock/log"
mv "$mock/releases.json" "$mock/unavailable.json"
if ci/create-release.sh; then
  echo "Ignored a failed release lookup" >&2
  exit 1
fi
[[ ! -e "$mock/create" && ! -e "$mock/patch.json" && ! -e "$mock/uploads" ]]
