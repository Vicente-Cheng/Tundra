#!/usr/bin/env bash
# Run inside a disposable worker over SSH.
set -euo pipefail
action=$1
shift
for disk in data state; do
  dev="/dev/disk/by-id/virtio-tundra-$disk"
  path="/mnt/tundra-$disk"
  uuid=$1
  shift
  if [[ $action == attach ]]; then
    timeout 30 bash -c 'until test -b "$1"; do sleep 0.2; done' _ "$dev"
    [[ $(blkid -s UUID -o value "$dev") == "$uuid" ]]
    mkdir -p "$path"
    mount -t ext4 "$dev" "$path"
    mkdir -p "$path/volume"
  else
    [[ $(findmnt -nr -M "$path" -o UUID) == "$uuid" ]]
    umount "$path"
    if findmnt -rn -S "UUID=$uuid"; then
      echo "Disk still mounted" >&2
      exit 1
    fi
  fi
  echo "$HOSTNAME $action $disk $uuid"
done
