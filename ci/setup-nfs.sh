#!/usr/bin/env bash
# Prepare an NFS client and a loopback volume on a disposable Linux VM.
set -euo pipefail
sudo apt-get update -qq
sudo apt-get install -y nfs-common
sudo modprobe nfs
# Give the local-path provisioner a filesystem that supports kernel file handles.
volume=$(mktemp)
truncate -s 1G "$volume"
mkfs.ext4 -q "$volume"
sudo mkdir -p "$1"
sudo mount -o loop "$volume" "$1"
