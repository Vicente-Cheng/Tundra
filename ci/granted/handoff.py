"""E42. Distinguish an acknowledged NLM callback from a kernel poll."""

import json
import os
import select
import subprocess
import sys
import time
from contextlib import contextmanager


def check_result(enabled, delta, elapsed):
    expected = {"offers": int(enabled), "granted": int(enabled)}
    for name in ("offers", "granted", "denied", "not_reached", "no_reply", "not_sent",
                 "not_told", "grace_period", "other_status", "rejected", "taken_before_told"):
        if delta[name] != expected.get(name, 0):
            raise RuntimeError(f"unexpected nlm_grants.{name} delta: {delta[name]}")
    if enabled and elapsed > 5:
        raise RuntimeError("callback exceeded the 5 s lab target")


class Client:
    def __init__(self, process):
        self.process = process

    def send(self, command):
        self.process.stdin.write(command + "\n")
        self.process.stdin.flush()

    def expect(self, command, timeout=15):
        stream = self.process.stdout
        if not select.select([stream], [], [], timeout)[0]:
            raise TimeoutError(f"no response to {command}")
        response = stream.readline().strip()
        if response != command:
            raise RuntimeError(f"expected {command}, got {response!r}")

    def run(self, command):
        self.send(command)
        self.expect(command)


@contextmanager
def client(k, role, api, address, pod=None):
    with subprocess.Popen([*k, "exec", "-i", pod or role, "--", "python3", "-u",
                           "/test/client.py", role, api, address],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as proc:
        try:
            stream = Client(proc)
            stream.expect("ready")
            yield stream
            proc.stdin.close()
            if proc.wait(timeout=10):
                raise RuntimeError(f"{role} exec failed")
        finally:
            if proc.poll() is None:
                proc.kill()


def metrics(k, exporter="deploy/nlm"):
    raw = subprocess.check_output([*k, "exec", exporter, "--", "./target/release/arcticwolfctl",
                                   "--socket", "/tmp/admin.sock", "--json", "metrics"], timeout=12)
    return json.loads(raw)


def state(k, held, waiting, exporter="deploy/nlm"):
    deadline = time.monotonic() + 10
    while True:
        values = metrics(k, exporter)
        locks = values["nlm_locks"]
        if (locks["held"], locks["waiters"]) == (held, waiting):
            print("NLM locks", locks)
            return values["nlm_grants"]
        if time.monotonic() >= deadline:
            raise RuntimeError(f"expected held={held}, waiters={waiting}, got {locks}")
        time.sleep(0.2)


def handoff(k, api, address):
    before = state(k, 0, 0)
    with client(k, "holder", api, address) as holder:
        holder.run("take")
        with client(k, "waiter", api, address) as waiter:
            waiter.run("busy")
            waiter.send("wait")
            state(k, 1, 1)
            if select.select([waiter.process.stdout], [], [], 0)[0]:
                raise RuntimeError("waiter returned before release")
            # Both observations use the runner clock. Include exec stream latency.
            start = time.monotonic()
            holder.send("release")
            waiter.expect("wait", timeout=50)
            elapsed = time.monotonic() - start
            holder.expect("release")
            holder.run("busy")
            state(k, 1, 0)
            waiter.run("release")
            holder.run("take")
            holder.run("release")
    after = state(k, 0, 0)
    return elapsed, {key: value - before[key] for key, value in after.items()}


if __name__ == "__main__":
    namespace, case, api, address = sys.argv[1:]
    k = ["kubectl", "-n", namespace]
    try:
        elapsed, delta = handoff(k, api, address)
    finally:
        print("Final NLM grants", metrics(k)["nlm_grants"])
    report = f"{case} {api} via {address}: {elapsed:.3f} s, nlm_grants delta {json.dumps(delta)}"
    print(report)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as output:
        print(f"- {report}", file=output)
    check_result(case != "E42-C", delta, elapsed)
