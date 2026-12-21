#!/usr/bin/env bash
# Run from the repository root on a fresh, disposable Linux VM.
set -euo pipefail
export PATH="$PWD/bin:$PATH" KUBECONFIG="$PWD/bin/kubeconfig"
ci/install-tool.sh kind
ci/install-tool.sh helm
clusters=$(kind get clusters)
if [[ -e "$KUBECONFIG" || -L "$KUBECONFIG" ]] || grep -qx tundra <<<"$clusters"; then
  echo "Use a fresh VM without bin/kubeconfig or a kind cluster named tundra." >&2
  exit 1
fi
ci/setup-kind.sh
trap 'kind delete cluster --name tundra' EXIT
ci/setup-nfs-csi.sh

# Seed the RWO claim before Tundra exists. Keep the writer running.
kubectl create -f demo/source.yaml
kubectl wait --for=condition=Ready pod/writer --timeout=180s
source_uid=$(kubectl get pvc reports-data -o jsonpath='{.metadata.uid}')
cp config/samples/storage_v1alpha1_nfsexport.yaml bin/reports.yaml
mkdir -p bin/demo

# Save commands and stdout for VHS. Only publish a transcript after verification.
out=$(mktemp -d)
run() {
  printf '$ %s\n' "$*" >> "$out/$scene.txt"
  "$@" | tee -a "$out/$scene.txt"
}

scene=source
run kubectl get pvc reports-data -o custom-columns=PVC:.metadata.name,MODE:.spec.accessModes
run kubectl exec writer -- cat /data/hello.txt

scene=install
run kubectl get csidriver nfs.csi.k8s.io -o name
run helm install tundra oci://ghcr.io/vicente-cheng/charts/tundra \
  --version 0.3.0-rc2 -n tundra-system --create-namespace --wait

scene=export
run cat bin/reports.yaml
run kubectl create -f bin/reports.yaml

scene=bind
run kubectl wait --for=condition=Ready nfsexport/reports --timeout=3m
run kubectl get nfsexport reports
render=(python3 examples/nfs-csi/render.py default reports reports-nfs)
echo "$ ${render[*]} > bin/binding.yaml" >> "$out/$scene.txt"
"${render[@]}" > bin/binding.yaml
run kubectl create -f bin/binding.yaml
kubectl wait --for=jsonpath='{.status.phase}'=Bound pvc/reports-nfs --timeout=2m

scene=read
run kubectl create -f demo/reader.yaml
run kubectl wait --for=condition=Ready pod/reader --timeout=3m
run kubectl get pods -l demo=reports -o custom-columns=POD:.metadata.name,NODE:.spec.nodeName
run kubectl exec reader -- cat /reports/hello.txt

# Confirm placement, the original data and a change made after the remote mount.
[[ $(kubectl get pod writer -o jsonpath='{.spec.nodeName}') == tundra-worker ]]
[[ $(kubectl get pod reader -o jsonpath='{.spec.nodeName}') == tundra-worker2 ]]
[[ $(kubectl get nfsexport reports -o jsonpath='{.status.sourcePVCUID}') == "$source_uid" ]]
kubectl exec reader -- cat /proc/mounts | grep -E ':/reports /reports nfs ro,.*vers=3,'
[[ $(kubectl exec reader -- cat /reports/hello.txt) == 'Report 01  |  Ready for review' ]]

scene=update
echo "$ echo 'Report 02  |  Approved' | kubectl exec -i writer -- tee -a /data/hello.txt" >> "$out/$scene.txt"
echo 'Report 02  |  Approved' | kubectl exec -i writer -- tee -a /data/hello.txt >> "$out/$scene.txt"
expected=$'Report 01  |  Ready for review\nReport 02  |  Approved'
for pod in writer reader; do
  path=/data/hello.txt
  if [[ "$pod" == reader ]]; then path=/reports/hello.txt; fi
  run kubectl exec "$pod" -- cat "$path" > "$out/$pod.log"
  diff -u <(echo "$expected") "$out/$pod.log"
done
cat "$out/update.txt"
cp "$out"/*.txt bin/demo/
