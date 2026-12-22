import io
import unittest
from contextlib import redirect_stdout
from unittest.mock import patch

from guest import check
from transport import reconnects, syn_times, transport_report, write_delta


class TransportTest(unittest.TestCase):
    def setUp(self):
        self.baseline = {"mountstats": ["WRITE: 20 20 0 500 150 6000 12 6012 0"]}
        self.record = {
            "route": {"old": "10.42.0.1", "new": "10.42.0.2", "start_ms": 1000,
                      "end_ms": 140000, "control": {"status": "connected", "ms": 0.25}},
            "ready": 5000,
            "io": {"fsync": 120100, "mountstats": ["WRITE: 23 23 0 600 250 126000 17 126017 0"]},
        }

    def test_trace_excludes_other_cycles_and_control_flows(self):
        def packet(ts, port, dest, flags="S"):
            return f"{ts}.000000 IP 192.168.241.2.{port} > 10.42.0.{dest}.2049: Flags [{flags}], seq 1"

        lines = [packet(0, 800, 2), packet(2, 800, 1), packet(8, 800, 1),
                 packet(9, 800, 2, "R."), packet(11, 41000, 2),
                 packet(121, 800, 2), packet(145, 800, 1)]
        with redirect_stdout(io.StringIO()) as summary:
            transport_report(self.baseline, {1: self.record}, lines)
        self.assertIn("| 1 | 120100.0 | 120000 / 5 | 1 | 120000 | 0.25 |", summary.getvalue())
        self.record["route"]["old"] = self.record["route"]["new"]
        self.assertEqual(reconnects(self.record, list(syn_times(lines))), ("n/a", "n/a"))

    def test_missing_or_reset_counters(self):
        self.assertEqual(write_delta({}, self.record["io"]), "n/a")
        self.assertEqual(write_delta(self.record["io"], self.baseline), "n/a")

    def test_empty_capture_is_not_evidence(self):
        with redirect_stdout(io.StringIO()), self.assertRaisesRegex(ValueError, "no reserved-port"):
            transport_report(self.baseline, {1: self.record}, [])

    @patch("guest.subprocess.check_output", side_effect=["SYN-SENT\n", "tcp\n"])
    @patch("guest.socket.socket")
    def test_control_timeout_remains_visible(self, sock, _):
        probe = sock.return_value.__enter__.return_value
        probe.connect.side_effect = TimeoutError()
        probe.getsockname.return_value = ("192.168.241.2", 41000)
        control = check("10.43.1.2")
        self.assertEqual(control["status"], "TimeoutError")
        self.assertEqual(control["port"], 41000)
        self.assertEqual(control["sockets"], ["SYN-SENT"])


if __name__ == "__main__":
    unittest.main()
