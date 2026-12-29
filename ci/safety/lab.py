"""E43 concurrent exports and lockd rotation. E44 live CSI recovery and handoff."""

from contextlib import ExitStack, nullcontext
import os
import select
import subprocess
import sys
import time

from fixture import Export, LAB, OTHER, require, rpc_port, run, wait
from agent import Agent
from controller_ha import ControllerLab
import exec_ready
import fenced
import faults
import managed
import ordinary
import partition
import provider
import reset_control
import stability
import takeover

sys.path.insert(0, "ci/granted")
sys.path.insert(0, "lab28/ci/failover")
from handoff import check_result, client, state
import transfer
from transfer import check_grace, identity
from clients import check_clients


def summary(message):
    print(message, flush=True)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as output:
        print("- " + message, file=output)


def handoffs(policy, exports, api, held=0):
    """Queue all requests before releasing any. Reverse order for POSIX locks."""
    time.sleep(max(0, max(e.warm for e in exports) - time.monotonic()))
    port = wait(rpc_port)
    bindings = [e.binding for e in exports]
    policy.expect(bindings, port)
    expected = [0] * len(exports)
    pending = {}
    with ExitStack() as stack:
        for i, export in enumerate(exports):
            require(export.snapshot() == (export.binding, export.node), "stale callback endpoint")
            k, addr = export.k, export.address
            before = state(k, held, 0, export.server)
            owner = stack.enter_context(client(k, "holder", api, addr, pod="peer"))
            owner.run("take")
            waiter = stack.enter_context(client(k, "waiter", api, addr, pod="holder"))
            waiter.run("busy")
            waiter.send("wait")
            state(k, held + 1, 1, export.server)
            pending[i] = owner, waiter, before
        policy.check(*expected)
        for i in sorted(pending, reverse=api == "fcntl"):
            for index, (_, other, _) in pending.items():
                require(not select.select([other.process.stdout], [], [], 0)[0], "early wakeup")
                e = exports[index]
                state(e.k, held + 1, 1, e.server)
            export = exports[i]
            owner, waiter, before = pending.pop(i)
            start = time.monotonic()
            owner.send("release")
            waiter.expect("wait", timeout=50)
            elapsed = time.monotonic() - start
            owner.expect("release")
            owner.run("busy")
            state(export.k, held + 1, 0, export.server)
            waiter.run("release")
            owner.run("take")
            owner.run("release")
            after = state(export.k, held, 0, export.server)
            delta = {key: value - before[key] for key, value in after.items()}
            print(export.ns, api, elapsed, delta)
            check_result(True, delta, elapsed)
            expected[i] = 1
            policy.check(*expected)
            require(export.snapshot() == (export.binding, export.node) and rpc_port() == port,
                    "endpoint changed during handoff")
            summary(f"{export.ns} on {export.node} {api} to {export.address} via lockd {port} "
                    f"acknowledged in {elapsed * 1000:.1f} ms")
    return port


def multiple(policy, primary):
    exports = [primary, Export(OTHER)]
    for export in exports:
        export.mount("holder")
        export.mount("peer")
    old = handoffs(policy, exports, "flock")
    for export in exports:
        run(*export.k, "delete", "pod/holder", "--timeout=90s", timeout=100)
    wait(lambda: rpc_port() is None)
    policy.expect([], old)
    new = 43081 if old != 43081 else 43082
    key = "fs.nfs.nlm_tcpport"
    previous = run("sysctl", "-n", key)
    try:
        run("sudo", "sysctl", "-w", f"{key}={new}")
        for export in exports:
            export.mount("holder")
        require(wait(rpc_port) == new, "kernel did not register the new TCP port")
        summary(f"Rotated the registered client lockd TCP port from {old} to {new}")
        handoffs(policy, exports, "fcntl")
        exports[1].delete()
        policy.expect([primary.binding], new)
        handoffs(policy, [primary], "flock")
    finally:
        run("sudo", "sysctl", "-w", f"{key}={previous}")


def recover(policy, export, scenario, control=None, tracked=()):
    k, address = export.k, export.address

    def holder(script):
        return run(*k, "exec", "holder", "--", "timeout", "120", "sh", "-ec", script, timeout=135)

    def probe(mode):
        print(run(*k, "exec", "peer", "--", "python3", "/test/locks.py", mode, "/data", address, timeout=150))

    export.mount("holder", recovery=True)
    export.mount("peer", recovery=True)
    holder("until test -f /tmp/held; do sleep 1; done")
    probe("busy")
    check_clients(run(*k, "logs", export.server, "-c", "arcticwolf"), "recorded,")
    handoffs(policy, [export], "flock", held=2)
    probe("busy")
    original = identity(export.uid)
    holder("touch /tmp/trace-heartbeats /tmp/checkpoint-0; until test -s /tmp/heartbeat-0.json; do sleep 1; done")
    monitor = managed.observe(transfer, export, control, tracked, probe) if tracked else nullcontext()
    if scenario == "restart":
        pod, = export.get("pods", "-l", f"storage.polr.io/export-uid={export.uid}")["items"]
        run(*k, "delete", "pod/" + pod["metadata"]["name"])
        run(*k, "rollout", "status", export.server, "--timeout=240s", timeout=250)
        export.ready()
        wait(lambda: check_grace(run(*k, "logs", export.server, "-c", "arcticwolf")))
        holder("touch /tmp/checkpoint-1; until test -s /tmp/heartbeat-1.json; do sleep 1; done")
        node = "server-a"
    elif scenario in reset_control.CASES:
        reset_control.exercise(transfer, export, control, original, scenario)
        return
    elif scenario == "ordinary":
        ordinary.exercise(transfer, export, control, original)
        return
    elif scenario in ("standard", "controller"):
        with monitor:
            summary(takeover.exercise(transfer, export, control, original, probe))
    elif scenario == "provider":
        provider.exercise(transfer, export, control, probe)
        return
    elif scenario in partition.SCENARIOS:
        summary(partition.exercise(transfer, export, control, scenario, probe))
        if scenario == "heal":
            exec_ready.after_heal(transfer, export)
        node = "server-a" if scenario == "heal" else "server-b"
    elif scenario in faults.SCENARIOS:
        times = faults.transfer(transfer, export, control, scenario)
        if times is None:
            require(scenario == "lost-ack", "unexpected blocked transfer")
            return
        summary(f"E46 recovered B's saved receipt, first verified I/O at {times['first verified I/O']:.1f} ms, "
                f"grace confirmed at {times['grace confirmed']:.1f} ms after power loss")
        node = "server-b"
    elif scenario in fenced.PORTS:
        times = fenced.transfer(transfer, export, control, scenario)
        summary(f"E45 {scenario} first verified I/O at {times['first verified I/O']:.1f} ms, "
                f"grace confirmed at {times['grace confirmed']:.1f} ms after power loss")
        node = "server-b"
    else:
        mode = "E40" if scenario == "planned" else "E41"
        with monitor:
            subprocess.run([sys.executable, "-u", "lab28/ci/failover/transfer.py", export.uid, mode],
                           check=True, env={**os.environ, "TUNDRA_RESET_STALE": str(scenario == "reset").lower()})
        node = "server-b"
    require(identity(export.uid) == original, "CSI clients, mounts or export identity changed")
    if scenario not in ("heal", "standard", "controller"):
        export.refresh(node)
    probe("busy")
    handoffs(policy, [export], "fcntl", held=2)
    probe("busy")
    holder("touch /tmp/release; until test -f /tmp/released; do sleep 1; done")
    probe("free")
    state(k, 0, 0, export.server)
    summary(f"{scenario} retained both original locks until release and verified a new callback")
    if export.driver and export.driver.fast:
        stability.record("cleanup", retained_until_release=True, callback_verified=True)


def main(scenario):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted", "disposable lab required")
    isolated = ("controller", "standard", "ordinary", "provider", "loss",
                *fenced.PORTS, *faults.SCENARIOS, *partition.SCENARIOS)
    require(scenario in ("multi", "planned", "restart", "reset", *isolated), "unknown scenario")
    tracked = managed.clients(transfer, os.environ.get("TUNDRA_TRACK_RECONNECTS", ""))
    require(not tracked or scenario in ("planned", "controller"), "invalid reconnect scenario")
    policy = Agent(scenario == "multi")
    driver = ControllerLab() if scenario == "controller" else None
    try:
        if tracked:
            managed.expect(tracked)
        primary = Export(LAB, driver=driver)
        if tracked:
            managed.expect(tracked, primary)
        if scenario == "multi":
            multiple(policy, primary)
        elif tracked or scenario in isolated:
            with fenced.isolated_export() as control:
                recover(policy, primary, scenario, control, tracked)
            if tracked:
                managed.expect(tracked, primary)
            if scenario in reset_control.CASES:
                mode = "no reset" if scenario == "loss" else "NFS-only reset"
                result = (f"{reset_control.CASES[scenario]} negative control ({mode}): lost exclusion. "
                          "Both clients notified, zero reclaims. Fresh peer acquired both locks before release. "
                          "Do not count as successful recovery.")
                print("::warning::" + result)
                summary(result)
                return  # Discard the hard mounts without releasing the original locks.
            if scenario == "ordinary":
                result = ("E49 negative control reproduced unsafe ordinary startup. A CSI write completed "
                          "before grace ended and a fresh peer acquired both locks before release.")
                print("::warning::" + result)
                summary(result)
                return  # Discard the lab without treating these mounts as recovered.
            if scenario == "provider":
                summary("E48 QEMU provider verified fencing, restart, read-only admission and return of A")
                return  # Primary mounts stay blocked until the disposable runner exits.
            if scenario == "lost-ack":
                # Hard-mounted clients remain blocked until runner disposal.
                # Do not try to release their locks or reattach either disk.
                summary("E46 no B receipt, both disks stayed detached, successor unscheduled, control passed")
                return
        else:
            recover(policy, primary, scenario)
        primary.delete()
        if tracked:
            managed.expect(tracked)
            nodes = ", ".join(client.node for client in tracked)
            summary(f"{nodes} verified discovery, reconnects to B, control socket isolation and both Service removals")
        policy.expect([], None)
    finally:
        if driver:
            driver.stop()
        policy.disable()
    subprocess.run([sys.executable, "ci/failover/disks.py", "detach", primary.node], check=True)


if __name__ == "__main__":
    stability.record("preflight")
    main(sys.argv[1])
    stability.record("complete")
