#!/usr/bin/env bash
# E52 runs after the ordinary chart tests in the disposable CI cluster.
set -euo pipefail
: "${KUBECONFIG:?Expected the disposable k3s config}"
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
chart="bin/tundra-$(helm show chart charts/tundra | awk '/^version:/ {print $2}').tgz"
system=tundra-ha-system
tenant=tundra-ha-test
tenant_kubectl() { kubectl -n "$tenant" "$@"; }
manager_kubectl() { kubectl -n "$system" "$@"; }
install_controller() {
  helm upgrade --install ha "$chart" -n "$system" --wait --timeout 3m \
    --set-string controller.image="tundra-controller:$(git rev-parse HEAD)" \
    --set controller.standardHA="$1"
}
expect_offline() {
  tenant_kubectl wait --timeout=90s --for="jsonpath={.status.conditions[0].reason}=$1" nfsexport/data
  [[ -z $(tenant_kubectl get nfsexport/data -o jsonpath='{.status.endpoint}') ]]
  [[ -z $(tenant_kubectl get deploy,pods -l "storage.polr.io/export-uid=$uid" -o name) ]]
  echo "E52 $1 with no endpoint or ordinary writer"
}
cleanup() {
  local status=$?
  set +e
  if ((status)); then
    tenant_kubectl get nfsexport/data -o yaml
    manager_kubectl logs deployment/ha --tail=60
  fi
  helm uninstall ha -n "$system" --wait --ignore-not-found
  kubectl delete namespace "$system" "$tenant" --wait=false
  exit "$status"
}

kubectl create namespace "$system"
kubectl create namespace "$tenant"
trap cleanup EXIT
install_controller false
tenant_kubectl create -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 32Mi
---
apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: data
spec:
  source:
    persistentVolumeClaim:
      claimName: data
  exportPath: /data
  locking:
    enabled: true
  haMode: Standard
YAML
uid=$(tenant_kubectl get nfsexport/data -o jsonpath='{.metadata.uid}')
expect_offline HADisabled
tenant_kubectl create configmap "tundra-ha-$uid" --from-literal=checkpoint.json=invalid
install_controller true
expect_offline HAProviderPending

# An expired synthetic transfer can only reach ManualRequired. This fixture
# never supplies a fence proof or performs a hardware action.
ip=$(tenant_kubectl get service "nfs-$uid" -o jsonpath='{.spec.clusterIP}')
tenant_kubectl get nfsexport/data -o json | python3 -c '
import json, sys
e = json.load(sys.stdin)
meta, status = e["metadata"], e["status"]
op = dict(ProviderID="test", ClusterID="lab", ID="expired", ExportUID=meta["uid"],
          Generation=meta["generation"], ServiceUID=status["ha"]["serviceUID"],
          ClusterIP=sys.argv[1], ExportPath="/data", HandleKeyDigest=status["handleKeyDigest"],
          Data=dict(ClaimUID=status["sourcePVCUID"], VolumeID="first"),
          State=dict(ClaimUID=status["statePVCUID"], VolumeID="second"),
          Source=dict(NodeUID="a", InstanceID="vm-a", PodUID="old"), SourceIP="192.0.2.9",
          Successor=dict(NodeUID="b", InstanceID="vm-b", PodUID="new"), PreviousEpoch=1)
print(json.dumps(dict(Version=dict(OperationID="expired", Term=1, Revision=1),
    Transfer=dict(Operation=op, PlanDigest="clients", SpecDigest="sha256:"+"a"*64,
                  Deadline="2000-01-01T00:00:00Z", Phase="AwaitFence"))))
' "$ip" > bin/ha-checkpoint.json
manager_kubectl create configmap "tundra-ha-$uid" --from-file=checkpoint.json=bin/ha-checkpoint.json
expect_offline ManualRequired
journal_version=$(manager_kubectl get configmap "tundra-ha-$uid" -o jsonpath='{.metadata.resourceVersion}')
manager_kubectl rollout restart deployment/ha
manager_kubectl rollout status deployment/ha --timeout=120s
# A new generation forces a fresh status write by the restarted manager.
tenant_kubectl patch nfsexport/data --type=merge -p '{"spec":{"squash":"all"}}'
tenant_kubectl wait --for=jsonpath='{.status.observedGeneration}'=2 --timeout=90s nfsexport/data
expect_offline HAInvalidCheckpoint
[[ $(manager_kubectl get configmap "tundra-ha-$uid" -o jsonpath='{.metadata.resourceVersion}') == "$journal_version" ]]
echo "E52 restarted manager rejected the changed export without replacing the journal"
