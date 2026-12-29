import json
import os
import unittest
from unittest.mock import Mock, patch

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

    @patch("fast.run")
    def test_probe_can_patch_only_the_export_lease(self, run):
        driver = Mock()
        driver.name = "tundra-ha-export"
        run.return_value = "lease"
        pod = {"metadata": {"uid": "primary"}, "status": {"podIP": "10.42.0.5"},
               "spec": {"nodeName": "server-a"}}
        fast.start_probe(driver, pod)
        resources = [json.loads(c.kwargs["data"]) for c in run.call_args_list if "data" in c.kwargs]
        by_kind = {obj["kind"]: obj for obj in resources}
        self.assertEqual(by_kind["Role"]["rules"], [{"apiGroups": ["coordination.k8s.io"],
                         "resources": ["leases"], "resourceNames": [driver.name], "verbs": ["patch"]}])
        self.assertEqual(by_kind["Lease"]["spec"], {"holderIdentity": "primary", "leaseDurationSeconds": 7})
        self.assertNotIn("volumes", by_kind["Pod"]["spec"])
        run.reset_mock()
        pod["metadata"]["uid"] = "successor"
        pod["spec"]["nodeName"] = "server-b"
        fast.start_probe(driver, pod)
        uid, holder, replacement = json.loads(run.call_args_list[0].args[-1])
        self.assertEqual((uid["value"], holder["value"]), ("lease", "primary"))
        self.assertEqual(replacement["value"], {"holderIdentity": "successor", "leaseDurationSeconds": 7})
