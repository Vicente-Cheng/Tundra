#!/usr/bin/env bash
# Disposable GitHub runner only. The runner and guest are both CSI clients.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
if command -v k3s >/dev/null || [[ -e /etc/rancher/k3s/config.yaml ]]; then
  echo "Refusing to configure an existing cluster" >&2
  exit 1
fi
work=$(mktemp -d)
sudo apt-get update -qq
sudo apt-get install -y --no-install-recommends qemu-system-x86 qemu-utils cloud-image-utils tcpdump
curl -fsSL --retry 3 -o "$work/agent.img" \
  https://cloud-images.ubuntu.com/releases/noble/release-20261213/ubuntu-24.04-server-cloudimg-amd64.img
echo "ce8aacfc51dca2628edf87901336f21d0443bb9961d8523e727f33d76c2c77e2  $work/agent.img" | sha256sum -c -
qemu-img resize "$work/agent.img" 16G
ssh-keygen -q -t ed25519 -N '' -f "$work/id"
cat > "$work/user-data" <<CLOUD
#cloud-config
ssh_authorized_keys:
  - $(cat "$work/id.pub")
CLOUD
printf 'instance-id: tundra-agent\nlocal-hostname: tundra-agent\n' > "$work/meta-data"
# Only image pulls and apt use the user-mode uplink. Keep cluster traffic
# and NSM callbacks on a private, directly connected network.
cat > "$work/network-config" <<'NETWORK'
version: 2
ethernets:
  uplink:
    match: {macaddress: "52:54:00:ab:cd:01"}
    dhcp4: true
  private:
    match: {macaddress: "52:54:00:ab:cd:02"}
    set-name: private0
    addresses: [192.168.241.2/30]
NETWORK
cloud-localds --network-config="$work/network-config" "$work/seed.img" "$work/user-data" "$work/meta-data"
sudo ip tuntap add dev tundra0 mode tap user "$USER"
sudo ip addr add 192.168.241.1/30 dev tundra0
sudo ip link set tundra0 up
accel=(-accel tcg,thread=multi -cpu max)
if [[ -c /dev/kvm ]]; then
  sudo chown "$USER" /dev/kvm
  accel=(-accel kvm -cpu host)
fi
echo "Starting guest with ${accel[*]}"
qemu-system-x86_64 "${accel[@]}" -smp 2 -m 4096 -daemonize -display none \
  -serial "file:$work/console" -drive "file=$work/agent.img,format=qcow2,if=virtio" \
  -drive "file=$work/seed.img,format=raw,if=virtio" \
  -netdev user,id=out -device virtio-net-pci,netdev=out,mac=52:54:00:ab:cd:01 \
  -netdev tap,id=cluster,ifname=tundra0,script=no,downscript=no \
  -device virtio-net-pci,netdev=cluster,mac=52:54:00:ab:cd:02

sudo mkdir -p /etc/rancher/k3s
sudo tee /etc/rancher/k3s/config.yaml >/dev/null <<'SERVER'
node-name: tundra-server
node-ip: 192.168.241.1
tls-san: [192.168.241.1]
flannel-iface: tundra0
flannel-backend: host-gw
SERVER
ci/setup-k3s.sh
guest() {
  ssh -i "$work/id" -o BatchMode=yes -o ConnectTimeout=5 -o StrictHostKeyChecking=accept-new \
    -o UserKnownHostsFile="$work/known_hosts" ubuntu@192.168.241.2 "$@"
}
deadline=$((SECONDS + 240))
until guest true; do
  if (( SECONDS >= deadline )); then
    tail -60 "$work/console"
    exit 1
  fi
  sleep 5
done
guest 'sudo bash -se' <<'GUEST'
cloud-init status --wait
apt-get -o Acquire::Retries=3 update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nfs-common conntrack iproute2
modprobe nfs
systemctl start rpcbind rpc-statd
rpcinfo -t 127.0.0.1 100024 1
GUEST
# Run the same k3s binary on both kernels. Keep the token out of the logs.
guest 'sudo tee /usr/local/bin/k3s >/dev/null && sudo chmod 755 /usr/local/bin/k3s' < /usr/local/bin/k3s
sudo cat /var/lib/rancher/k3s/server/agent-token | guest 'sudo install -m 600 /dev/stdin /run/k3s-token'
guest 'sudo systemd-run --unit=k3s-agent --property=Delegate=yes /usr/local/bin/k3s agent \
  --server https://192.168.241.1:6443 --token-file /run/k3s-token \
  --node-ip 192.168.241.2 --flannel-iface private0 --node-name tundra-agent'
kubectl wait --for=create node/tundra-agent --timeout=240s
kubectl wait --for=condition=Ready nodes --all --timeout=180s
kubectl get nodes -o wide
if [[ ${TUNDRA_CONNTRACK_AB:-} == true ]]; then
  if [[ ${TUNDRA_SCOPED:-} == true ]]; then
    guest 'sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nftables &&
      sudo install -d -m 755 /run/tundra-scoped'
    guest 'sudo install -m 644 /dev/stdin /run/tundra-scoped/nfs_timeout.py' < examples/conntrack/nfs_timeout.py
    guest 'sudo install -m 644 /dev/stdin /run/tundra-scoped/check_scope.py' < ci/recovery/check_scope.py
    guest 'sudo unshare --net python3 /run/tundra-scoped/check_scope.py'
  fi
  # Only this disposable guest may run the timeout experiment.
  guest 'test "$(cat /proc/sys/net/netfilter/nf_conntrack_tcp_timeout_syn_sent)" = 120 &&
    sudo touch /run/tundra-conntrack-experiment'
fi
# Keep the guest key outside the workspace and artifact paths.
echo "TUNDRA_RECOVERY_GUEST=$work" >> "$GITHUB_ENV"
