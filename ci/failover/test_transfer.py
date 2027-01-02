import unittest
from unittest.mock import Mock, call, patch

import transfer


class EvidenceTests(unittest.TestCase):
    contacts = ('NLM client 192.168.241.1 "runner": told of the restart at 10.42.1.4\n'
                'NLM client 192.168.241.3 "server-b": told of the restart at 10.42.1.4\n')

    def test_two_names_at_one_address_are_not_two_clients(self):
        summary = f"INFO {transfer.GRACE} {transfer.EXPECTED}"
        for bad in ("", self.contacts.replace("241.3", "241.1"), self.contacts.replace("server-b", "runner")):
            with self.assertRaisesRegex(RuntimeError, "distinct holder"):
                transfer.check_grace(bad + summary)

    def test_initial_records_must_also_be_distinct(self):
        records = self.contacts.replace("told of the restart at", "recorded,")
        transfer.check_clients(records, "recorded,")
        with self.assertRaises(RuntimeError):
            transfer.check_clients(records.replace("241.3", "241.1"), "recorded,")

    def test_grace_requires_all_clients_and_both_reclaims(self):
        summary = f"INFO {transfer.GRACE} {transfer.EXPECTED}"
        self.assertFalse(transfer.check_grace("starting"))
        self.assertTrue(transfer.check_grace(self.contacts + summary))
        for bad in (summary.replace("2 of 2", "1 of 2"), summary.replace("2 reclaim", "1 reclaim"),
                    summary.replace("0 refused", "1 refused"), summary + "\n" + summary,
                    summary + "\nits lock is refused"):
            with self.assertRaises(RuntimeError):
                transfer.check_grace(self.contacts + bad)

    def test_recovery_uses_the_first_completion_after_detach(self):
        report = {"verified_ns": [100, 300, 2300, 2500], "samples": 3, "fsync": 0.0018, "gap": 0.002}
        timing = transfer.recovery(report, 200, 400, 600)
        self.assertEqual(timing["first verified I/O"], 0.0021)
        self.assertEqual(timing["I/O gap across transfer"], 0.002)

    def test_incomplete_or_impossible_trace_cannot_pass(self):
        for stamps in ([100, 300], [100, 500, 700], [100, 1000, 900], [250, 700]):
            with self.assertRaises(RuntimeError):
                transfer.recovery({"verified_ns": stamps, "samples": len(stamps) - 1}, 200, 400, 600)


class NodeLossTests(unittest.TestCase):
    old = {"metadata": {"name": "exporter", "uid": "pod-a"}}

    @patch("transfer.subprocess.run")
    @patch("transfer.k")
    @patch("transfer.source_node", return_value=("node-a", "True"))
    @patch("transfer.cut_power", side_effect=RuntimeError("not fenced"))
    def test_no_kubernetes_changes_or_reattach_without_fencing(self, cut, node, k, run):
        with self.assertRaisesRegex(RuntimeError, "not fenced"):
            transfer.move("export", self.old, True)
        k.assert_not_called()
        run.assert_not_called()

    @patch("transfer.k")
    @patch("transfer.source_node", return_value=("replacement", "Unknown"))
    def test_changed_node_cannot_be_tainted(self, node, k):
        with self.assertRaisesRegex(RuntimeError, "replaced"):
            transfer.recover_dead_node("node-a", self.old, Mock())
        k.assert_not_called()

    @patch("transfer.time.sleep")
    @patch("transfer.k", return_value="pod-a")
    @patch("transfer.source_node", side_effect=[("node-a", "True"), ("node-a", "Unknown")])
    def test_waits_for_detection_then_uses_out_of_service(self, node, k, sleep):
        mark = Mock()
        transfer.recover_dead_node("node-a", self.old, mark)
        sleep.assert_called_once_with(1)
        self.assertEqual(k.call_args_list, [
            call("get", "pod/exporter", "-o", "jsonpath={.metadata.uid}"),
            call("label", "node", "server-a", transfer.LABEL + "-"),
            call("taint", "node", "server-a", "node.kubernetes.io/out-of-service=nodeshutdown:NoExecute"),
            call("wait", "--for=delete", "pod/exporter", "--timeout=120s", timeout=130),
        ])
        self.assertEqual(mark.call_args_list, [
            call("A Ready=Unknown"), call("out-of-service taint applied"), call("old Pod gone"),
        ])


if __name__ == "__main__":
    unittest.main()
