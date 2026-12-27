#!/usr/bin/env bash
# Run over SSH only inside the two disposable storage guests.
set -euo pipefail
trap 'echo "Server setup stopped on $HOSTNAME at line $LINENO" >&2' ERR
phase=$1 server=$2 image=$3 holder=$4
[[ $(hostname) =~ ^server-[ab]$ && $holder =~ ^[A-Za-z0-9.-]+$ ]]
[[ $image =~ ^ghcr.io/polrstorage/arcticwolf@sha256:[0-9a-f]{64}$ ]]
vip=192.168.241.4
state=/mnt/tundra-state/volume
if [[ $phase == prepare ]]; then
  export DEBIAN_FRONTEND=noninteractive
  printf '192.168.241.1 %s\n192.168.241.5 client-d\n' "$holder" >> /etc/hosts
  apt-get -o Acquire::Retries=3 install -y -qq iputils-arping
  case $server in
    knfsd)
      systemctl mask nfs-server.service nfs-kernel-server.service
      apt-get -o Acquire::Retries=3 install -y -qq nfs-kernel-server
      modprobe nfsd
      mountpoint -q /proc/fs/nfsd || mount -t nfsd nfsd /proc/fs/nfsd
      sysctl -w fs.nfs.nlm_tcpport=4045
      dpkg-query -W nfs-kernel-server
      ;;
    ganesha)
      systemctl mask nfs-ganesha.service
      apt-get -o Acquire::Retries=3 install -y -qq nfs-ganesha nfs-ganesha-vfs
      dpkg-query -W nfs-ganesha nfs-ganesha-vfs
      ;;
    arcticwolf)
      k3s ctr images pull "$image" >/dev/null
      systemctl stop rpc-statd rpcbind.socket rpcbind.service
      echo "$image"
      ;;
    *) exit 2 ;;
  esac
  exit
fi

[[ $phase == start ]]
for disk in data state; do
  mountpoint -q "/mnt/tundra-$disk"
done
mkdir /data
mount --bind /mnt/tundra-data /data
chmod 0777 /data
if [[ $(hostname) == server-a ]]; then
  head -c 36 /dev/zero > /data/marker
  chmod 0666 /data/marker
fi
ip address add "$vip/32" dev private0
arping -U -c 2 -I private0 "$vip" || true
if [[ $server == arcticwolf ]]; then
  if [[ $(hostname) == server-a ]]; then
    (umask 077; head -c 32 /dev/urandom > "$state/handle.key")
    sync "$state/handle.key"
  fi
  test -s "$state/handle.key"
  mkdir -p /etc/arcticwolf
  cat >/etc/arcticwolf/config.toml <<CONFIG
[server]
mount_port = 20048
nlm_port = 4045
state_dir = "/var/lib/arcticwolf"
handle_key_file = "/var/lib/arcticwolf/handle.key"
[locks]
notify_name = "$vip"
[[exports]]
name = "/data"
uid = 1
clients = ["192.168.241.0/29"]
read_only = false
squash = "root"
backend = "local"
path = "/srv/export"
handles = "kernel"
CONFIG
  k3s ctr run --detach --net-host --cap-add CAP_DAC_READ_SEARCH \
    --mount type=bind,src=/etc/arcticwolf,dst=/etc/arcticwolf,options=rbind:ro \
    --mount type=bind,src="$state",dst=/var/lib/arcticwolf,options=rbind:rw \
    --mount type=bind,src=/data,dst=/srv/export,options=rbind:rw "$image" e50 </dev/null
else
  # Transfer the NSM monitor records and state number. Delay sm-notify
  # until the successor actually listens for reclaims.
  systemctl stop rpc-statd
  if [[ $(hostname) == server-a ]]; then
    cp -a /var/lib/nfs "$state/nfs"
  fi
  mount --bind "$state/nfs" /var/lib/nfs
  rpc.statd --no-notify
  case $server in
    knfsd)
      echo '/data 192.168.241.0/29(rw,sync,fsid=1,no_subtree_check,root_squash)' > /etc/exports
      exportfs -ra
      rpc.mountd -N 4 -p 20048
      rpc.nfsd -N 4 -V 3 8
      ;;
    ganesha)
      cat >/etc/ganesha/ganesha.conf <<'CONFIG'
NFS_CORE_PARAM {
    Protocols = 3;
    Enable_NLM = true;
    NLM_Port = 4045;
    MNT_Port = 20048;
}
EXPORT {
    Export_Id = 1;
    Path = /data;
    Pseudo = /data;
    Protocols = 3;
    Transports = TCP;
    Access_Type = RW;
    Squash = root_squash;
    SecType = sys;
    CLIENT { Clients = 192.168.241.0/29; Access_Type = RW; }
    FSAL { Name = VFS; }
}
CONFIG
      mkdir -p /run/ganesha
      systemd-run --unit=e50-ganesha /usr/bin/ganesha.nfsd -F -L STDOUT
      ;;
    *) exit 2 ;;
  esac
fi
sync
for port in 111 2049 4045 20048; do
  timeout 35 bash -c 'until (echo >/dev/tcp/"$1"/"$2") 2>/dev/null; do sleep 0.2; done' _ "$vip" "$port"
done
if [[ $server != arcticwolf ]]; then
  rpcinfo -p
  if [[ $(hostname) == server-b ]]; then
    ls -l /var/lib/nfs/sm*
    sm-notify -f -v "$vip"
  fi
fi
