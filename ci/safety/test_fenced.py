import os
import unittest
from unittest.mock import Mock, patch

import fenced


class FenceTests(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted", TUNDRA_LAB="/lab"))
        self.t = Mock()
        self.t.source_node.return_value = ("uid", "True")
        self.t.cut_power.return_value = (1, 2, 3)
        self.old = {"spec": {"nodeName": "server-a"}, "metadata": {"uid": "original"},
                    "status": {"podIP": "10.42.1.4"}}
        self.t.exporter.side_effect = [self.old] + [None] * 4
        self.export = Mock(uid="abc", ns="tundra-lab", address="10.43.0.1")
        self.export.binding.uid = "original"
        self.export.binding.pod = "10.42.1.4"
        self.export.get.return_value = {"items": []}
        self.control = Mock(address="10.43.0.2")
        self.control.binding.pod = "10.42.2.5"
        self.pin = self.enterContext(patch("fenced.pin", return_value="svc"))
        self.writer = Mock()
        self.enterContext(patch.dict("sys.modules", disks=Mock(check_writer=self.writer)))
        self.remote = self.enterContext(patch("fenced.remote"))
        self.remote.side_effect = ["C", "B", "C", "B", "other", [2049], [2049], "other"]

    def execute(self):
        fenced.fence_and_reset(self.t, self.export, self.control, "nfs", Mock())

    def tearDown(self):
        calls = [c for c in self.remote.call_args_list if "commit" in c.kwargs]
        self.assertEqual(len(calls), getattr(self, "expected", 0))

    def test_missing_fence(self):
        self.t.cut_power.side_effect = TimeoutError("VM exit not confirmed")
        with self.assertRaises(TimeoutError):
            self.execute()
        self.t.recover_dead_node.assert_not_called()

    def test_disk_writer_returned(self):
        self.writer.side_effect = RuntimeError("writer")
        with self.assertRaisesRegex(RuntimeError, "writer"):
            self.execute()

    def test_service_replaced(self):
        self.pin.side_effect = ["svc", "replacement"]
        with self.assertRaisesRegex(RuntimeError, "identity"):
            self.execute()

    def test_replacement_pending_on_node(self):
        self.t.exporter.side_effect = [self.old, {"spec": {"nodeName": "server-b"}}]
        with self.assertRaisesRegex(RuntimeError, "scheduled"):
            self.execute()

    def test_service_still_routes(self):
        self.export.get.return_value = {"items": [{"endpoints": [{}]}]}
        with self.assertRaisesRegex(RuntimeError, "backend"):
            self.execute()

    def test_peer_preflight_fails_before_holder_reset(self):
        self.remote.side_effect = ["C", "B", "C", "changed"]
        with self.assertRaisesRegex(RuntimeError, "server-b"):
            self.execute()

    def test_partial_reset_aborts_before_attach(self):
        self.expected = 1
        self.remote.side_effect = ["C", "B", "C", "B", "other", []]
        with self.assertRaisesRegex(RuntimeError, "incomplete"):
            self.execute()

    def test_control_changed(self):
        self.expected = 2
        self.remote.side_effect = ["C", "B", "C", "B", "other", [2049], [2049], "changed"]
        with self.assertRaisesRegex(RuntimeError, "control sockets"):
            self.execute()

    def test_both_clients(self):
        self.expected = 2
        self.execute()
        self.assertEqual(self.writer.call_count, 4)
        self.t.recover_dead_node.assert_called_once()
