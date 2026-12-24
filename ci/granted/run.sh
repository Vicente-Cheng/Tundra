#!/usr/bin/env bash
# Run one isolated handoff on the disposable three-kernel lab.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
scenario=$1
api=$2
[[ $api == flock || $api == fcntl ]]
[[ $scenario =~ ^E42-[ABCD]$ ]]
ns="granted-$api"
k() { kubectl -n "$ns" "$@"; }
image=$(ci/exporter-image.sh)
enabled=true
if [[ $scenario == E42-C ]]; then enabled=false; fi
echo "$scenario $api ArcticWolf $image tell_waiters=$enabled"
kubectl create namespace "$ns"
k create -f ci/nlm/server.yaml
ip=$(k get service nlm -o jsonpath='{.spec.clusterIP}')
head -c 32 /dev/urandom | k create secret generic nlm --from-file=handle.key=/dev/stdin

# Use the standalone NLM fixture. Create the CSI volume only after A has an IP.
fixture=$(sed -e "s/VOLUME_ID/$ns/g" -e "s/CLUSTER_IP/$ip/g" ci/nlm/export.yaml |
  k create --dry-run=client -f - -o json |
  jq -s '[.[] | if .kind == "List" then .items[] else . end]')
jq -c --arg image "$image" --arg enabled "$enabled" '
  .[] |
  if .kind == "ConfigMap" then
    .data["config.toml"] |= sub("\\[locks\\]"; "[locks]\ntell_waiters = " + $enabled)
  elif .kind == "Deployment" then
    .spec.template.spec.nodeSelector = {"kubernetes.io/hostname": "server-a"} |
    .spec.template.spec.containers[0].image = $image
  else empty end' <<<"$fixture" | while read -r object; do k create -f - <<<"$object"; done
k rollout status deployment/nlm --timeout=240s
ready=$SECONDS
exporter() {
  k get pods -l app=nlm -o json | jq -er --arg image "$image" '
    .items | select(length == 1) | .[0] |
    select(.spec.nodeName == "server-a" and .spec.containers[0].image == $image and
           .status.containerStatuses[0].restartCount == 0) |
    [.metadata.uid, .status.podIP] | @tsv'
}
original=$(exporter)
pod_ip=${original#*$'\t'}
[[ -n $pod_ip && -n $ip && $ip != "$pod_ip" ]]
target=$ip
if [[ $scenario == E42-A ]]; then target=$pod_ip; fi
echo "Pod IP $pod_ip ClusterIP $ip CSI target $target"
jq -c --arg ns "$ns" --arg target "$target" '
  .[] |
  if .kind == "PersistentVolume" then
    .spec.claimRef.namespace = $ns | .spec.csi.volumeAttributes.server = $target
  elif .kind == "PersistentVolumeClaim" then .
  else empty end' <<<"$fixture" | while read -r object; do k create -f - <<<"$object"; done
k create configmap client --from-file=ci/nlm/locks.py --from-file=ci/granted/client.py
client() {
  sed -e "s/CLIENT_NAME/$1/g" -e "s/WORKER_NAME/$2/g" ci/nlm/client.yaml |
    k create --dry-run=client -f - -o json |
    jq '.spec.containers[0].command = ["sleep", "900"]' | k create -f -
}
# With bridge netfilter the runner can masquerade B's traffic to A's Pod.
# Keep B identifiable before opening any CSI connections. A and the bridge
# must also preserve the Pod source on new connections back to B.
guest=(ssh -i "$TUNDRA_LAB/id" -o BatchMode=yes -o ConnectTimeout=5
  -o UserKnownHostsFile="$TUNDRA_LAB/known_hosts")
waiter=192.168.241.3
[[ $pod_ip =~ ^10\.42\.[0-9]+\.[0-9]+$ ]]
sudo iptables -t nat -I POSTROUTING 1 -p tcp -s "$waiter" -d "$pod_ip" -j ACCEPT
sudo iptables -t nat -I POSTROUTING 1 -p tcp -s "$pod_ip" -d "$waiter" -j ACCEPT
"${guest[@]}" ubuntu@192.168.241.2 \
  "command -v iptables >/dev/null || sudo apt-get install -y -qq iptables
   sudo iptables -t nat -I POSTROUTING 1 -p tcp -s $pod_ip -d $waiter -j ACCEPT"

client holder client-c
client waiter server-b
k wait --for=condition=Ready pod/holder pod/waiter --timeout=180s
k get pods -o wide

# Query B's kernel after the CSI mount. Log SYN headers on B's TAP only.
port=$("${guest[@]}" "ubuntu@$waiter" 'rpcinfo -p' |
  awk '$1 == 100021 && $2 == 4 && $3 == "tcp" {print $4}')
[[ $port =~ ^[0-9]+$ ]]
echo "Waiter lockd $waiter:$port"
# ArcticWolf avoids callbacks to ambiguous waiters during its first 35 seconds.
while (( SECONDS - ready < 40 )); do sleep 1; done
# Only E42-D changes what B's local lock manager sees. SSH passes
# arguments through a remote shell, so restrict them before sending.
callback() {
  "${guest[@]}" "ubuntu@$waiter" sudo python3 - "$1" "$pod_ip" "$ip" "$port" < ci/granted/callback.py
}
installed=false
cleanup() {
  if [[ -n ${capture:-} ]]; then stop_capture; fi
  if [[ $installed == true ]]; then
    callback verify || true
    callback remove
  fi
}
trap cleanup EXIT
if [[ $scenario == E42-D ]]; then
  [[ $ip =~ ^10\.43\.[0-9]+\.[0-9]+$ ]]
  "${guest[@]}" "ubuntu@$waiter" 'command -v nft >/dev/null || sudo apt-get install -y -qq nftables'
  callback install
  installed=true
  # The same lockd port, reached from C instead of the exporter.
  python3 - "$waiter" "$port" <<'PYTHON'
import socket
import sys

with socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=5,
                              source_address=("192.168.241.1", 0)):
    pass
PYTHON
fi
trace="$TUNDRA_LAB/$api.syn"
sudo -n timeout 140 tcpdump -nn -tt -l -i tundra3 -s 96 \
  "ip and dst host $waiter and tcp dst port $port and tcp[tcpflags] & tcp-syn != 0" > "$trace" &
capture=$!
stop_capture() {
  sudo -n kill -TERM "$capture" 2>/dev/null || true
  wait "$capture" || true
  capture=
  cat "$trace"
}
sleep 1
sudo -n kill -0 "$capture"
python3 -u ci/granted/handoff.py "$ns" "$scenario" "$api" "$target"
sleep 1 # Let tcpdump drain the capture buffer.
stop_capture
if [[ $installed == true ]]; then
  callback verify
  callback remove
  installed=false
fi
trap - EXIT
[[ $(exporter) == "$original" ]]
k logs deployment/nlm | grep -F "NLM client $waiter " | grep -F 'recorded,'
if [[ $enabled == true ]]; then
  grep -F "IP $pod_ip." "$trace"
fi
k delete pod holder waiter --timeout=90s
kubectl delete namespace "$ns" --timeout=120s
kubectl delete pv "$ns" --timeout=60s
