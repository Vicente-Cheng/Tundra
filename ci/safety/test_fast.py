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

    @patch("fast.run")
    def test_account_can_patch_only_the_export_lease(self, run):
        driver = Mock()
        driver.name = "tundra-ha-export"
        run.return_value = json.dumps({"metadata": {"uid": "lease", "resourceVersion": "5"}})
        fast.prepare(driver)
        resources = [json.loads(c.kwargs["data"]) for c in run.call_args_list if "data" in c.kwargs]
        by_kind = {obj["kind"]: obj for obj in resources}
        self.assertEqual(by_kind["Role"]["rules"], [{"apiGroups": ["coordination.k8s.io"],
                         "resources": ["leases"], "resourceNames": [driver.name], "verbs": ["patch"]}])
        self.assertEqual(by_kind["RoleBinding"]["subjects"], [
            {"kind": "ServiceAccount", "name": driver.name, "namespace": fast.LAB}])
        self.assertEqual(by_kind["Lease"]["spec"], {"leaseDurationSeconds": 7})
        self.assertNotIn("Pod", by_kind)

        for node, pod_uid, expected in (("server-a", "primary", "5"), ("server-b", "successor", "primary")):
            run.reset_mock()
            pod = {"metadata": {"uid": pod_uid}, "spec": {"nodeName": node},
                   "status": {"initContainerStatuses": [{"name": "heartbeat", "ready": True,
                               "state": {"running": {}}, "restartCount": 0}]}}
            fast.assign(driver, pod)
            uid, guard, replacement = json.loads(run.call_args_list[0].args[-1])
            self.assertEqual((uid["value"], guard["value"]), ("lease", expected))
            self.assertEqual(replacement["value"], {"holderIdentity": pod_uid, "leaseDurationSeconds": 7})

    @patch.dict(os.environ, TUNDRA_EXPORTER_IMAGE="exporter", TUNDRA_SIDECAR_IMAGE="tundra:sha")
    def test_native_sidecar_is_the_only_token_consumer(self):
        for name, node in ((PRIMARY, "server-a"), (fast.POD, "server-b")):
            spec = writer("export", name, node, "run", "lease")["spec"]
            self.assertEqual(spec["restartPolicy"], "Never")
            self.assertFalse(spec["automountServiceAccountToken"])
            self.assertEqual(spec["serviceAccountName"], "tundra-ha-export")
            server, = spec["containers"]
            delay, agent = spec["initContainers"]
            self.assertEqual((agent["image"], agent["args"], agent["restartPolicy"]),
                             ("tundra:sha", ["--heartbeat"], "Always"))
            env = {v["name"]: v for v in agent["env"]}
            self.assertEqual(env["TUNDRA_POD_UID"]["valueFrom"]["fieldRef"]["fieldPath"], "metadata.uid")
            self.assertEqual(env["TUNDRA_LEASE_UID"]["value"], "lease")
            self.assertEqual(env["TUNDRA_EXPORT_UID"]["value"], "export")
            self.assertEqual(env["TUNDRA_LEASE_NAMESPACE"]["value"], "tundra-system")
            mount, = agent["volumeMounts"]
            self.assertTrue(mount["readOnly"])
            self.assertEqual(mount["name"], "heartbeat-api")
            for container in (server, delay):
                self.assertNotIn(mount["name"], [m["name"] for m in container.get("volumeMounts", [])])
            token, ca = spec["volumes"][-1]["projected"]["sources"]
            self.assertEqual(token["serviceAccountToken"]["path"], "token")
            self.assertEqual(ca["configMap"]["name"], "kube-root-ca.crt")
