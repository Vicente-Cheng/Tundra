#!/usr/bin/env bash
# Install a separate, pinned driver release on a fresh CI cluster.
set -euo pipefail
: "${KUBECONFIG:?Set KUBECONFIG to the disposable test cluster}"
chart=bin/csi-driver-nfs-4.13.6.tgz
curl -fsSL --retry 3 -o "$chart" \
  https://raw.githubusercontent.com/kubernetes-csi/csi-driver-nfs/v4.13.6/charts/v4.13.6/csi-driver-nfs-4.13.6.tgz
echo "4b471fb134bfea4fcaa3dc3342a67acd646431b746c673c978327353db5d22da  $chart" | sha256sum -c -
helm install csi-driver-nfs "$chart" --namespace kube-system \
  -f ci/nfs-csi-values.yaml --wait --timeout 5m
kubectl -n kube-system rollout status daemonset/csi-nfs-node --timeout=120s
