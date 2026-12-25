import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch

import faults


class FaultTests(unittest.TestCase):
    def test_phase_workers_use_checkpoint(self):
        with TemporaryDirectory() as folder:
            root = Path(folder)
            faults.interrupt(root, None, "Hold", lambda s: s.update(first=os.getpid()))
            faults.interrupt(root, "Hold", "Fence", lambda s: s.update(second=os.getpid()))
            state = json.loads((root / "Fence").read_text())
            self.assertEqual(len({os.getpid(), state["first"], state["second"]}), 3)

    def test_pending_requires_scheduler_evidence(self):
        t, export = Mock(), Mock()
        pod = {"spec": {}, "status": {}}
        t.exporter.return_value = pod
        t.ready.return_value = False
        self.assertFalse(faults.pending(t, export))
        condition = {"type": "PodScheduled", "status": "False", "reason": "Unschedulable",
                     "message": "volume node affinity conflict"}
        pod["status"]["conditions"] = [condition]
        self.assertTrue(faults.pending(t, export))
        condition["message"] = "insufficient CPU"
        with self.assertRaisesRegex(RuntimeError, "scheduling failure"):
            faults.pending(t, export)
        pod["spec"]["nodeName"] = "server-b"
        with self.assertRaisesRegex(RuntimeError, "early successor"):
            faults.pending(t, export)


class TransferTests(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted"))
        self.t = Mock()
        self.export = Mock(ns=faults.LAB)
        self.control = Mock(ns=faults.OTHER, address="other")
        self.control.snapshot.return_value = (self.control.binding, "server-b")
        self.t.source_node.return_value = ("node", "True")
        old = {"metadata": {"uid": "old"}}
        self.new = {"metadata": {"uid": "new"}}
        self.t.exporter.return_value = old
        plans = {"client-c": ["C"], "server-b": ["B"]}
        self.enterContext(patch("fenced.inspect_source", return_value=(old, ("pin",), ["svc", "pod"], plans, "node")))
        self.enterContext(patch("fenced.pin", return_value=("pin",)))
        self.enterContext(patch("fenced.release_source", return_value=(1, 2)))
        self.enterContext(patch("fenced.guard"))
        self.enterContext(patch("faults.pending", return_value=True))
        self.enterContext(patch("fenced.verify"))
        self.attach = self.enterContext(patch("fenced.attach", side_effect=self.attach_disks))
        self.enterContext(patch("fenced.remote", side_effect=self.remote))
        # Run callbacks inline to observe calls across phase boundaries.
        self.enterContext(patch("faults.interrupt", side_effect=self.step))
        self.commits = []
        self.receipt = None
        self.change = lambda ack: ack
        self.gone = True

    @staticmethod
    def step(root, previous, phase, work):
        state = json.loads((root / previous).read_text()) if previous else {}
        work(state)
        (root / phase).write_text(json.dumps(state))

    def attach_disks(self, *args):
        self.t.exporter.return_value = self.new
        return 3, self.new

    def remote(self, t, node, **op):
        if "read" in op:
            return ["control"] if op["read"][0] == "other" else [node[-1].upper()]
        if "gone" in op:
            return self.gone
        if "retrieve" in op:
            return self.change(self.receipt)
        self.commits.append(node)
        if "save" in op:
            self.receipt = {"attempt": op["save"], "service": "svc", "backend": "pod",
                            "plan": ["B"], "closed": [2049, 4045]}
        return [2049, 4045]

    def execute(self, mode="recover-ack"):
        return faults.transfer(self.t, self.export, self.control, mode)

    def tearDown(self):
        self.assertEqual(self.commits, ["client-c", "server-b"])

    def test_redelivery(self):
        self.assertIsNotNone(self.execute())
        self.attach.assert_called_once()

    def test_unknown_outcome(self):
        self.assertIsNone(self.execute("lost-ack"))
        self.attach.assert_not_called()

    def test_wrong_attempt(self):
        self.change = lambda ack: dict(ack, attempt="old")
        with self.assertRaisesRegex(RuntimeError, "mismatched"):
            self.execute()
        self.attach.assert_not_called()

    def test_partial_receipt(self):
        self.change = lambda ack: dict(ack, closed=[2049])
        with self.assertRaisesRegex(RuntimeError, "mismatched"):
            self.execute()
        self.attach.assert_not_called()

    def test_old_socket(self):
        self.gone = False
        with self.assertRaisesRegex(RuntimeError, "survived"):
            self.execute()
        self.attach.assert_not_called()
