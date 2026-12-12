#!/usr/bin/env bash
# Run only on a fresh, disposable Linux runner.
set -euo pipefail
if command -v k3s >/dev/null || [[ -e /etc/rancher/k3s/k3s.yaml ]]; then
  echo "This runner already has k3s installed" >&2
  exit 1
fi
sudo apt-get update -qq
sudo apt-get install -y nfs-common
sudo modprobe nfs
# Give the local-path provisioner a filesystem that supports kernel file handles.
volume=$(mktemp)
truncate -s 1G "$volume"
mkfs.ext4 -q "$volume"
sudo mkdir -p /var/lib/rancher/k3s/storage
sudo mount -o loop "$volume" /var/lib/rancher/k3s/storage

installer=$(mktemp)
curl -fsSL --retry 3 https://raw.githubusercontent.com/k3s-io/k3s/86c2c10c51e4340bb8252fff312d74dcafaf39d5/install.sh -o "$installer"
echo "9ca7930c31179d83bc13de20078fd8ad3e1ee00875b31f39a7e524ca4ef7d9de  $installer" | sha256sum -c -
INSTALL_K3S_VERSION="${K3S_VERSION:-v1.37.3+k3s1}" sh "$installer" server --disable traefik --disable servicelb
mkdir -p bin
umask 077
sudo cat /etc/rancher/k3s/k3s.yaml > bin/kubeconfig
export KUBECONFIG="$PWD/bin/kubeconfig"
timeout 120 bash -c 'until kubectl get nodes -o name | grep -q "^node/"; do sleep 2; done'
kubectl wait --for=condition=Ready nodes --all --timeout=120s
kubectl -n kube-system wait --for=create deployment/local-path-provisioner --timeout=120s
kubectl -n kube-system rollout status deployment/local-path-provisioner --timeout=180s
