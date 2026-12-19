#!/usr/bin/env bash
# Start NSM on each CSI client node in the disposable cluster.
set -euo pipefail
case "${1:?Expected kind or k3s}" in
  kind)
    # Each worker needs its own status monitor in the same network
    # namespace as the hostNetwork CSI plugin.
    for worker in tundra-worker tundra-worker2; do
      docker exec "$worker" sh -ec '
        apt-get -o Acquire::Retries=3 update -qq
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nfs-common
        systemctl start rpcbind rpc-statd
        rpcinfo -t 127.0.0.1 100024 1
      '
    done
    ;;
  k3s)
    sudo systemctl start rpcbind rpc-statd
    rpcinfo -t 127.0.0.1 100024 1
    ;;
  *) exit 2 ;;
esac
