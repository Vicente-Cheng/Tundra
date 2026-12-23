#!/usr/bin/env bash
# Run the E39 baseline alone or keep both clients alive for E40.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
scenario=${1:-E39}
[[ $scenario == E39 || $scenario == E40 ]]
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
client holder client-c
client peer server-b
k wait --for=condition=Ready pod/holder pod/peer --timeout=180s
k get pods -o wide
marker held
holder_uid=$(k get pod holder -o jsonpath='{.metadata.uid}')
probe busy
if [[ $scenario == E40 ]]; then
  k exec holder -- touch /tmp/trace-heartbeats
fi
k exec holder -- touch /tmp/checkpoint-0
marker heartbeat-0.json
k exec holder -- cat /tmp/heartbeat-0.json | jq -e 'select(.samples > 0 and .fsync >= 0)'
sudo nft -n list table ip "$table" | grep -E 'counter packets [1-9]'
if [[ $scenario == E40 ]]; then
  python3 -u ci/failover/planned.py "$export_uid"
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
if [[ $scenario == E40 ]]; then
  echo "Both locks excluded the peer after grace and were acquired after release. Cleanup passed." >> "$GITHUB_STEP_SUMMARY"
fi
