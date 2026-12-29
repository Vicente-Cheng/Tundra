import json
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import peer_io

BASE = {"samples": 1}
REPORT = {"samples": 2, "gap": 5, "fsync": 3, "verified_ns": [1, 5000001, 6000001]}


class PeerTests(unittest.TestCase):
    def test_verified_sequence(self):
        self.assertEqual(peer_io.verify(BASE, REPORT, 4), 5)
        for change in (dict(samples=3), dict(gap=10), dict(verified_ns=[1, 1, 5000001])):
            with self.assertRaises(RuntimeError):
                peer_io.verify(BASE, {**REPORT, **change}, 4)
        with self.assertRaisesRegex(RuntimeError, "holder missed"):
            peer_io.verify(BASE, REPORT, 3)

    @patch("peer_io.subprocess.Popen")
    def test_cross_mount_read_after_exit(self, popen):
        t = Mock()
        proc = popen.return_value.__enter__.return_value
        proc.wait.return_value = 0
        t.k.side_effect = [json.dumps(BASE), "", json.dumps(REPORT), "", "5"]
        with peer_io.measure(t, SimpleNamespace(k=["kubectl"])):
            self.assertEqual(t.k.call_count, 1)
        self.assertEqual(t.k.call_args.args[:2], ("exec", "holder"))
        self.assertEqual(popen.call_args.args[0][:3], ["kubectl", "exec", "peer"])

    @patch("peer_io.subprocess.Popen")
    def test_error_stops_observation(self, popen):
        t = Mock()
        proc = popen.return_value.__enter__.return_value
        proc.poll.return_value = None
        t.k.return_value = json.dumps(BASE)
        with self.assertRaises(TimeoutError), peer_io.measure(t, SimpleNamespace(k=["kubectl"])):
            raise TimeoutError
        proc.kill.assert_called_once()
