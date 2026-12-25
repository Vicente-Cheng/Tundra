import os
import socket
import struct
import unittest
from tempfile import TemporaryDirectory
from pathlib import Path
from unittest.mock import patch

import transport


class TransportTest(unittest.TestCase):
    row = ("tcp 6 432000 ESTABLISHED src=10.1.0.125 dst=10.43.1.2 sport=951 dport=2049 "
           "src=10.42.1.4 dst=192.168.241.1 sport=2049 dport=951 [ASSURED]")
    pair = ("10.43.1.2", "10.42.1.4")

    def setUp(self):
        rows = self.row + "\n" + self.row.replace("2049", "4045")
        self.plan = [flow + [i + 10] for i, flow in enumerate(transport.flows(rows, *self.pair))]

    def test_scope(self):
        for row in [self.row.replace("2049", "111"), self.row.replace("ESTABLISHED", "SYN_SENT"),
                    self.row.replace("10.42.1.4", "10.42.1.5"), self.row.replace("10.43.1.2", "10.43.1.3"),
                    self.row.replace("sport=2049", "sport=4045"), self.row[:80]]:
            self.assertEqual(list(transport.flows(row, *self.pair)), [])
        with self.assertRaises(ValueError):
            list(transport.flows(self.row, "192.168.1.3", self.pair[1]))

    @patch("transport.exchange")
    def test_read_cookie_words(self, exchange):
        flow = self.plan[0]
        exchange.return_value = (20, bytes([2, 1, 0, 0]) + transport.sockid(flow, 0x10203040abcdef12))
        self.assertEqual(transport.cookie(flow), 0x10203040abcdef12)
        with self.assertRaisesRegex(RuntimeError, "identity"):
            transport.cookie(self.plan[1])

    @unittest.skipUnless(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted",
                         "requires the lab kernel with TCP diagnostics")
    def test_lookup_matches_kernel_cookie(self):
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            with socket.create_connection(listener.getsockname()) as peer:
                expected, = struct.unpack("=Q", peer.getsockopt(socket.SOL_SOCKET, 57, 8))
                self.assertEqual(transport.cookie([*peer.getsockname(), *peer.getpeername()]), expected)

    @patch("transport.cookie", return_value=123)
    @patch("transport.subprocess.check_output")
    def test_require_both_ports(self, command, cookie):
        command.return_value = self.row
        with self.assertRaisesRegex(RuntimeError, "one established"):
            transport.snapshot(*self.pair)

    def test_exact_cookie(self):
        flow = self.plan[0]
        flow[-1] = 0x01020304abcdef01
        msg = transport.request(flow)
        self.assertEqual(len(msg), 72)
        self.assertEqual(struct.unpack_from("!HH", msg, 24), (951, 2049))
        self.assertEqual(struct.unpack_from("=II", msg, 64), (0xabcdef01, 0x01020304))
        for flow[-1] in (0, 2**64 - 1):
            with self.assertRaises(ValueError):
                transport.request(flow)

    @patch("transport.destroy")
    @patch("transport.snapshot")
    def test_reuse_aborts_without_reset(self, snapshot, destroy):
        snapshot.return_value = self.plan
        for field in (1, 4, 6, 7):
            stale = [flow.copy() for flow in self.plan]
            stale[1][field] = 99
            with self.assertRaises(RuntimeError):
                transport.apply(*self.pair, "both", stale)
        destroy.assert_not_called()

    @patch("transport.destroy")
    @patch("transport.cookie", side_effect=lambda flow: flow[-1])
    @patch("transport.snapshot")
    def test_selected_ports_only(self, snapshot, cookie, destroy):
        snapshot.return_value = self.plan
        for mode, ports in transport.PORTS.items():
            destroy.reset_mock()
            self.assertEqual(transport.apply(*self.pair, mode, self.plan), list(ports))
            self.assertEqual([c.args[0][3] for c in destroy.call_args_list], list(ports))

    @patch("transport.apply", return_value=[2049, 4045])
    def test_saved_receipt_is_read_only(self, apply):
        with TemporaryDirectory() as directory, patch("transport.receipt_path", return_value=Path(directory)/"ack"):
            op = {"commit": [*self.pair, "both", self.plan], "save": "cut"}
            self.assertIsNone(transport.operate({"retrieve": "cut"}))
            self.assertEqual(transport.operate(op), [2049, 4045])
            with self.assertRaises(FileExistsError):
                transport.operate(op)
            ack = transport.operate({"retrieve": "cut"})
            self.assertEqual(ack["plan"], self.plan)
            self.assertEqual(ack["closed"], [2049, 4045])
            apply.assert_called_once_with(*op["commit"])

    @patch("transport.cookie")
    def test_original_cookie_still_present(self, cookie):
        cookie.side_effect = [None, self.plan[1][-1]]
        self.assertFalse(transport.operate({"gone": self.plan}))
