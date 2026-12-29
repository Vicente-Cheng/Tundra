import json
import os
import unittest
from unittest.mock import Mock, patch

import partition


class PartitionTests(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted", TUNDRA_LAB="/lab"))
        self.t = Mock()
        self.export = Mock(ns=partition.LAB)
        self.control = Mock(ns=partition.OTHER)
        self.export.get.return_value = {"status": {"nodeInfo": {"bootID": "boot"}}}
        self.t.source_node.return_value = ("uid", "Unknown")
        self.t.exporter.return_value = {"metadata": {"uid": "old"}}
        self.source = (self.t.exporter(), "original", ["svc", "pod"],
                       {"client-c": "client-c", "server-b": "server-b"}, "uid")
        self.enterContext(patch("fenced.inspect_source", return_value=self.source))
        self.enterContext(patch("fenced.pin", return_value="original"))
        self.remote = self.enterContext(patch("fenced.remote", side_effect=lambda t, node, **op: node))
        self.run = self.enterContext(patch("partition.run"))
        self.run.return_value = json.dumps({"nftables": [{"rule": {"expr": [{"counter": {"packets": 3}}]}}]})
        self.check = self.enterContext(patch("returning.check_owner"))
        self.enterContext(patch("partition.check_paths"))
        self.enterContext(patch("partition.only_backend", return_value=True))
        self.transfer = self.enterContext(patch("fenced.transfer", return_value={"first verified I/O": 100}))
        self.returning = self.enterContext(patch("partition.bring_back"))
        self.marker = self.enterContext(patch("partition.marker"))
        self.probe = Mock()

    def exercise(self, scenario="return"):
        partition.exercise(self.t, self.export, self.control, scenario, self.probe)

    def tearDown(self):
        self.run.assert_called_with("sudo", "nft", "delete", "table", "ip", partition.TABLE)

    def test_partition_includes_only_the_pinned_pod_and_source_node(self):
        with partition.disconnect("10.42.1.4"):
            self.assertIn("ip saddr { 192.168.241.2, 10.42.1.4 } ip daddr 192.168.241.1 tcp dport 6443",
                          self.run.call_args.kwargs["data"])
        with self.assertRaises(RuntimeError), partition.disconnect("192.168.241.3"):
            self.fail("accepted a non-Pod address")

    def test_heal_keeps_original_writer(self):
        self.t.source_node.side_effect = [("uid", "Unknown")] * 3 + [("uid", "True")]
        self.exercise("heal")
        self.transfer.assert_not_called()
        self.returning.assert_not_called()
        self.assertEqual(self.marker.call_count, 2)
        self.probe.assert_called_once_with("busy")

    def test_return_preserves_pre_partition_snapshot(self):
        self.exercise()
        self.transfer.assert_called_once_with(self.t, self.export, self.control, "both", source=self.source)
        self.returning.assert_called_once()

    def test_fence_failure_never_reboots(self):
        self.transfer.side_effect = RuntimeError("writer still active")
        with self.assertRaisesRegex(RuntimeError, "writer still active"):
            self.exercise()
        self.returning.assert_not_called()

    def test_unknown_alone_is_insufficient(self):
        self.run.return_value = self.run.return_value.replace('"packets": 3', '"packets": 0')
        with self.assertRaisesRegex(RuntimeError, "no API traffic"):
            self.exercise()
        self.transfer.assert_not_called()

    def test_changed_transport(self):
        self.remote.side_effect = ["client-c", "server-b", "changed"]
        with self.assertRaisesRegex(RuntimeError, "changed transports"):
            self.exercise()
        self.transfer.assert_not_called()
