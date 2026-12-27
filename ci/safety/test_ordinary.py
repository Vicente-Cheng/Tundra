import json
import os
import unittest
from unittest.mock import Mock, patch

import ordinary


class OrdinaryTests(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted", SCENARIO="ordinary"))
        self.run = self.enterContext(patch("ordinary.run"))
        self.t = Mock(GRACE="grace ended:")

    def test_filter_cleanup_on_error(self):
        with self.assertRaises(TimeoutError), ordinary.delay_reclaim("10.43.2.1"):
            data = self.run.call_args.kwargs["data"]
            self.assertIn("hook output priority -150", data)
            self.assertIn("ip daddr 10.43.2.1 tcp dport 4045 counter drop", data)
            self.assertNotIn("2049", data)
            raise TimeoutError
        self.run.assert_called_with("sudo", "nft", "delete", "table", "ip", ordinary.TABLE)

    def test_wrong_service(self):
        with self.assertRaises(RuntimeError), ordinary.delay_reclaim("10.42.2.1"):
            self.fail()
        self.run.assert_not_called()

    def test_requires_actual_drops(self):
        self.run.return_value = json.dumps({"nftables": [{"rule": {"expr": [{"counter": {"packets": 0}}]}}]})
        with self.assertRaisesRegex(RuntimeError, "no holder"):
            ordinary.drops()

    def test_verify_grace_evidence(self):
        line = self.t.GRACE + " " + ordinary.INCOMPLETE
        self.assertFalse(ordinary.incomplete(self.t, ""))
        self.assertTrue(ordinary.incomplete(self.t, line))
        self.t.check_clients.assert_called_once_with(line, "told of the restart at ")
        for bad in (line + "\n" + line, line + "\nits lock is refused", line.replace("2 of", "1 of"),
                    line.replace("0 reclaim", "1 reclaim")):
            with self.assertRaises(RuntimeError):
                ordinary.incomplete(self.t, bad)

    def test_verified_write_must_finish_during_grace(self):
        self.t.worker_b.return_value = ["ssh"]
        self.run.return_value = "nonce"
        state = dict(enabled=True, held=0, waiting=0, clients_left_out=0, in_grace=True)
        with patch("ordinary.uuid.uuid4", return_value="nonce"):
            self.t.k.return_value = json.dumps(state)
            ordinary.ordinary_write(self.t, "pod")
            for change in (dict(in_grace=False), dict(held=1), dict(clients_left_out=1), dict(enabled=False)):
                self.t.k.return_value = json.dumps({**state, **change})
                with self.assertRaisesRegex(RuntimeError, "lock state"):
                    ordinary.ordinary_write(self.t, "pod")

    @patch("ordinary.Path.read_text", return_value="probe")
    def test_both_locks_required(self, _):
        self.t.worker_b.return_value = ["ssh"]
        self.run.return_value = "Fresh peer ACQUIRED flock before holder release\nFresh peer excluded for fcntl"
        with self.assertRaisesRegex(RuntimeError, "exclusion"):
            ordinary.conflicting_locks(self.t, "10.42.1.2", "10.43.2.1")

    def test_holder_must_keep_both_descriptors(self):
        self.t.k.return_value = "/data/flock\n/data/fcntl"
        ordinary.holder_open(self.t)
        self.t.k.return_value = "/data/flock"
        with self.assertRaisesRegex(RuntimeError, "descriptor"):
            ordinary.holder_open(self.t)
