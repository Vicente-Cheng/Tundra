#!/usr/bin/env python3
"""Print a static NFS CSI PV and a pre-bound PVC for one ready Tundra export."""
import argparse
import json
import subprocess
import sys

import yaml


def render(export, source, claim):
    meta = export["metadata"]
    status = export.get("status", {})
    endpoint = status.get("endpoint")
    ready = any(c["type"] == "Ready" and c["status"] == "True"
                for c in status.get("conditions", []))
    if (meta.get("deletionTimestamp") or not ready or not endpoint
            or status.get("observedGeneration") != meta["generation"]):
        sys.exit("Wait for the current NFSExport generation to become Ready")
    if (source["metadata"].get("deletionTimestamp")
            or status.get("sourcePVCUID") != source["metadata"]["uid"]
            or source.get("status", {}).get("phase") != "Bound"):
        sys.exit("The original source PVC must still be bound")
    if claim == source["metadata"]["name"]:
        sys.exit("Choose a new consumer PVC name")

    name = "tundra-" + meta["uid"]
    namespace = meta["namespace"]
    capacity = source["status"]["capacity"]["storage"]
    read_only = export["spec"].get("readOnly", True)
    mode = "ReadOnlyMany" if read_only else "ReadWriteMany"
    pv = {
        "apiVersion": "v1", "kind": "PersistentVolume",
        "metadata": {"name": name},
        "spec": {
            "capacity": {"storage": capacity},
            "accessModes": [mode],
            "storageClassName": "",
            "persistentVolumeReclaimPolicy": "Retain",
            "claimRef": {"namespace": namespace, "name": claim},
            "mountOptions": endpoint["mountOptions"],
            "csi": {
                "driver": "nfs.csi.k8s.io",
                "volumeHandle": name,
                "readOnly": read_only,
                "volumeAttributes": {
                    "server": endpoint["server"],
                    "share": endpoint["share"],
                    "mountPermissions": "0",
                },
            },
        },
    }
    pvc = {
        "apiVersion": "v1", "kind": "PersistentVolumeClaim",
        "metadata": {"name": claim, "namespace": namespace},
        "spec": {
            "volumeName": name,
            "storageClassName": "",
            "accessModes": [mode],
            "resources": {"requests": {"storage": capacity}},
        },
    }
    return pv, pvc


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("namespace")
    parser.add_argument("export")
    parser.add_argument("claim", help="new consumer PVC name")
    args = parser.parse_args()
    get = ["kubectl", "-n", args.namespace, "get", "-o", "json"]
    export = json.loads(subprocess.check_output([*get, "nfsexport/" + args.export]))
    source = export["spec"]["source"]["persistentVolumeClaim"]["claimName"]
    pvc = json.loads(subprocess.check_output([*get, "pvc/" + source]))
    if subprocess.check_output([*get, "pvc/" + args.claim, "--ignore-not-found"]).strip():
        sys.exit("The consumer PVC already exists")
    yaml.safe_dump_all(render(export, pvc, args.claim), sys.stdout, sort_keys=False)


if __name__ == "__main__":
    main()
