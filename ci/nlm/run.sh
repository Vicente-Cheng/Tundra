#!/usr/bin/env bash
# Use only on a disposable runner with the upstream CSI driver installed.
set -euo pipefail
: "${KUBECONFIG:?Set KUBECONFIG to the disposable cluster}"
cd "$(dirname "$0")"
ns=tundra-nlm
k() { kubectl -n "$ns" "$@"; }

case "${TUNDRA_CLUSTER:?}" in
  kind)
    first=tundra-worker
    second=tundra-worker2
    # Each worker needs its own status monitor in the same network
    # namespace as the hostNetwork CSI plugin.
    for worker in "$first" "$second"; do
      docker exec "$worker" sh -ec '
        apt-get -o Acquire::Retries=3 update -qq
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nfs-common
        systemctl start rpcbind rpc-statd
        rpcinfo -t 127.0.0.1 100024 1
      '
    done
    pid=$(docker inspect --format '{{.State.Pid}}' "$second")
    net=(nsenter --target "$pid" --net --)
    clients=2
    ;;
  k3s)
    sudo systemctl start rpcbind rpc-statd
    rpcinfo -t 127.0.0.1 100024 1
    first=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')
    second=$first
    net=()
    clients=1
    ;;
  *) exit 2 ;;
esac

mountdir=$(mktemp -d)
kubectl create namespace "$ns"
pv="tundra-nlm-$(k get namespace "$ns" -o jsonpath='{.metadata.uid}')"
cleanup() {
  status=$?
  set +e
  if (( status != 0 )); then
    k get pods,svc,pvc -o wide
    k get events --sort-by=.metadata.creationTimestamp
    k logs -l app=nlm --prefix --tail=100
    k logs -l app=client --prefix --tail=50
    kubectl -n kube-system logs -l app=csi-nfs-node -c nfs --prefix --tail=40
    sudo dmesg | grep -Ei 'lockd|nfs:|nlm|nsm' | tail -50
    if [[ $TUNDRA_CLUSTER == k3s ]]; then
      sudo journalctl -u rpc-statd --no-pager -n 40
      sudo ls -l /var/lib/nfs/sm
    else
      for worker in "$first" "$second"; do
        docker exec "$worker" journalctl -u rpc-statd --no-pager -n 40
      done
    fi
  fi
  if [[ $TUNDRA_CLUSTER == k3s ]]; then sudo rpcdebug -m nlm -c all; fi
  if mountpoint -q "$mountdir"; then sudo umount -lf "$mountdir"; fi
  rmdir "$mountdir"
  k delete pod -l app=client --timeout=60s
  kubectl delete namespace "$ns" --timeout=90s
  kubectl delete pv "$pv" --ignore-not-found --timeout=30s
  exit "$status"
}
trap cleanup EXIT

k create -f server.yaml
ip=$(k get svc nlm -o jsonpath='{.spec.clusterIP}')
echo "ArcticWolf ClusterIP $ip"
head -c 32 /dev/urandom | k create secret generic nlm --from-file=handle.key=/dev/stdin
k create configmap client --from-file=locks.py
sed -e "s/CLUSTER_IP/$ip/g" -e "s/VOLUME_ID/$pv/g" export.yaml | k create -f -
k wait --for=jsonpath='{.status.phase}'=Bound pvc/shared --timeout=60s
k rollout status deployment/nlm --timeout=240s
server_uid() {
  k get pod -l app=nlm -o json |
    jq -er '[.items[] | select(.metadata.deletionTimestamp == null)] | if length == 1 then .[0].metadata.uid else error("expected one live exporter") end'
}
metrics() {
  k exec deploy/nlm -- ./target/release/arcticwolfctl --socket /tmp/admin.sock --json metrics |
    jq -e '.nlm_restart + {held: .nlm_locks.held}'
}
client() {
  sed -e "s/CLUSTER_IP/$ip/g" -e "s/CLIENT_NAME/$1/g" -e "s/WORKER_NAME/$2/g" client.yaml | k create -f -
}
wait_marker() {
  for _ in {1..45}; do
    if k exec holder -- test -e "/tmp/$1"; then return; fi
    sleep 1
  done
  echo "Timeout waiting for holder marker $1" >&2
  return 1
}
probe() {
  echo "CSI peer expects locks to be $1"
  timeout 90s kubectl -n "$ns" exec peer -- python3 /test/locks.py "$1" /data "$ip"
  echo "Direct NFS peer expects locks to be $1"
  sudo timeout 90s python3 locks.py "$1" "$mountdir" "$ip"
}

client holder "$first"
client peer "$second"
k wait --for=condition=Ready pod/holder pod/peer --timeout=180s
k get pods -o wide
wait_marker held
sudo timeout 90s "${net[@]}" mount -t nfs -o nfsvers=3,tcp "$ip:/data" "$mountdir"
probe busy
before=$(server_uid)
metrics | jq -e 'select(.held == 2)'
# Keep kernel diagnostics for lost callbacks on the single-node runner.
if [[ $TUNDRA_CLUSTER == k3s ]]; then sudo rpcdebug -m nlm -s all; fi
echo "Replacing exporter $before with both locks held"
k rollout restart deployment/nlm
k rollout status deployment/nlm --timeout=180s
after=$(server_uid)
[[ -n "$before" && -n "$after" && "$after" != "$before" ]]
echo "New exporter $after"
# The two CSI Pods on k3s share a kernel NFS client. Server counters
# distinguish actual reclaims from purely local lock conflicts.
wait_reclaim() {
  local counters
  for _ in {1..30}; do
    counters=$(metrics)
    if jq -e --argjson n "$clients" \
      '.notified >= $n and .reclaims_granted >= 2 and .reclaims_refused == 0 and .held == 2' \
      <<<"$counters" >/dev/null; then
      echo "$counters"
      return 0
    fi
    sleep 1
  done
  echo "Missing server-side reclaim: $counters" >&2
  return 1
}
wait_reclaim
probe busy
k exec holder -- touch /tmp/release
wait_marker released
probe free
echo "ClusterIP lock recovery passed on $TUNDRA_CLUSTER"
