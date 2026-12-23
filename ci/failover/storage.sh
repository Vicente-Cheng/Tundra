#!/usr/bin/env bash
# Prove both claims can move before starting an exporter or mounting NFS.
set -euo pipefail
[[ ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
k() { kubectl -n tundra-lab "$@"; }
disks() { python3 ci/failover/disks.py "$@"; }
kubectl create namespace tundra-lab
disks init
disks attach server-a
for disk in data state; do
  k create -f - <<YAML
apiVersion: v1
kind: PersistentVolume
metadata:
  name: lab-$disk
spec:
  capacity: {storage: 64Mi}
  accessModes: [ReadWriteOnce]
  storageClassName: ""
  persistentVolumeReclaimPolicy: Retain
  claimRef: {namespace: tundra-lab, name: $disk}
  local: {path: /mnt/tundra-$disk/volume}
  nodeAffinity:
    required:
      nodeSelectorTerms:
        - matchExpressions:
            - {key: test.tundra.io/disks, operator: In, values: [active]}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $disk
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ""
  volumeName: lab-$disk
  resources:
    requests:
      storage: 64Mi
YAML
done
k wait --for=jsonpath='{.status.phase}'=Bound pvc/data pvc/state --timeout=60s
identity() {
  k get pvc/data pvc/state -o json | jq -er '
    [.items[] | [.metadata.name,.metadata.uid,.spec.volumeName,.status.phase]] | sort | @json'
}
original=$(identity)
echo "Bound claims $original"

probe() {
  local node=$1 mode=$2
  k create -f - <<'YAML'
apiVersion: v1
kind: Pod
metadata:
  name: probe
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: probe
      image: busybox:1.37.0@sha256:adfef5f4800c15bc6e1abf1ea2c6545cf9b4584b28d35014f5b9cd9569b17cdb
      command: [sleep, "300"]
      volumeMounts:
        - {name: data, mountPath: /data}
        - {name: state, mountPath: /state}
  volumes:
    - {name: data, persistentVolumeClaim: {claimName: data}}
    - {name: state, persistentVolumeClaim: {claimName: state}}
YAML
  k wait --for=condition=Ready pod/probe --timeout=150s
  [[ $(k get pod probe -o jsonpath='{.spec.nodeName}') == "$node" ]]
  [[ $(identity) == "$original" ]]
  k exec probe -- sh -ec '
    for disk in data state; do
      marker="/$disk/marker"
      if [ "$1" = seed ]; then
        echo "$disk-$2" > "$marker"
      else
        test "$(cat "$marker")" = "$disk-$2"
        if [ "$1" = finish ]; then rm "$marker"; fi
      fi
    done
    chmod 0777 /data
    sync
  ' _ "$mode" "$nonce"
  echo "Verified $mode on $node with the original data and state PVCs"
  k delete pod probe --timeout=90s
}
nonce=$(cat /proc/sys/kernel/random/uuid)
probe server-a seed
disks detach server-a
disks attach server-b
probe server-b verify
disks detach server-b
disks attach server-a
probe server-a finish
echo "Verified exclusive disk transfer A -> B -> A"
