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
        for new, other, error in ((3, 2, None), (1, 2, "old client-c socket"), (3, 4, "control transport")):
            remote.side_effect = [[[1]], [[2]], [[new]], [[other]]]
            if error:
                with self.assertRaisesRegex(RuntimeError, error), managed.observe(transfer, primary, control, (managed.HOLDER,), Mock()):
                    pass
            else:
                with managed.observe(transfer, primary, control, (managed.HOLDER,), Mock()):
                    pass

    def test_clients_and_peer_table(self):
        t = Mock()
        t.worker_b.return_value = ["ssh", "guest"]
        self.assertEqual(managed.clients(t, ""), ())
        self.assertEqual(managed.clients(t, "true"), (managed.HOLDER,))
        with self.assertRaises(RuntimeError):
            managed.clients(t, "btoh")
        holder, peer = managed.clients(t, "both")
        self.assertEqual((holder.node, peer.node), ("client-c", "server-b"))
        table = TABLE.replace(managed.TABLE, managed.PEER_TABLE)
        with patch("managed.run", return_value="120\n" + table) as run:
            self.assertEqual(managed.read(peer), (MEMBERS, 12))
            self.assertEqual(run.call_args.args[:2], ("ssh", "guest"))
            self.assertIn(managed.PEER_TABLE, run.call_args.kwargs["data"])
            with self.assertRaises(RuntimeError):
                managed.read(holder)
            run.return_value = "5\n" + table
            with self.assertRaisesRegex(RuntimeError, "server-b SYN_SENT"):
                managed.read(peer)

    @patch("managed.wait", side_effect=lambda read, **kw: read())
    @patch("managed.read", return_value=(MEMBERS, 12))
    @patch("managed.run")
    def test_discovery_on_both_nodes(self, run, read, wait):
        t = Mock()
        t.worker_b.return_value = ["ssh", "guest"]
        nodes = managed.clients(t, "both")
        run.side_effect = ["table ip " + client.table for client in nodes]
        managed.expect(nodes, SimpleNamespace(address=TARGET), SimpleNamespace(address=CONTROL))
        self.assertEqual([c.args[0] for c in read.call_args_list], list(nodes))
        self.assertEqual(run.call_args.args[:2], ("ssh", "guest"))

    @patch("managed.peer_io.measure")
    @patch("managed.expect")
    @patch("managed.sample")
    @patch("managed.read")
    @patch("managed.fenced.pin", return_value="pin")
    @patch("managed.fenced.remote")
    def test_independent_client_evidence(self, remote, pin, read, sample, expect, measure):
        t, probe = Mock(), Mock()
        t.worker_b.return_value = ["ssh", "guest"]
        t.exporter.return_value = {"spec": {"nodeName": "server-b"}, "status": {"podIP": "B"}}
        primary = SimpleNamespace(uid="uid", address=TARGET, binding=SimpleNamespace(pod="A"))
        control = SimpleNamespace(address=CONTROL, binding=SimpleNamespace(pod="other"))
        nodes = managed.clients(t, "both")
        for hits, cookie, control_cookie, error in ((1, 3, 2, None), (0, 3, 2, "no managed SYN"),
                                                   (1, 1, 2, "old server-b"), (1, 3, 4, "control transport")):
            # Identical cookie values in distinct kernels are valid.
            remote.reset_mock()
            remote.side_effect = [[[n]] for n in (1, 2, 1, 2, cookie, control_cookie, 3, 2)]
            read.side_effect = [(MEMBERS, n) for n in (10, 20, 20 + hits, 12)]
            sample.side_effect = lambda stop, target, other, before, client: (3, before, {})
            with self.subTest(error=error):
                monitor = managed.observe(t, primary, control, nodes, probe)
                if error:
                    with self.assertRaisesRegex(RuntimeError, error), monitor:
                        pass
                else:
                    with monitor:
                        pass
                    self.assertEqual([c.args[1] for c in remote.call_args_list],
                                     ["client-c"] * 2 + ["server-b"] * 4 + ["client-c"] * 2)
                    probe.assert_called_once_with("busy")
                    measure.assert_called_once_with(t, primary)
