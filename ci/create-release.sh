#!/usr/bin/env bash
# Publish release assets only after both packages have been verified.
set -euo pipefail
version=$(ci/release-version.sh)
tag="v$version"
chart="tundra-$version.tgz"
releases="repos/$GITHUB_REPOSITORY/releases"
cd bin/release
sha256sum --check SHA256SUMS

# A tag created in the GitHub release editor can already have a release.
# Only a successful lookup with no match should trigger creation.
release=$(gh api --paginate "$releases?per_page=100" |
  jq -c --arg tag "$tag" '.[] | select(.tag_name == $tag)')
if [[ -z "$release" ]]; then
  args=(--repo "$GITHUB_REPOSITORY" --verify-tag --title "Tundra $tag"
        --notes-file notes.md --generate-notes)
  if [[ "$version" == *-* ]]; then
    args+=(--prerelease)
  fi
  gh release create "$tag" "$chart" SHA256SUMS "${args[@]}"
  exit 0
fi
if jq -e '.draft' <<<"$release" >/dev/null; then
  echo "Publish the draft release for $tag before retrying" >&2
  exit 1
fi

# Check every existing asset before making any changes. Never overwrite a release file.
missing=()
for file in "$chart" SHA256SUMS; do
  if jq -e --arg file "$file" 'any(.assets[]; .name == $file)' <<<"$release" >/dev/null; then
    if ! gh release download "$tag" --repo "$GITHUB_REPOSITORY" --pattern "$file" --output - |
        cmp "$file" -; then
      echo "Could not verify $file on $tag" >&2
      exit 1
    fi
  else
    missing+=("$file")
  fi
done
if (( ${#missing[@]} )); then
  gh release upload "$tag" --repo "$GITHUB_REPOSITORY" "${missing[@]}"
fi

# Preserve the maintainer's text and release settings, including prerelease status.
patch=$(jq -c --rawfile notes notes.md '
  (.body // "") as $body |
  ($notes | rtrimstr("\n")) as $install |
  select($body | gsub("\r\n"; "\n") | contains($install) | not) |
  {body: (if $body == "" then $install else $install + "\n\n" + $body end)}
' <<<"$release")
if [[ -n "$patch" ]]; then
  id=$(jq -r '.id' <<<"$release")
  gh api --method PATCH "$releases/$id" --input - --silent <<<"$patch"
fi
