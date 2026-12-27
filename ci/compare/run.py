"""E50. Compare normal and withheld NLM recovery on four disposable kernels."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import uuid

import yaml

import wire
from wire import HOLDER, PEER, VIP, require

sys.path.insert(0, "lab28/ci/failover")
from power_loss import cut_power

LAB = Path(os.environ["TUNDRA_LAB"])
NS = "tundra-nlm"
SERVER = os.environ["SERVER"]
DELAYED = os.environ["MODE"] == "delayed"


def run(*args, data=None, timeout=90):
    return subprocess.check_output(args, text=True, input=data, timeout=timeout).strip()


def k(*args, **kwargs):
    return run("kubectl", "-n", NS, *args, **kwargs)


def ssh(index):
    return ["ssh", "-i", str(LAB / "id"), "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
            "-o", f"UserKnownHostsFile={LAB}/known_hosts", f"ubuntu@192.168.241.{index}"]


def server(index, phase):
    image = os.environ["TUNDRA_EXPORTER_IMAGE"]
    host = run("hostname")
    require(re.fullmatch(r"ghcr.io/polrstorage/arcticwolf@sha256:[0-9a-f]{64}", image)
            and re.fullmatch(r"[A-Za-z0-9.-]+", host), "invalid server parameters")
    script = Path("ci/compare/server.sh").read_text()
    subprocess.run([*ssh(index), "sudo", "bash", "-se", "--", phase, SERVER, image, host],
                   input=script, text=True, check=True, timeout=480)


def mount_clients():
    k("create", "namespace", NS)
    for obj in yaml.safe_load_all(Path("ci/nlm/export.yaml").read_text().replace(
            "CLUSTER_IP", VIP).replace("VOLUME_ID", "e50")):
        if obj["kind"] in ("PersistentVolume", "PersistentVolumeClaim"):
            k("create", "-f", "-", data=json.dumps(obj))
    k("create", "configmap", "client", "--from-file=ci/nlm/locks.py", "--from-file=ci/recovery/io_probe.py")
    for role, node in (("holder", "client-c"), ("peer", "client-d")):
        manifest = Path("ci/nlm/client.yaml").read_text().replace("CLIENT_NAME", role).replace(
            "WORKER_NAME", node).replace("CLUSTER_IP", VIP)
        k("create", "-f", "-", data=manifest)
    k("wait", "--for=condition=Ready", "pod/peer", "pod/holder", "--timeout=180s", timeout=190)
    holder("until test -e /tmp/held; do sleep 1; done")
    probe("busy")
    holder("touch /tmp/trace-heartbeats /tmp/checkpoint-0; until test -e /tmp/heartbeat-0.json; do sleep 1; done")


def holder(command):
    return k("exec", "holder", "--", "timeout", "210", "sh", "-ec", command, timeout=220)


def probe(mode):
    print(k("exec", "peer", "--", "python3", "/test/locks.py", mode, "/data", VIP, timeout=180))


def identity():
    result = []
    for role in ("holder", "peer"):
        pod = json.loads(k("get", "pod/" + role, "-o", "json"))
        container, = pod["status"]["containerStatuses"]
        require(container["ready"] and not container["restartCount"], "client restarted")
        mount, = [line for line in k("exec", role, "--", "cat", "/proc/self/mountinfo").splitlines()
                  if line.split()[4] == "/data"]
        result.append((pod["metadata"]["uid"], container["containerID"], mount))
    return result


def transports(action, plans=None):
    # The direct VIP has no DNAT. Pin each original tuple and kernel cookie.
    helpers = Path("ci/safety/transport.py").read_text()
    script = ("import types; transport = types.ModuleType('transport'); exec(" + repr(helpers)
              + ", transport.__dict__)\n" + Path("ci/compare/reset.py").read_text())
    results = {}
    for ip, prefix in ((HOLDER, []), (PEER, ssh(5))):
        plan = plans[ip] if plans else None
        results[ip] = json.loads(run(*prefix, "sudo", "python3", "-", json.dumps(plan).encode().hex(),
                                     ip, data=script))
        print(f"E50 {ip} {action} NFS and NLM sockets")
    return results


@contextmanager
def delay():
    if not DELAYED:
        yield
        return
    run("sudo", "nft", "-f", "-", data=f"""create table ip tundra_e50
add chain ip tundra_e50 holder {{ type filter hook output priority -150; policy accept; }}
add rule ip tundra_e50 holder ip saddr {HOLDER} ip daddr {VIP} tcp dport 4045 counter drop
""")
    try:
        yield
        rules = json.loads(run("sudo", "nft", "-j", "list", "table", "ip", "tundra_e50"))["nftables"]
        count, = [o["counter"]["packets"] for r in rules if "rule" in r
                  for o in r["rule"]["expr"] if "counter" in o]
        require(count > 0, "missing NLM traffic on holder")
        print(f"E50 blocked {count} holder packets to TCP 4045")
    finally:
        run("sudo", "nft", "delete", "table", "ip", "tundra_e50")


def verify_write():
    marker = str(uuid.uuid4())
    k("exec", "peer", "--", "python3", "-c",
      "import os,sys; v=sys.argv[1]; f=open('/data/marker','r+'); f.write(v); f.flush(); os.fsync(f.fileno())", marker)
    require(run(*ssh(3), "sudo", "cat", "/data/marker") == marker, "backing write missing")
    print("E50 peer fsynced a new marker on the original CSI mount, verified on B")


def still_open():
    paths = holder('test ! -e /tmp/release && test ! -e /tmp/released || exit 1; '
                   'for fd in /proc/1/fd/*; do readlink "$fd"; done')
    require({"/data/flock", "/data/fcntl"} <= set(paths.splitlines()), "holder closed a file")


def first_io(start, attached):
    raw = holder("touch /tmp/checkpoint-1; until test -s /tmp/heartbeat-1.json; do sleep 1; done; "
                 "cat /tmp/heartbeat-1.json")
    report = json.loads(raw)
    stamps = report["verified_ns"]
    require(len(stamps) == report["samples"] + 1 and stamps[0] < start
            and all(a < b for a, b in zip(stamps, stamps[1:])), "invalid holder timeline")
    first = next(stamp for stamp in stamps if stamp >= start)
    require(first >= attached, "verified I/O before attachment")
    return (first - start) / 1e9


def main():
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and LAB.is_absolute()
            and SERVER in ("knfsd", "ganesha", "arcticwolf") and os.environ["MODE"] in ("normal", "delayed"),
            "disposable E50 lab required")
    with ThreadPoolExecutor(2) as pool:
        list(pool.map(lambda i: server(i, "prepare"), [2, 3]))
    for action in (["init"], ["attach", "server-a"]):
        subprocess.run(["python3", "ci/failover/disks.py", *action], check=True)
    server(2, "start")
    mount_clients()
    original = identity()
    plans = transports("pinned")
    start, exited, detached = cut_power()
    print("E50 power cut, pidfd exit and both disks released", start, exited, detached)
    k("label", "node", "server-a", "test.tundra.io/disks-")
    require(transports("rechecked") == plans, "changed sockets before reset")
    transports("reset", plans)
    path = LAB / "nlm.pcap"
    with delay(), wire.capture(path):
        attached = time.monotonic_ns()
        subprocess.run(["python3", "ci/failover/disks.py", "attach", "server-b"], check=True)
        server(3, "start")
        verify_write()
        still_open()
        if DELAYED:
            # The peer retries the two real locks through grace. Do not
            # describe this as a normal acquisition after release.
            script = Path("lab28/ci/failover/fresh_peer.py").read_text()
            result = run(*ssh(5), "sudo", "python3", "-u", "-", VIP, VIP, data=script, timeout=180)
            print(result)
            require(result.splitlines() == [f"Fresh peer ACQUIRED {name} before holder release"
                                            for name in ("flock", "fcntl")], "unexpected conflict result")
        else:
            probe("busy")
        peer_time = (time.monotonic_ns() - start) / 1e9
        still_open()
        require(identity() == original, "client or mount changed")
        io_time = first_io(start, attached)
        if not DELAYED:
            holder("touch /tmp/release; until test -e /tmp/released; do sleep 1; done")
            probe("free")
    rows = wire.read(path)
    count = wire.verify(rows, DELAYED)
    result = (f"E50 {SERVER} / {os.environ['MODE']}: {count}/2 reclaims granted, "
              f"first verified holder I/O {io_time:.2f} s, both peer results {peer_time:.2f} s after cut")
    if DELAYED:
        result += ". Negative control reproduced loss of exclusion."
        print("::warning::" + result)
    print(result)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print(result, file=summary)


if __name__ == "__main__":
    main()
