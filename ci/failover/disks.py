"""Move two ext4 disks between disposable QEMU workers with no shared writer."""

import argparse
import json
import os
from pathlib import Path
import socket
import subprocess

NODES = {"server-a": "192.168.241.2", "server-b": "192.168.241.3"}
DISKS = ("data", "state")
LABEL = "test.tundra.io/disks"


def command(stream, name, **args):
    stream.write(json.dumps({"execute": name, "arguments": args}).encode() + b"\n")
    stream.flush()
    # DEVICE_DELETED can arrive before the acknowledgement of device_del.
    acknowledged = False
    deleted = name != "device_del"
    while not (acknowledged and deleted):
        message = json.loads(stream.readline())
        if "error" in message:
            raise RuntimeError(f"{name}: {message['error']}")
        if "return" in message:
            acknowledged = True
        if message.get("event") == "DEVICE_DELETED" and message["data"].get("device") == args.get("id"):
            deleted = True


def hotplug(work, node, attach):
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(30)
        sock.connect(str(work / node / "qmp"))
        with sock.makefile("rwb") as stream:
            if "QMP" not in json.loads(stream.readline()):
                raise RuntimeError("missing QMP greeting")
            command(stream, "qmp_capabilities")
            for disk in DISKS:
                if attach:
                    command(stream, "blockdev-add", driver="raw", **{"node-name": disk},
                            file={"driver": "file", "filename": str(work / disk), "locking": "on"})
                    command(stream, "device_add", driver="virtio-blk-pci", drive=disk,
                            id="dev-" + disk, serial="tundra-" + disk)
                else:
                    command(stream, "device_del", id="dev-" + disk)
                    command(stream, "blockdev-del", **{"node-name": disk})


def check_writer(work, attached):
    # Request a write-capable open without issuing any writes.
    for disk in DISKS:
        probe = subprocess.run(["qemu-io", "-f", "raw", "-c", "info", str(work / disk)],
                               capture_output=True, text=True, env={**os.environ, "LC_ALL": "C"})
        if attached:
            if probe.returncode == 0 or 'Failed to get "write" lock' not in probe.stderr:
                raise RuntimeError(f"{disk}: expected a writer lock, got {probe.stderr!r}")
        else:
            probe.check_returncode()


def mount(work, node, action):
    ids = [(work / f"{disk}.uuid").read_text().strip() for disk in DISKS]
    subprocess.run(["ssh", "-i", str(work / "id"), "-o", "BatchMode=yes",
                    "-o", "StrictHostKeyChecking=yes", "-o", f"UserKnownHostsFile={work}/known_hosts",
                    "ubuntu@" + NODES[node], "sudo", "bash", "-se", "--", action, *ids],
                   input=Path(__file__).with_name("mount.sh").read_text(), text=True,
                   check=True, timeout=100)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["init", "attach", "detach"])
    parser.add_argument("node", nargs="?", choices=NODES)
    args = parser.parse_args()
    if os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted":
        parser.error("requires a disposable hosted runner")
    work = Path(os.environ["TUNDRA_LAB"])
    if args.action == "init":
        for disk in DISKS:
            with (work / disk).open("xb") as image:
                image.truncate(128 * 1024 * 1024)
            subprocess.run(["mkfs.ext4", "-q", "-F", str(work / disk)], check=True)
            uuid = subprocess.check_output(["blkid", "-p", "-s", "UUID", "-o", "value", str(work / disk)])
            (work / f"{disk}.uuid").write_bytes(uuid)
        return
    if not args.node:
        parser.error("specify a worker")
    node = args.node
    owners = subprocess.check_output(["kubectl", "get", "nodes", "-l", LABEL, "-o", "name"], text=True).split()
    if args.action == "attach":
        if owners:
            parser.error(f"disks already assigned to {owners}")
        check_writer(work, False)
        hotplug(work, node, True)
        check_writer(work, True)
        mount(work, node, "attach")
        subprocess.run(["kubectl", "label", "node", node, LABEL + "=active"], check=True)
    else:
        if owners != ["node/" + node]:
            parser.error(f"unexpected disk owners {owners}")
        subprocess.run(["kubectl", "label", "node", node, LABEL + "-"], check=True)
        mount(work, node, "detach")
        hotplug(work, node, False)
        check_writer(work, False)


if __name__ == "__main__":
    main()
