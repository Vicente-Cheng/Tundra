import base64
import hashlib
import unittest
from unittest.mock import Mock, patch

import standard
import supervised
import takeover


class StandardTests(unittest.TestCase):
    def setUp(self):
        self.pod = {"spec": {"schedulingGates": [{"name": standard.GATE}], "restartPolicy": "Never",
                             "containers": [{"image": "pinned"}]}}
        self.secret = {"metadata": {"uid": "key"}, "data": {"handle.key": base64.b64encode(b"test").decode()}}
        self.config = {"metadata": {"uid": "config"}, "data": {"config.toml": "test"}}

    def digest(self):
        return standard.spec_digest(self.pod, self.config, self.secret, hashlib.sha256(b"test").hexdigest())

    def test_supervisor_reset_window(self):
        checkpoint = dict(ResetsReserved=True, Transfer=dict(Phase="AwaitResets"))
        # The Go provider omits Standard until a grant exists.
        state = dict(Coordinator=checkpoint, Status=dict(Recovery=None), Attached=False)
        supervised.check_reservation(checkpoint, state)
        for grant in ("Standard", "Recovery"):
            with patch.dict(state["Status"], {grant: {}}), self.assertRaisesRegex(RuntimeError, "early grant"):
                supervised.check_reservation(checkpoint, state)
        with self.assertRaisesRegex(RuntimeError, "reservation"):
            supervised.check_reservation(dict(checkpoint, ResetsReserved=False), state)

    def test_spec_pins(self):
        before = self.digest()
        self.pod["spec"].pop("schedulingGates")
        self.pod["spec"]["nodeName"] = "server-b"
        self.assertEqual(before, self.digest())
        with patch.dict(self.pod["spec"]["containers"][0], image="other"):
            self.assertNotEqual(before, self.digest())
        with patch.dict(self.config["data"], extra="changed"):
            self.assertNotEqual(before, self.digest())
        self.secret["data"]["handle.key"] = "AA=="
        with self.assertRaisesRegex(RuntimeError, "key changed"):
            self.digest()

    @patch("standard.unexpired")
    @patch("standard.fenced.guard")
    @patch("standard.fenced.remote")
    def test_reset_barrier(self, remote, guard, unexpired):
        op = dict(ID="attempt", ExportUID="export", ClusterIP="service", SourceIP="old",
                  ServiceUID="uid", Generation=1, Data={"ClaimUID": "data"}, State={"ClaimUID": "state"})
        plans = {"client-c": ["c"], "server-b": ["b"]}
        journal = {"Plans": plans, "Fence": {"Decision": {}}}
        record = {"Status": {}, "Attached": False,
                  "Coordinator": {"ResetsReserved": False, "Transfer": {"Phase": "AwaitResets"}}}
        with self.assertRaisesRegex(RuntimeError, "reservation"):
            standard.reset_clients(None, journal, record, op)
        remote.assert_not_called()
        record["Coordinator"]["ResetsReserved"] = True
        remote.side_effect = [["c"], ["changed"]]
        with self.assertRaisesRegex(RuntimeError, "changed plan"):
            standard.reset_clients(None, journal, record, op)
        guard.assert_not_called()
        remote.side_effect = [["c"], ["b"], [2049, 4045], [2049, 4045]]
        standard.reset_clients(None, journal, record, op)
        self.assertEqual((guard.call_count, unexpired.call_count), (2, 2))
        for call, (node, plan) in zip(remote.call_args_list[-2:], plans.items()):
            self.assertEqual(call.args, (None, node))
            self.assertEqual(call.kwargs, dict(commit=("service", "old", "both", plan), save="attempt"))

    def test_grace_requires_checked_logs(self):
        t = Mock(GRACE="grace:")
        line = "grace: 2 of 2 recorded client(s) told, 2 reclaim(s) granted, 0 refused"
        self.assertEqual(takeover.grace_summary(t, line), dict(Notified=2, Recorded=2, Granted=2, Refused=0))
        t.check_grace.assert_called_once_with(line)
        t.check_grace.return_value = False
        with self.assertRaisesRegex(RuntimeError, "missing final"):
            takeover.grace_summary(t, line)

    @patch("takeover.wait", lambda f: f())
    def test_no_adoption_of_scheduled_pod(self):
        export = Mock(uid="export", driver=None)
        export.get.return_value = {"items": [{"spec": {"nodeName": "server-b"}}]}
        old = {"metadata": {"labels": {}, "ownerReferences": [{"kind": "ReplicaSet", "controller": True}]}}
        with self.assertRaisesRegex(RuntimeError, "early exporter"):
            takeover.adopt(Mock(), export, old, {"Successor": {"PodUID": "pinned"}})
