"""E57. Supply QEMU facts and crash the external Go supervisor before the reset reply."""

from contextlib import contextmanager
import json
from pathlib import Path
import signal
import subprocess

from controller_ha import CHECKPOINT, leader, now, validate_decision
from fixture import require, wait
from provider import publish
import qemu


def check_reservation(current, state):
    status = state["Status"]
    require(current == state["Coordinator"] and current["ResetsReserved"]
            and current["Transfer"]["Phase"] == "AwaitResets" and not state["Attached"]
            and status.get("Standard") is None and status["Recovery"] is None,
            "lost reset reservation or early grant")


@contextmanager
def running(directory, driver):
    site = Lab(directory, driver)
    try:
        site.start()
        yield site
    finally:
        if site.child and site.child.poll() is None:
            site.child.terminate()
            site.child.wait(timeout=200)


class Lab:
    child = None

    def __init__(self, directory, driver):
        self.directory = directory
        self.driver = driver

    def start(self):
        self.child = subprocess.Popen(["bin/tundra-supervisor", "--dir", str(self.directory),
                                       "--adapter", str(Path("ci/safety/fence_adapter.py").resolve()),
                                       "--namespace", "tundra-system"])
        self.until(lambda: (self.directory / ".authority.lock").exists())

    def until(self, read):
        def poll():
            require(self.child.poll() is None, "supervisor exited early")
            return read()
        return wait(poll, interval=0.2, timeout=210)

    def state(self):
        return json.loads((self.directory / "provider.json").read_text())

    def checkpoint(self):
        raw = self.driver.journal().get("data", {}).get(CHECKPOINT)
        return raw and json.loads(raw)

    def report(self, view):
        require(leader() == self.driver.manager, "unexpected manager change")
        publish(self.directory, dict(Version=self.current["Version"], ObservedAt=now(), View=view), "evidence.json")

    def authorize(self, enrollment, identity):
        require(not (self.directory / "provider.json").exists() and not (self.directory / "effects").exists()
                and not self.checkpoint(), "transfer during partition or without approval")
        print("E57 supervisor stayed idle through partition and heartbeat expiry", flush=True)
        publish(self.directory, enrollment)
        self.current = self.until(self.checkpoint)
        require(self.current["Transfer"]["Phase"] == "AwaitFence", "unexpected first checkpoint")
        self.driver.confirm(self.current)
        self.report(dict(identity, AdmissionClosed=True))
        return self.until(lambda: self.state()["Fence"] and self.state()["Status"])

    def observe(self, view, phase):
        self.report(view)

        def consumed():
            value = self.checkpoint()
            return value and value != self.current and value

        self.current, previous = self.until(consumed), self.current
        intent = "RequestStandardStart" if phase == "AwaitStart" and not self.current["Transfer"]["StartRef"] else ""
        validate_decision(previous, self.current, phase, intent)
        self.driver.confirm(self.current)
        return self.current["Transfer"]

    def transfer(self, t, view, plans, mark):
        self.report(view)
        self.until(lambda: (self.directory / "reset-waiting").exists())
        self.child.kill()
        require(self.child.wait(timeout=10) == -signal.SIGKILL, "supervisor did not crash")
        self.current = self.checkpoint()
        check_reservation(self.current, self.state())
        self.driver.confirm(self.current)
        op = view["Operation"]
        qemu.verify_receipts(t, op, plans)
        mark("supervisor killed before reset acknowledgement")
        self.start()
        view.update(ResetsConfirmed=True, OldTransportsGone=True)
        self.observe(view, "AwaitStart")
        granted = self.observe(view, "AwaitStart")
        require(granted["StartRef"] and not granted["RunID"], "missing manager grant pin")
        self.until(lambda: self.state()["Attached"])
        return granted

    def finish(self):
        require(self.child.wait(timeout=45) == 0, "supervisor failed to confirm Available")
        effects = (self.directory / "effects").read_text().splitlines()
        require(effects == ["cut", "reset", "start"], f"wrong dispatch sequence {effects}")
        require(self.current == self.state()["Coordinator"], "terminal records disagree")
        print("E57 recovered both receipts after SIGKILL, one cut, one reset batch, one start", flush=True)
