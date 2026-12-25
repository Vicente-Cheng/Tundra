"""E47. Reboot only the fenced lab guest, with its original root and no export disks."""

import json
import os
from pathlib import Path
import socket
import subprocess

from fixture import require, run, wait

SOURCE = "server-a"
TARGET = "server-b"


def check_owner(work, owner):
    """Prove which QEMU process has each image open, in addition to lock checks."""
    from disks import DISKS, check_writer
    from power_loss import verify_guest

    check_writer(work, True)
    guest = work / owner
    pid = int((guest / "pid").read_text())
    proc = Path("/proc") / str(pid)
    verify_guest(proc, guest)
    files = {fd.resolve() for fd in (proc / "fd").iterdir()}
    for disk in DISKS:
        require(work / disk in files, f"{owner} does not have {disk} open")
    print(f"E47 {owner} QEMU owns both locked images", flush=True)


def deny_disks(command, stream, work):
    """A stays paused unless both writable attachments fail on writer locks."""
    for disk in ("data", "state"):
        opened = False
        try:
            command(stream, "blockdev-add", driver="raw", **{"node-name": disk},
                    file={"driver": "file", "filename": str(work / disk), "locking": "on"})
            opened = True
            command(stream, "device_add", driver="virtio-blk-pci", drive=disk,
                    id="dev-" + disk, serial="tundra-" + disk)
        except RuntimeError as err:
            if 'Failed to get "write" lock' not in str(err):
                raise
            print(f"E47 returning A denied {disk}: {err}", flush=True)
            if opened:
                command(stream, "blockdev-del", **{"node-name": disk})
        else:
            raise RuntimeError(f"returning A unexpectedly acquired {disk}")


def reboot(work):
    from disks import command

    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted", "disposable runner required")
    check_owner(work, TARGET)
    guest = work / SOURCE
    # Match the pinned setup's machine, network and cloud-init identity.
    # Use fresh monitor and PID paths after the unclean exit.
    accel = ["-accel", "kvm", "-cpu", "host"] if Path("/dev/kvm").exists() else [
        "-accel", "tcg,thread=multi", "-cpu", "max"]
    monitor = guest / "return.qmp"
    subprocess.run([
        "qemu-system-x86_64", *accel, "-machine", "pc", "-smp", "2", "-m", "3072", "-S",
        "-daemonize", "-display", "none", "-qmp", f"unix:{monitor},server=on,wait=off",
        "-pidfile", str(guest / "return.pid"), "-serial", f"file:{guest}/return.console",
        "-drive", f"file={guest}/root.img,format=qcow2,if=virtio",
        "-drive", f"file={guest}/seed.img,format=raw,if=virtio",
        "-netdev", "user,id=out", "-device", "virtio-net-pci,netdev=out,mac=52:54:00:ab:02:01",
        "-netdev", "tap,id=cluster,ifname=tundra2,script=no,downscript=no",
        "-device", "virtio-net-pci,netdev=cluster,mac=52:54:00:ab:02:02",
    ], check=True, timeout=60)
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(30)
        sock.connect(str(monitor))
        with sock.makefile("rwb") as stream:
            require("QMP" in json.loads(stream.readline()), "missing QMP greeting")
            command(stream, "qmp_capabilities")
            deny_disks(command, stream, work)
            check_owner(work, TARGET)
            command(stream, "cont")


def ssh(work):
    return ["ssh", "-i", str(work / "id"), "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
            "-o", "StrictHostKeyChecking=yes", "-o", f"UserKnownHostsFile={work}/known_hosts",
            "ubuntu@192.168.241.2"]


def rejoin(work):
    # The guest's k3s unit and token were transient. Keep the original node
    # password, host keys and root filesystem. Never print the cluster token.
    host = ssh(work)
    wait(lambda: subprocess.run([*host, "true"], timeout=15, capture_output=True).returncode == 0, timeout=240)
    run(*host, "cloud-init status --wait", timeout=120)
    boot = run(*host, "cat /proc/sys/kernel/random/boot_id")
    with subprocess.Popen(["sudo", "cat", "/var/lib/rancher/k3s/server/agent-token"],
                          stdout=subprocess.PIPE) as token:
        subprocess.run([*host, "sudo install -m 600 /dev/stdin /run/k3s-token"],
                       stdin=token.stdout, check=True, timeout=30)
        require(token.wait(timeout=10) == 0, "missing lab join token")
    run(*host, "sudo systemd-run --unit=k3s-agent --property=Delegate=yes /usr/local/bin/k3s agent "
        "--server https://192.168.241.1:6443 --token-file /run/k3s-token "
        "--node-ip 192.168.241.2 --flannel-iface private0 --node-name server-a")
    return boot


def returned(node, uid, before, boot):
    require(node["metadata"]["uid"] == uid, "source Node was replaced")
    require(boot and boot != before, "source did not reboot")
    require("test.tundra.io/disks" not in node["metadata"]["labels"], "disk label returned on A")
    return node["status"]["nodeInfo"]["bootID"] == boot and any(
        c["type"] == "Ready" and c["status"] == "True" for c in node["status"]["conditions"])


def check_guest(work):
    # Reject even an exporter outside the current Kubernetes Pod inventory.
    host = ssh(work)
    run(*host, "set -eu; for disk in data state; do "
        "test ! -e /dev/disk/by-id/virtio-tundra-$disk; "
        "if mountpoint -q /mnt/tundra-$disk; then exit 1; fi; done")
    containers = json.loads(run(*host, "sudo k3s crictl ps -o json"))["containers"]
    require(not any(c["metadata"]["name"] == "arcticwolf" for c in containers),
            "an exporter is running on returning A")
    check_owner(work, TARGET)
