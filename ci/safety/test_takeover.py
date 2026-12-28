import base64
import hashlib
import unittest
from unittest.mock import Mock, patch

import standard
import takeover


class StandardTests(unittest.TestCase):
    def setUp(self):
        self.pod = {"spec": {"schedulingGates": [{"name": standard.GATE}], "restartPolicy": "Never",
                             "containers": [{"image": "pinned"}]}}
        self.secret = {"metadata": {"uid": "key"}, "data": {"handle.key": base64.b64encode(b"test").decode()}}
        self.config = {"metadata": {"uid": "config"}, "data": {"config.toml": "test"}}

    def digest(self):
        return standard.spec_digest(self.pod, self.config, self.secret, hashlib.sha256(b"test").hexdigest())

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
        export = Mock(uid="export")
        export.get.return_value = {"items": [{"spec": {"nodeName": "server-b"}}]}
        old = {"metadata": {"labels": {}, "ownerReferences": [{"kind": "ReplicaSet", "controller": True}]}}
        with self.assertRaisesRegex(RuntimeError, "early exporter"):
            takeover.adopt(Mock(), export, old, {"Successor": {"PodUID": "pinned"}})
