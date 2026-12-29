import json
import os
import unittest
from unittest.mock import Mock, patch

from controller_ha import PRIMARY, writer
import fast


class FastDetectionTests(unittest.TestCase):
    def test_requires_expiry_for_the_pinned_export_before_enrollment(self):
        driver = Mock(uid="journal", lease_uid="lease", generation=1)
        driver.export.uid = "export"
        ha = {"leaseUID": "lease", "journalUID": "journal"}
        ready = {"type": "Ready", "status": "False", "reason": "HALeaseMissing"}
        driver.export.get.return_value = {
            "metadata": {"uid": "export", "generation": 1},
            "status": {"ha": ha, "conditions": [ready]}}
        self.assertFalse(fast.expired(driver))
        ready["reason"] = "HAHeartbeatExpired"
        self.assertTrue(fast.expired(driver))
        for key in ("leaseUID", "journalUID", "operationID"):
            with patch.dict(ha, {key: "other"}), self.assertRaises(RuntimeError):
                fast.expired(driver)

    @patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted", SCENARIO="controller", TUNDRA_MANAGER_MODE="fast")
    @patch("fast.run")
    def test_no_label_or_pod_removal_without_exact_unexpired_proof(self, run):
        t = Mock()
        t.source_node.return_value = ("node", "True")
        t.exporter.return_value = None
        op = {"Source": {"NodeUID": "node", "PodUID": "writer"}, "PreviousEpoch": 1, "ExportUID": "export"}
        proof = dict(Operation=op, Epoch=2, DataExclusive=True, StateExclusive=True, SourceIsolated=True,
                     ExpiresAt="2100-01-01T00:00:00Z")
        for change in (dict(Operation={}), dict(Epoch=1), dict(DataExclusive=False), dict(StateExclusive=False),
                       dict(SourceIsolated=False), dict(ExpiresAt="2020-01-01T00:00:00Z")):
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                fast.retire(t, op, {**proof, **change}, Mock())
        t.k.assert_not_called()
        run.assert_not_called()
        fast.retire(t, op, proof, Mock())
        self.assertEqual(json.loads(t.k.call_args.args[-1])[0]["value"], "node")
        self.assertEqual(json.loads(run.call_args.kwargs["data"])["preconditions"], {"uid": "writer"})

    @patch("fast.check_access")
    @patch("fast.run")
    def test_helm_enrollment_and_provider_lease_assignment(self, run, check):
        driver = Mock()
        driver.name = "tundra-ha-export"
        driver.export.uid = "export"
        run.return_value = json.dumps({"metadata": {"uid": "lease", "resourceVersion": "5"}})
        fast.prepare(driver)
        upgrade, create = run.call_args_list
        self.assertEqual(upgrade.args[:3], ("helm", "upgrade", "tundra"))
        value = upgrade.args[upgrade.args.index("--set-json") + 1]
        self.assertEqual(value, "heartbeat.exports=" + json.dumps([{"namespace": fast.LAB, "exportUID": "export"}]))
        check.assert_called_once_with("export")
        lease = json.loads(create.kwargs["data"])
        self.assertEqual(lease["kind"], "Lease")
        self.assertEqual(lease["spec"], {"leaseDurationSeconds": 7})

        for node, pod_uid, expected in (("server-a", "primary", "5"), ("server-b", "successor", "primary")):
            run.reset_mock()
            pod = {"metadata": {"uid": pod_uid}, "spec": {"nodeName": node},
                   "status": {"initContainerStatuses": [{"name": "heartbeat", "ready": True,
                               "state": {"running": {}}, "restartCount": 0}]}}
            fast.assign(driver, pod)
            uid, guard, replacement = json.loads(run.call_args_list[0].args[-1])
            self.assertEqual((uid["value"], guard["value"]), ("lease", expected))
            self.assertEqual(replacement["value"], {"holderIdentity": pod_uid, "leaseDurationSeconds": 7})

    @patch.dict(os.environ, TUNDRA_EXPORTER_IMAGE="exporter")
    @patch("fast.render")
    def test_provider_receives_complete_templates(self, render):
        for name, node in ((PRIMARY, "server-a"), (fast.POD, "server-b")):
            self.assertIs(writer("export", name, node, "run", "lease"), render.return_value)
            pod, uid, lease = render.call_args.args
            self.assertEqual((uid, lease), ("export", "lease"))
            self.assertEqual(pod["metadata"]["namespace"], fast.LAB)
            self.assertEqual("schedulingGates" in pod["spec"], node == "server-b")
            self.assertEqual(pod["spec"]["initContainers"][0]["name"], "wait-for-routing")

    @patch("fast.subprocess.run")
    def test_rbac_errors_are_not_denials(self, run):
        yes = Mock(returncode=0, stdout="yes")
        no = Mock(returncode=1, stdout="no")
        run.side_effect = [yes, no, no]
        fast.check_access("export")
        for response in (yes, Mock(returncode=1, stdout="")):
            run.side_effect = [yes, response]
            with self.assertRaises(RuntimeError):
                fast.check_access("export")
