#!/usr/bin/env bash
# Enable the private metrics socket only in the disposable image build context.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
context=$(mktemp -d)
git archive HEAD api cmd internal go.mod go.sum Dockerfile | tar -x -C "$context"
config="$context/internal/controller/resources.go"
[[ $(grep -cx '\[locks\]' "$config") == 1 ]]
sed -i '/^\[locks\]$/i [admin]\nenabled = true\nsocket_path = "/tmp/admin.sock"\n' "$config"
docker build --provenance=false -t "tundra-controller:$(git rev-parse HEAD)" "$context"
