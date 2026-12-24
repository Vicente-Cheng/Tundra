#!/usr/bin/env bash
# This entire network disappears when the job exits. Never change host routing.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
src=callback-src-$$
dst=callback-dst-$$
sudo ip netns add "$src"
trap 'sudo ip netns del "$src"' EXIT
sudo ip netns add "$dst"
trap 'sudo ip netns del "$dst"; sudo ip netns del "$src"' EXIT
sudo ip -n "$src" link add exporter type veth peer name tundrabr0 netns "$dst"
sudo ip -n "$src" addr add 10.42.1.4/32 dev exporter
sudo ip -n "$src" link set exporter up
sudo ip -n "$src" route add 192.168.241.1/32 dev exporter
sudo ip -n "$dst" addr add 192.168.241.1/32 dev tundrabr0
sudo ip -n "$dst" link set tundrabr0 up
sudo ip -n "$dst" route add default dev tundrabr0
sudo ip netns exec "$dst" python3 -Bu ci/safety/reuse.py "$src"
