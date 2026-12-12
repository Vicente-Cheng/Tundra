#!/usr/bin/env bash
# Git and image tags use vX.Y.Z. Helm needs the same SemVer without the v.
set -euo pipefail
number='(0|[1-9][0-9]*)'
identifier="($number|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)"
pattern="^refs/tags/v($number[.]$number[.]$number(-$identifier([.]$identifier)*)?)$"
# The chart version also appears in the 63-character helm.sh/chart label.
label="tundra-${GITHUB_REF#refs/tags/v}"
if [[ ! "$GITHUB_REF" =~ $pattern || ${#label} -gt 63 ]]; then
  echo "Expected a release tag like v1.2.3 or v1.2.3-rc.1, got $GITHUB_REF" >&2
  exit 1
fi
echo "${GITHUB_REF#refs/tags/v}"
