from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import managed

TABLE = """table ip %s {
    ct timeout reconnect {
        protocol tcp
        policy = { syn_sent : 5s }
    }
    set services {
        type ipv4_addr
        timeout 60s
        elements = { 10.43.0.1 expires 45s, 10.43.0.10 expires 45s }
    }
    chain local_nfs {
        type filter hook output priority -150; policy accept;
        ip daddr @services tcp dport 2049 ct state 0x8 tcp flags 0x2 / 0x2,0x10 counter packets 12 bytes 720 ct timeout set "reconnect" comment "Tundra managed NFS SYN timeout v1"
    }
}""" % managed.TABLE

TARGET, CONTROL = "10.43.0.1", "10.43.0.10"
MEMBERS = {TARGET, CONTROL}


class ManagedTests(unittest.TestCase):
    def test_release_set(self):
        self.assertEqual(managed.parse(TABLE), (MEMBERS, 12))
        empty = "\n".join(line for line in TABLE.splitlines() if "elements =" not in line)
        self.assertEqual(managed.parse(empty), (set(), 12))
        for token in (managed.TABLE, "syn_sent : 5s", "-150", "@services", "2049", "0x8", "expires", "Tundra"):
            with self.subTest(token=token), self.assertRaises(RuntimeError):
                managed.parse(TABLE.replace(token, "other"))

    @patch("managed.run", return_value="")
    @patch("managed.read")
    def test_reject_set_churn_and_resets(self, read, run):
        for second in (({TARGET}, 13), ({CONTROL}, 13), (MEMBERS, 11), (MEMBERS | {"10.43.0.2"}, 14)):
            stop = Mock()
            stop.wait.side_effect = [False, True]
            read.side_effect = [(MEMBERS, 12), second]
            with self.subTest(second=second), self.assertRaises(RuntimeError):
                managed.sample(stop, TARGET, CONTROL, 12)

    def test_evidence(self):
        managed.validate(12, 13, {}, "A", "B")
        managed.validate(12, 13, {"A": 4}, "A", "B")
        for hits, ttl, new in ((12, 4, "B"), (13, 119, "B"), (13, 4, "A")):
            with self.assertRaises(RuntimeError):
                managed.validate(12, hits, {"A": ttl}, "A", new)

    @patch("managed.expect")
    @patch("managed.read", side_effect=[(MEMBERS, 12), (MEMBERS, 15)] * 3)
    @patch("managed.sample", return_value=(10, 15, {"A": 4}))
    @patch("managed.fenced.pin", return_value="pin")
    @patch("managed.fenced.remote")
    def test_socket_isolation(self, remote, pin, sample, read, expect):
        primary = SimpleNamespace(uid="uid", address=TARGET, binding=SimpleNamespace(pod="A"))
        control = SimpleNamespace(address=CONTROL, binding=SimpleNamespace(pod="C"))
        transfer = Mock()
        transfer.exporter.return_value = {"spec": {"nodeName": "server-b"}, "status": {"podIP": "B"}}
        for new, other, error in ((3, 2, None), (1, 2, "old holder socket"), (3, 4, "control transport")):
            remote.side_effect = [[[1]], [[2]], [[new]], [[other]]]
            if error:
                with self.assertRaisesRegex(RuntimeError, error), managed.observe(transfer, primary, control):
                    pass
            else:
                with managed.observe(transfer, primary, control):
                    pass
