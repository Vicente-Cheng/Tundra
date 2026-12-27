#!/usr/bin/env bash
# Add an independent CSI peer to the unmodified three-kernel fixture.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
source ci/failover/setup.sh --csi-only
boot client-d 5
join_guest client-d 5
kubectl wait --for=condition=Ready node/client-d --timeout=180s
kubectl -n kube-system rollout status ds/csi-nfs-node --timeout=180s
kubectl get nodes -o json | jq -e '
  [.items[] | {name: .metadata.name, boot: .status.nodeInfo.bootID, kernel: .status.nodeInfo.kernelVersion}] |
  sort_by(.name) | select(map(.name) == ["client-c","client-d","server-a","server-b"]
    and all(.[]; .boot | length > 0) and (unique_by(.boot) | length) == 4)'
sudo env DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 install -y -qq tcpdump tshark
# Preserve original addresses on the VM-to-VM leg even with bridge netfilter.
for pair in '5 4' '4 5'; do
  read -r src dst <<< "$pair"
  sudo iptables -t nat -I POSTROUTING 1 -s "192.168.241.$src" -d "192.168.241.$dst" -j ACCEPT
done
