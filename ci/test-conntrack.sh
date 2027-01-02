#!/usr/bin/env bash
# Run on the disposable, single-node k3s runner after E13 uninstalls Tundra.
set -euo pipefail
: "${KUBECONFIG:?Expected the disposable k3s config}"
chart=${TUNDRA_RELEASE_CHART:-}
overrides=()
if [[ -z "$chart" ]]; then
  chart="bin/tundra-$(helm show chart charts/tundra | awk '/^version:/ {print $2}').tgz"
  overrides=(--set-string controller.image="tundra-controller:$(git rev-parse HEAD)"
             --set-string exporter.image="$(cat bin/e2e-logs/image.txt)" --set-json 'exporter.clients=["*"]')
fi
ns=tundra-agent-test
release=scope
id=$(printf '%s/%s' "$ns" "$release" | sha256sum | cut -c1-12)
table=tundra_auto_$id
k() { kubectl -n "$ns" "$@"; }
nft() { sudo -n nft -n "$@"; }
global_timeout() { sysctl -n net.netfilter.nf_conntrack_tcp_timeout_syn_sent; }
upgrade() {
  helm upgrade --install "$release" "$chart" -n "$ns" \
    "${overrides[@]}" \
    --set conntrack.enabled="$1" --wait --timeout 3m
}
cleanup() {
  local status=$?
  set +e
  if (( status )); then
    k get pods -o wide
    k get events
    k logs daemonset/scope-conntrack --tail=60
    nft list table ip "$table"
  fi
  helm uninstall "$release" -n "$ns" --wait --ignore-not-found
  kubectl delete namespace "$ns" --wait=false
  exit "$status"
}
check_ip() {
  local ip=${1:?Expected an IP} wanted=$2 limit=${3:-12} current i
  for ((i=0; i<limit; i++)); do
    current=$(nft list set ip "$table" services)
    if grep -Fwq "$ip" <<<"$current"; then
      [[ "$wanted" == present ]] && return 0
    elif [[ "$wanted" == absent ]]; then
      return 0
    fi
    sleep 1
  done
  echo "Expected $ip $wanted in $current" >&2
  return 1
}
create_export() {
  k create -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $1
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 32Mi
---
apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: $1
spec:
  source:
    persistentVolumeClaim:
      claimName: $1
  exportPath: /$1
YAML
  k wait --for=condition=Ready "nfsexport/$1" --timeout=120s
}
no_table() {
  local tables
  tables=$(nft list tables)
  ! grep -Fxq "table ip $table" <<<"$tables"
}

sudo -n apt-get install -y nftables
before=$(global_timeout)
no_table
kubectl create namespace "$ns"
trap cleanup EXIT
upgrade false
create_export first
first=$(k get nfsexport first -o jsonpath='{.status.endpoint.server}')
uid=$(k get nfsexport first -o jsonpath='{.metadata.uid}')
no_table
upgrade true
k rollout status daemonset/scope-conntrack --timeout=60s
check_ip "$first" present
create_export second
second=$(k get nfsexport second -o jsonpath='{.status.endpoint.server}')
check_ip "$second" present
timeout 5 bash -c 'exec 3<>/dev/tcp/$1/2049' _ "$first"
nft list table ip "$table" | tee bin/e2e-logs/conntrack.txt
grep -Eq 'counter packets [1-9]' bin/e2e-logs/conntrack.txt
echo "Verified initial discovery, new export and a matching TCP SYN"

k delete pod -l app.kubernetes.io/name=tundra-conntrack --wait
k rollout status daemonset/scope-conntrack --timeout=90s
check_ip "$first" present
check_ip "$second" present
echo "Verified resync after Pod replacement"

# Stop the manager so it cannot race an intentional Service IP reuse.
k scale deployment/scope --replicas=0
k wait --for=delete pod -l app.kubernetes.io/name=tundra --timeout=60s
k delete service "nfs-$uid"
k create -f - <<YAML
apiVersion: v1
kind: Service
metadata:
  name: unrelated
spec:
  clusterIP: "$first"
  ports:
    - port: 2049
      protocol: TCP
YAML
check_ip "$first" absent
check_ip "$second" present
echo "Verified Service deletion and reuse by an unrelated TCP/2049 Service"

binding=$(k get clusterrolebinding -l app.kubernetes.io/instance=scope -o name | grep -- '-conntrack$')
kubectl get "$binding" -o json | python3 -c '
import json, sys
b = json.load(sys.stdin)
b["metadata"] = {"name": b["metadata"]["name"], "labels": b["metadata"]["labels"], "annotations": b["metadata"]["annotations"]}
json.dump(b, sys.stdout)
' > bin/agent-binding.json
kubectl delete "$binding"
check_ip "$second" absent 90
kubectl create -f bin/agent-binding.json
check_ip "$second" present 30
check_ip "$first" absent
echo "Verified kernel expiry during API denial and recovery after RBAC restoration"

k delete nfsexport first second
check_ip "$second" absent
k scale deployment/scope --replicas=1
create_export third
third=$(k get nfsexport third -o jsonpath='{.status.endpoint.server}')
check_ip "$third" present
upgrade false
k wait --for=delete pod -l app.kubernetes.io/name=tundra-conntrack --timeout=60s
no_table
[[ "$(global_timeout)" == "$before" ]]
echo "Verified export deletion, disable cleanup and unchanged global timeout ($before s)"
