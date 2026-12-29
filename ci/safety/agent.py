"""Observe the release's real callback rules without writing any nftables state."""

import hashlib
import os
import re
import subprocess

from fixture import LAB, OTHER, require, run, wait
from policy import CLIENT, verify

ID = hashlib.sha256(b"tundra-system/tundra").hexdigest()[:12]
TABLE = "tundra_cb_" + ID


def rollout(enabled, multi=False):
    options = ["--set", "conntrack.callbackSNAT.enabled=" + str(enabled).lower()]
    if enabled and os.environ.get("SCENARIO") == "controller":
        # The locally built manager image is imported only on the runner.
        run("kubectl", "-n", "tundra-system", "patch", "deployment/tundra", "--type=merge",
            "-p", '{"spec":{"template":{"spec":{"nodeSelector":{"tundra-client":"true"}}}}}')
        options += ["--set", "controller.standardHA=true"]
    if enabled:
        namespaces = [LAB, OTHER] if multi else [LAB]
        options += ["--set-string", "conntrack.callbackSNAT.ingressInterface=tundrabr0",
                    "--set", "conntrack.callbackSNAT.namespaces={" + ",".join(namespaces) + "}"]
    run("helm", "upgrade", "tundra", "charts/tundra", "-n", "tundra-system", "--reuse-values",
        "--wait", "--timeout", "3m", *options, timeout=200)
    run("kubectl", "-n", "tundra-system", "rollout", "status", "ds/tundra-conntrack",
        "--timeout=90s", timeout=100)


def counters(table, bindings, port):
    sources = set(re.findall(r"([0-9.]+) expires ", table))
    if sources != {binding.pod for binding in bindings}:
        return None
    rules = [line for line in table.splitlines() if "counter packets" in line]
    if len(rules) != 2 * len(bindings):
        return None
    result = {}
    for i, binding in enumerate(bindings):
        match = f'iifname "tundrabr0" ip daddr {CLIENT} tcp dport {port} '
        for key, source, dest in (
            ("translated", f"ip saddr @sources ip saddr {binding.pod} ", f"snat to {binding.service}"),
            ("delivered", f"ct original ip saddr {binding.pod} ip saddr {binding.service} ", ""),
        ):
            found = [line for line in rules if match + source in line and line.endswith(dest)]
            if len(found) != 1:
                return None
            result[key + str(i)] = int(re.search(r"counter packets (\d+)", found[0])[1])
    return result


class Agent:
    def __init__(self, multi):
        require(TABLE not in run("sudo", "nft", "list", "tables"), "callbacks enabled by default")
        if multi:
            run("kubectl", "create", "namespace", OTHER)
        rollout(True, multi)
        wait(lambda: TABLE in run("sudo", "nft", "list", "tables"))

    @staticmethod
    def table():
        return run("sudo", "nft", "-n", "list", "table", "ip", TABLE)

    def expect(self, bindings, port):
        wait(lambda: counters(self.table(), bindings, port) is not None, timeout=30)
        self.bindings, self.port = bindings, port
        table = self.table()
        self.before = counters(table, bindings, port)
        require(self.before is not None, "unstable agent snapshot")
        print("Observed callback snapshot", port, bindings, table, flush=True)

    def check(self, *expected):
        counts = counters(self.table(), self.bindings, self.port)
        require(counts is not None, "agent snapshot changed during handoff")
        delta = {key: count - self.before[key] for key, count in counts.items()}
        print("Agent counter deltas", delta, flush=True)
        verify(delta, expected)

    def disable(self):
        # Capture evidence before Helm replaces the agent, including failed recoveries.
        subprocess.run(["kubectl", "-n", "tundra-system", "logs", "ds/tundra-conntrack", "--tail=60"])
        subprocess.run(["sudo", "nft", "-n", "list", "table", "ip", TABLE])
        rollout(False)
        tables = run("sudo", "nft", "list", "tables")
        require(TABLE not in tables and "tundra_auto_" + ID in tables, "incorrect agent cleanup")
        print("Verified callback removal with reconnect timeouts still enabled")
