import unittest
from unittest.mock import call, patch

from transports import inspect, stale_flows


class TransportTests(unittest.TestCase):
    row = ("tcp 6 432000 ESTABLISHED src=10.1.0.125 dst=10.43.1.2 sport=951 dport=2049 "
           "src=10.42.1.4 dst=192.168.241.1 sport=2049 dport=951 [ASSURED]")

    def test_matching_requires_both_tuples(self):
        rows = [self.row, self.row.replace("2049", "4045"),
                self.row.replace("2049", "111"), self.row.replace("ESTABLISHED", "SYN_SENT"),
                self.row.replace("10.42.1.4", "10.42.2.3"), self.row.replace("10.43.1.2", "10.43.1.3"),
                self.row.replace("sport=2049", "sport=4045"), self.row[:70]]
        self.assertEqual(list(stale_flows("\n".join(rows), "10.43.1.2", "10.42.1.4")),
                         [("10.1.0.125", "951", "2049"), ("10.1.0.125", "951", "4045")])

    @patch("transports.subprocess.check_output")
    def test_reset_uses_the_exact_socket_filter(self, command):
        match = ["state", "established", "src", "10.1.0.125", "sport", "=", ":951",
                 "dst", "10.43.1.2", "dport", "=", ":2049"]
        command.side_effect = [self.row, "socket", "closed"]
        inspect("10.43.1.2", "10.42.1.4", True)
        self.assertEqual(command.call_args_list[1:], [
            call(["ss", "-Hnto", *match], text=True), call(["ss", "-HKnt", *match], text=True)])

    @patch("transports.subprocess.check_output")
    def test_control_only_observes(self, command):
        command.side_effect = [self.row, "socket"]
        inspect("10.43.1.2", "10.42.1.4", False)
        self.assertEqual(command.call_count, 2)
        self.assertEqual(command.call_args.args[0][:2], ["ss", "-Hnto"])

    @patch("transports.subprocess.check_output")
    def test_no_reset_evidence_cannot_pass(self, command):
        for results in ([""], [self.row, "socket", ""]):
            command.side_effect = results
            with self.assertRaises(RuntimeError):
                inspect("10.43.1.2", "10.42.1.4", True)
