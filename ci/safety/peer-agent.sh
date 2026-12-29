#!/usr/bin/env bash
# B is a separate client pool. It does not receive C's callback SNAT rules.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted && ${TUNDRA_TRACK_RECONNECTS:-} == both ]]
image="tundra-controller:$(git rev-parse HEAD)"
peer=(ssh -i "$TUNDRA_LAB/id" -o BatchMode=yes -o StrictHostKeyChecking=yes
      -o "UserKnownHostsFile=$TUNDRA_LAB/known_hosts" ubuntu@192.168.241.3)
docker save "$image" | "${peer[@]}" "sudo k3s ctr images import -"
"${peer[@]}" 'command -v nft >/dev/null || sudo apt-get -o Acquire::Retries=3 install -y -qq nftables'

# Render just the node agent and its RBAC. Keep the existing manager on C.
helm template tundra-peer charts/tundra -n tundra-system -s templates/conntrack.yaml \
  --set-string controller.image="$image" --set conntrack.enabled=true \
  --set-json 'conntrack.nodeSelector={"kubernetes.io/hostname":"server-b"}' |
  kubectl -n tundra-system create -f -
kubectl -n tundra-system rollout status ds/tundra-peer-conntrack --timeout=120s
kubectl -n tundra-system get pods -l app.kubernetes.io/instance=tundra-peer -o json |
  jq -e 'select(.items | length == 1) | .items[0] |
         select(.spec.nodeName == "server-b" and .status.containerStatuses[0].ready) | .metadata.uid'
