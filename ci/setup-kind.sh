#!/usr/bin/env bash
# Both workers need ext4 storage because either can host the first PVC consumer.
set -euo pipefail
mkdir -p bin
export KUBECONFIG="$PWD/bin/kubeconfig"
storage=$(mktemp -d)
ci/setup-nfs.sh "$storage"
sudo mkdir "$storage/first" "$storage/second"

image=$(cat ci/kind-image)
kind create cluster --name tundra --image "$image" --wait 180s --config - <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
- role: worker
  extraMounts:
  - hostPath: $storage/first
    containerPath: /var/local-path-provisioner
- role: worker
  extraMounts:
  - hostPath: $storage/second
    containerPath: /var/local-path-provisioner
YAML
kubectl wait --for=condition=Ready node/tundra-worker node/tundra-worker2 --timeout=180s
kubectl -n local-path-storage rollout status deployment/local-path-provisioner --timeout=180s
