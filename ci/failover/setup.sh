#!/usr/bin/env bash
# The hosted runner is the control plane and the surviving CSI client.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
if command -v k3s >/dev/null || [[ -e /etc/rancher/k3s/config.yaml ]]; then
  echo "Refusing to configure an existing cluster" >&2
  exit 1
fi
work=$(mktemp -d)
echo "TUNDRA_LAB=$work" >> "$GITHUB_ENV"
sudo apt-get update -qq
sudo apt-get install -y --no-install-recommends qemu-system-x86 qemu-utils cloud-image-utils nftables
curl -fsSL --retry 3 -o "$work/base.img" \
  https://cloud-images.ubuntu.com/releases/noble/release-20261213/ubuntu-24.04-server-cloudimg-amd64.img
echo "ce8aacfc51dca2628edf87901336f21d0443bb9961d8523e727f33d76c2c77e2  $work/base.img" | sha256sum -c -
ssh-keygen -q -t ed25519 -N '' -f "$work/id"
printf '#cloud-config\nssh_authorized_keys:\n  - %s\n' "$(cat "$work/id.pub")" > "$work/user-data"

# Keep node traffic and lock callbacks on a private L2 segment. Each guest
# uses its own user-mode uplink for package and image downloads only.
sudo ip link add tundrabr0 type bridge
sudo ip addr add 192.168.241.1/29 dev tundrabr0
sudo ip link set tundrabr0 up
sudo iptables -I FORWARD -i tundrabr0 -o tundrabr0 -j ACCEPT
accel=(-accel tcg,thread=multi -cpu max)
if [[ -c /dev/kvm ]]; then
  sudo chown "$USER" /dev/kvm
  accel=(-accel kvm -cpu host)
fi
boot() {
  local name=$1 index=$2
  local dir="$work/$name"
  mkdir "$dir"
  qemu-img create -q -f qcow2 -F qcow2 -b "$work/base.img" "$dir/root.img" 16G
  printf 'instance-id: %s\nlocal-hostname: %s\n' "$name" "$name" > "$dir/meta"
  cat > "$dir/network" <<NET
version: 2
ethernets:
  uplink:
    match: {macaddress: "52:54:00:ab:0$index:01"}
    dhcp4: true
  private:
    match: {macaddress: "52:54:00:ab:0$index:02"}
    set-name: private0
    addresses: [192.168.241.$index/29]
NET
  cloud-localds --network-config="$dir/network" "$dir/seed.img" "$work/user-data" "$dir/meta"
  sudo ip tuntap add dev "tundra$index" mode tap user "$USER"
  sudo ip link set "tundra$index" master tundrabr0 up
  echo "Starting $name with ${accel[*]}"
  qemu-system-x86_64 "${accel[@]}" -machine pc -smp 2 -m 3072 -daemonize -display none \
    -qmp "unix:$dir/qmp,server=on,wait=off" -pidfile "$dir/pid" -serial "file:$dir/console" \
    -drive "file=$dir/root.img,format=qcow2,if=virtio" \
    -drive "file=$dir/seed.img,format=raw,if=virtio" \
    -netdev user,id=out -device virtio-net-pci,netdev=out,mac="52:54:00:ab:0$index:01" \
    -netdev tap,id=cluster,ifname="tundra$index",script=no,downscript=no \
    -device virtio-net-pci,netdev=cluster,mac="52:54:00:ab:0$index:02"
}
boot server-a 2
boot server-b 3

sudo mkdir -p /etc/rancher/k3s
sudo tee /etc/rancher/k3s/config.yaml >/dev/null <<'SERVER'
node-name: client-c
node-ip: 192.168.241.1
tls-san: [192.168.241.1]
flannel-iface: tundrabr0
flannel-backend: host-gw
SERVER
ci/setup-k3s.sh
ci/nlm/setup-clients.sh k3s
ci/setup-nfs-csi.sh

# The GRANTED lab runs the standalone metrics-enabled exporter.
if [[ ${1:-} != --csi-only ]]; then
  # Place the controller and the conntrack agent on the surviving node.
  exporter=$(ci/exporter-image.sh)
  echo "ArcticWolf $exporter"
  image="tundra-controller:$(git rev-parse HEAD)"
  docker save "$image" | sudo k3s ctr images import -
  kubectl label node client-c tundra-client=true
  helm install tundra charts/tundra -n tundra-system --create-namespace --wait --timeout 3m \
    --set-string controller.image="$image" --set-string exporter.image="$exporter" \
    --set-json 'exporter.clients=["*"]' --set conntrack.enabled=true \
    --set-string conntrack.nodeSelector.tundra-client=true
  kubectl -n tundra-system rollout status ds/tundra-conntrack --timeout=90s
fi

join_guest() {
  local name=$1 index=$2
  local ssh=(ssh -i "$work/id" -o BatchMode=yes -o ConnectTimeout=5 -o StrictHostKeyChecking=accept-new
    -o UserKnownHostsFile="$work/known_hosts" "ubuntu@192.168.241.$index")
  local deadline=$((SECONDS + 240))
  until "${ssh[@]}" true; do
    if (( SECONDS >= deadline )); then
      tail -50 "$work/$name/console"
      return 1
    fi
    sleep 5
  done
  "${ssh[@]}" 'sudo bash -se' <<'GUEST'
cloud-init status --wait
apt-get -o Acquire::Retries=3 update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nfs-common
modprobe nfs
systemctl start rpcbind rpc-statd
rpcinfo -t 127.0.0.1 100024 1
GUEST
  "${ssh[@]}" 'sudo tee /usr/local/bin/k3s >/dev/null && sudo chmod 755 /usr/local/bin/k3s' < /usr/local/bin/k3s
  sudo cat /var/lib/rancher/k3s/server/agent-token | "${ssh[@]}" 'sudo install -m 600 /dev/stdin /run/k3s-token'
  "${ssh[@]}" "sudo systemd-run --unit=k3s-agent --property=Delegate=yes /usr/local/bin/k3s agent \
    --server https://192.168.241.1:6443 --token-file /run/k3s-token \
    --node-ip 192.168.241.$index --flannel-iface private0 --node-name $name"
  kubectl wait --for=create "node/$name" --timeout=240s
}
join_guest server-a 2
join_guest server-b 3
kubectl wait --for=condition=Ready nodes --all --timeout=180s
kubectl -n kube-system rollout status ds/csi-nfs-node --timeout=180s
kubectl get nodes -o wide
kubectl get nodes -o json | jq -e --arg boot "$(cat /proc/sys/kernel/random/boot_id)" '
  [.items[] | {name: .metadata.name, boot: .status.nodeInfo.bootID}] | sort_by(.name) |
  select(map(.name) == ["client-c","server-a","server-b"] and .[0].boot == $boot
    and all(.[]; .boot | length > 0) and (unique_by(.boot) | length) == 3)'
# Plugin registration may trail DaemonSet readiness on a newly joined node.
deadline=$((SECONDS + 90))
for node in client-c server-a server-b; do
  until kubectl get csinode "$node" -o json | jq -e 'any(.spec.drivers[]?; .name == "nfs.csi.k8s.io")' >/dev/null; do
    if (( SECONDS >= deadline )); then
      echo "Missing NFS CSI registration on $node" >&2
      exit 1
    fi
    sleep 1
  done
  echo "NFS CSI registered on $node"
done
