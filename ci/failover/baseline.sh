#!/usr/bin/env bash
# E40 and E41 keep the original E39 clients alive throughout the transfer.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
scenario=${1:-E39}
[[ $scenario == E39 || $scenario == E40 || $scenario == E41 ]]
active=server-a
k() { kubectl -n tundra-lab "$@"; }
k create -f - <<'YAML'
apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: shared-files
spec:
  source:
    persistentVolumeClaim: {claimName: data}
  exportPath: /data
  readOnly: false
  locking:
    enabled: true
    state: {existingClaim: state}
YAML
k wait --for=condition=Ready nfsexport/shared-files --timeout=240s
export_uid=$(k get nfsexport shared-files -o jsonpath='{.metadata.uid}')
ip=$(k get svc "nfs-$export_uid" -o jsonpath='{.spec.clusterIP}')
[[ -n "$ip" && $(k get nfsexport shared-files -o jsonpath='{.status.endpoint.server}') == "$ip" ]]
[[ $(k get pod -l "storage.polr.io/export-uid=$export_uid" -o jsonpath='{.items[*].spec.nodeName}') == server-a ]]
python3 examples/nfs-csi/render.py tundra-lab shared-files shared | k create -f -
[[ $(k get pv "tundra-$export_uid" -o jsonpath='{.spec.mountOptions[*]}') == 'nfsvers=3 tcp' ]]
k create configmap client --from-file=ci/nlm/locks.py --from-file=ci/recovery/io_probe.py
client() {
  sed -e "s/CLUSTER_IP/$ip/g" -e "s/CLIENT_NAME/$1/g" -e "s/WORKER_NAME/$2/g" ci/nlm/client.yaml | k create -f -
}
marker() {
  k exec holder -- timeout 90 sh -c "until test -e /tmp/$1; do sleep 1; done"
}
probe() {
  timeout 90 kubectl -n tundra-lab exec peer -- python3 /test/locks.py "$1" /data "$ip"
}
# Wait for the agent to see this Service before starting the first client.
table="tundra_auto_$(printf 'tundra-system/tundra' | sha256sum | cut -c1-12)"
for _ in {1..30}; do
  if sudo nft -n list set ip "$table" services | grep -Fwq "$ip"; then break; fi
  sleep 1
done
sudo nft -n list set ip "$table" services | grep -Fw "$ip"
# The runner bridge also sees forwarded guest traffic. Preserve B's address
# before the CSI driver opens connections so the server can call B directly.
pod_ip=$(k get pod -l "storage.polr.io/export-uid=$export_uid" -o jsonpath='{.items[0].status.podIP}')
[[ $pod_ip =~ ^10\.42\.[0-9]+\.[0-9]+$ ]]
sudo iptables -t nat -I POSTROUTING 1 -p tcp -s 192.168.241.3 -d "$pod_ip" -j ACCEPT
sudo iptables -t nat -I POSTROUTING 1 -p tcp -s "$pod_ip" -d 192.168.241.3 -j ACCEPT
client holder client-c
client peer server-b
k wait --for=condition=Ready pod/holder pod/peer --timeout=180s
k get pods -o wide
marker held
holder_uid=$(k get pod holder -o jsonpath='{.metadata.uid}')
probe busy
k logs -l "storage.polr.io/export-uid=$export_uid" -c arcticwolf --tail=-1 |
  python3 ci/failover/clients.py
if [[ $scenario != E39 ]]; then
  k exec holder -- touch /tmp/trace-heartbeats
fi
k exec holder -- touch /tmp/checkpoint-0
marker heartbeat-0.json
k exec holder -- cat /tmp/heartbeat-0.json | jq -e 'select(.samples > 0 and .fsync >= 0)'
sudo nft -n list table ip "$table" | grep -E 'counter packets [1-9]'
if [[ $scenario != E39 ]]; then
  python3 -u ci/failover/transfer.py "$export_uid" "$scenario"
  active=server-b
  echo "Checking exclusion after grace on B"
  probe busy
fi
k exec holder -- touch /tmp/release
marker released
probe free
[[ $(k get pod holder -o jsonpath='{.metadata.uid}') == "$holder_uid" ]]
k delete pod holder peer --timeout=90s
k delete nfsexport shared-files --cascade=foreground --timeout=120s
python3 ci/failover/disks.py detach "$active"
echo "$scenario passed on $active with holder client-c and peer server-b"
if [[ $scenario != E39 ]]; then
  echo "Both locks excluded the peer after grace and were acquired after release. Cleanup passed." >> "$GITHUB_STEP_SUMMARY"
fi
