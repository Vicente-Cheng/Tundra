"""E61. Scope the existing SYN_SENT policy to the second export on client C."""

from contextlib import contextmanager
from ipaddress import IPv4Address, IPv4Network
import math
import os
from pathlib import Path
import re
import subprocess

CASES = ("multi", "multi-scoped")
DEFAULT = Path("/proc/sys/net/netfilter/nf_conntrack_tcp_timeout_syn_sent")


def check_addresses(target, control):
    if target == control or not all(IPv4Address(ip) in IPv4Network("10.43.0.0/16") for ip in (target, control)):
        raise ValueError("expected distinct lab ClusterIPs")


def policy(action, service):
    return subprocess.check_output(
        ["sudo", "-n", "python3", "-B", "examples/conntrack/nfs_timeout.py", action, service],
        text=True, timeout=15).strip()


def counter(service):
    table = policy("show", service)
    if table == "No policy installed":
        return None
    count, = re.findall(r"counter packets (\d+)", table)
    return int(count)


def snapshot(target, control):
    return dict(default=int(DEFAULT.read_text()), target=counter(target), control=counter(control))


@contextmanager
def compare(case, target, control, trace):
    if os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted" or case not in CASES:
        raise RuntimeError("requires the disposable multi-Service lab")
    check_addresses(target, control)
    evidence = trace["policy"] = dict(target=target, control=control, initial=snapshot(target, control))
    if evidence["initial"] != dict(default=120, target=None, control=None):
        raise RuntimeError("unexpected pre-existing policy or default")
    scoped = case == "multi-scoped"
    if scoped:
        policy("install", target)
    try:
        evidence["before"] = snapshot(target, control)
        yield
        evidence["after"] = snapshot(target, control)
    finally:
        if scoped:
            policy("remove", target)
        evidence["final"] = snapshot(target, control)
        if evidence["final"] != evidence["initial"]:
            raise RuntimeError("failed to restore the lab policy")


def verify(case, trace):
    evidence = trace["policy"]
    target, control = evidence["target"], evidence["control"]
    check_addresses(target, control)
    if trace["service"] != target or trace["syn_sent_s"] != 120:
        raise ValueError("wrong target or global timeout")
    pending = trace["pending_s"]
    if not isinstance(pending, dict) or any(type(s) is not int or not 0 <= s <= 120 for s in pending.values()):
        raise ValueError("invalid SYN_SENT lifetime")
    if case == "multi-scoped" and any(s > 5 for s in pending.values()):
        raise ValueError("unexpected scoped SYN_SENT lifetime")
    gap = trace["control_gap_ms"]
    if type(gap) not in (int, float) or not math.isfinite(gap) or gap <= 0:
        raise ValueError("missing control heartbeat")
    for phase in ("initial", "before", "after", "final"):
        state = evidence[phase]
        if state["default"] != 120 or state["control"] is not None:
            raise ValueError("policy escaped the target Service")
        count = state["target"]
        if phase in ("initial", "final") or case == "multi":
            if count is not None:
                raise ValueError("unexpected target policy")
        elif type(count) is not int or count < 0:
            raise ValueError("invalid policy counter")
    if case == "multi-scoped" and evidence["before"]["target"] >= evidence["after"]["target"]:
        raise ValueError("no scoped SYN observed during replacement")
