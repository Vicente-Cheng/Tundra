from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

import fence_adapter
import provider
import qemu


class ProviderTests(unittest.TestCase):
    def setUp(self):
        self.work = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.directory = self.work / "e48"
        self.directory.mkdir()
        self.op = {"ID": "attempt", "ClusterIP": "svc", "SourceIP": "pod", "ExportUID": "export",
                   "Successor": {"PodUID": "probe"}}
        self.plans = {"server-b": ["b"], "client-c": ["c"]}
        self.journal = {"Plans": self.plans, "Recovery": {"PlanDigest": qemu.plan_digest(self.plans)}}
        provider.publish(self.directory, self.journal)
        self.t = Mock()
        self.t.exporter.return_value = None
        self.get = self.enterContext(patch("qemu.get", return_value={"items": []}))
        self.remote = self.enterContext(patch("fenced.remote"))
        self.receipts = {node: {"attempt": "attempt", "service": "svc", "backend": "pod",
                               "plan": plan, "closed": [2049, 4045]} for node, plan in self.plans.items()}
        self.remote.side_effect = lambda t, node, **op: self.receipts[node] if "retrieve" in op else True

    def test_independent_receipts(self):
        qemu.receipts(self.t, self.work, self.op)
        self.assertEqual(self.remote.call_count, 4)
        for bad in (None, {"closed": [2049]}, {"attempt": "old"}, {"plan": ["c"]}):
            with self.subTest(bad=bad), patch.dict(self.receipts, {
                    "server-b": dict(self.receipts["server-b"], **bad) if bad else None}):
                with self.assertRaisesRegex(RuntimeError, "server-b"):
                    qemu.receipts(self.t, self.work, self.op)

    def test_stale_socket_or_live_backend(self):
        self.remote.side_effect = [self.receipts["client-c"], False]
        with self.assertRaisesRegex(RuntimeError, "old socket"):
            qemu.receipts(self.t, self.work, self.op)
        self.get.return_value = {"items": [{"endpoints": [{"addresses": ["pod"]}]}]}
        with self.assertRaisesRegex(RuntimeError, "backend"):
            qemu.receipts(self.t, self.work, self.op)

    def test_replaced_plan(self):
        self.journal["Plans"].pop("server-b")
        provider.publish(self.directory, self.journal)
        with self.assertRaisesRegex(RuntimeError, "plan changed"):
            qemu.receipts(self.t, self.work, self.op)
        self.journal["Recovery"]["PlanDigest"] = qemu.plan_digest(self.plans)
        provider.publish(self.directory, self.journal)
        with self.assertRaisesRegex(RuntimeError, "client set"):
            qemu.receipts(self.t, self.work, self.op)
        self.remote.assert_not_called()

    def test_probe(self):
        pod = qemu.probe(self.op["ID"])
        pod["metadata"]["uid"] = "probe"
        node = {"spec": {"taints": [{"key": qemu.GATE, "value": "only", "effect": "NoSchedule"}]}}
        self.get.side_effect = lambda resource: node if resource.startswith("node/") else pod
        qemu.check_probe(self.op, False)
        with self.assertRaisesRegex(RuntimeError, "already admitted"), patch.dict(pod["spec"], schedulingGates=[]):
            qemu.check_probe(self.op, False)
        with self.assertRaisesRegex(RuntimeError, "identity"), patch.dict(pod["metadata"], uid="other"):
            qemu.check_probe(self.op, False)
        with patch.dict(pod["spec"]["containers"][0], image="ordinary-exporter"):
            with self.assertRaises(qemu.UnsupportedImage):
                qemu.check_probe(self.op, False)
        pod["spec"]["volumes"][1]["persistentVolumeClaim"]["readOnly"] = False
        with self.assertRaisesRegex(RuntimeError, "access"):
            qemu.check_probe(self.op, False)

    def test_expiry(self):
        entry = {"ExpiresAt": "2000-01-01T00:00:00Z"}
        for phase in ("Fence", "Recovery"):
            provider.publish(self.directory, {phase: {"Decision": entry, "Proof": entry}})
            with self.assertRaisesRegex(RuntimeError, "expired"):
                qemu.check_time(self.work, phase)

    @patch("provider.subprocess.run")
    def test_transport_failure_is_not_a_denial(self, run):
        run.return_value.returncode = 1
        with self.assertRaisesRegex(RuntimeError, "unexpected exit"):
            provider.call("grant", {}, reject=True)

    @patch("fence_adapter.standard.hardware")
    def test_external_adapter_requires_hardware_evidence(self, hardware):
        directory = self.work / "e51"
        directory.mkdir()
        op = dict(PreviousEpoch=1, Source={"InstanceID": "a"}, Data={"VolumeID": "d"}, State={"VolumeID": "s"})
        enrollment = dict(Fence={"Operation": op}, JournalUID="journal", RunID="run", PlanDigest="p", SpecDigest="s")
        provider.publish(directory, enrollment)
        message = dict(Action="cut", Protocol="tundra.fencing/v1", Challenge="new", Enrollment=enrollment, Epoch=2)
        with patch.dict(provider.os.environ, TUNDRA_LAB=str(self.work)):
            with self.assertRaises(RuntimeError):
                fence_adapter.execute("cut", dict(message, Epoch=1))
            hardware.assert_not_called()
            hardware.side_effect = RuntimeError("disk busy")
            with self.assertRaisesRegex(RuntimeError, "disk busy"):
                fence_adapter.execute("cut", message)
            hardware.side_effect = None
            reply = fence_adapter.execute("cut", message)
            hardware.assert_called_with("cut", op)
            self.assertEqual((reply["Challenge"], reply["Result"], reply["DataID"], reply["StateID"]),
                             ("new", "detached", "d", "s"))
            self.assertTrue(reply["SourceIsolated"] and reply["DataExclusive"] and reply["StateExclusive"])
