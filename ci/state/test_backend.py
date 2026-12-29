import base64
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import backend
from summary import GRACE, artifact, distribution, report, validate
from trials import identity, plan
from test_reconnect import example
from test_mitigation import evidence

IMAGE = "ghcr.io/polrstorage/arcticwolf@sha256:" + "a" * 64


class BackendTests(unittest.TestCase):
    def test_matched_inputs(self):
        for mode in backend.BACKENDS:
            config, pv, claim, pod = backend.resources("lab", "10.43.0.3", mode, IMAGE)
            spec = pod["spec"]
            server, = spec["containers"]
            self.assertEqual(server["image"], IMAGE)
            self.assertEqual(spec["restartPolicy"], "Never")
            self.assertEqual(spec["automountServiceAccountToken"], mode == "secret")
            self.assertEqual(pv["spec"]["claimRef"]["namespace"], "lab")
            self.assertEqual(pv["spec"]["csi"]["driver"], "nfs.csi.k8s.io")
            self.assertEqual(pv["metadata"]["name"], claim["spec"]["volumeName"])
            config = config["data"]["config.toml"]
            self.assertIn('notify_name = "10.43.0.3"', config)
            self.assertEqual("state_dir" in config, mode == "pvc")
            self.assertEqual('state_secret = "nlm-state"' in config, mode == "secret")
            for items in (spec["volumes"], server["volumeMounts"]):
                self.assertEqual({v["name"] for v in items},
                                 {"config", "key", "data"} | ({"state"} if mode == "pvc" else set()))

    def test_minimum_access(self):
        secret, account, role, binding = backend.access("lab")
        self.assertEqual(secret["metadata"]["name"], backend.STATE)
        self.assertEqual(role["rules"], [dict(apiGroups=[""], resources=["secrets"],
                                              resourceNames=[backend.STATE], verbs=["get", "update"])])
        self.assertEqual(binding["subjects"], [dict(kind="ServiceAccount", namespace="lab",
                                                   name=account["metadata"]["name"])])

    def test_claim(self):
        for action in ("held", "given back"):
            token = "a" * 32
            encoded = base64.b64encode(f"{action} {token}\n".encode())
            obj = dict(metadata=dict(uid="uid"), data=dict(holder=encoded, state="MQ=="))
            self.assertEqual(backend.ownership(obj), ("uid", action, token))
            obj["data"]["damaged-a"] = "bad"
            with self.assertRaises(ValueError):
                backend.ownership(obj)

    def test_clock(self):
        result = backend.recovery(dict(samples=2, verified_ns=[1, 4, 9]), 3, 5, 8)
        self.assertEqual(result, dict(first_ms=6e-6, gap_ms=5e-6))
        for stamps in ([1, 6, 9], [1, 5, 4], [4, 9, 10], [1, 2, 3]):
            with self.assertRaises(ValueError):
                backend.recovery(dict(samples=2, verified_ns=stamps), 3, 5, 8)


@patch.dict(os.environ, GITHUB_SHA="revision", GITHUB_RUN_ID="42", GITHUB_RUN_ATTEMPT="1",
            TUNDRA_EXPORTER_IMAGE=IMAGE)
class StabilityTests(unittest.TestCase):
    @staticmethod
    def sample(cell):
        clean = cell["scenario"] not in ("kill", "power")
        trace = example()
        scoped = cell["scenario"] == "multi-scoped"
        trace["policy"] = evidence(scoped)
        trace["pending_s"] = {trace["old"][1]: 4 if scoped else 119}
        return dict(**identity(), **cell, predecessor="given back" if clean else "held", stage="complete",
                    transport=trace, ready_ms=10, first_ms=1000, gap_ms=9, grace_ms=25, rejoined=True, grace=[GRACE],
                    grace_verified=True, verified_exports=2 if cell["scenario"] in ("multi", "multi-scoped") else 1,
                    drops=1, peak_ms=12, frozen=int(cell["backend"] == "secret"))

    def test_plan(self):
        for n in (1, 5, 10, 20):
            cells = list(plan(str(n)))
            self.assertEqual(len(cells), 6 + n * 8)
            self.assertEqual(len(set(map(artifact, cells))), len(cells))
            for case in backend.CASES:
                for mode in backend.BACKENDS:
                    trials = [c["trial"] for c in cells if c["scenario"] == case and c["backend"] == mode]
                    count = n if case in ("kill", "multi", "multi-scoped", "planned") else 1
                    self.assertEqual(trials, list(range(1, count + 1)))
        with self.assertRaises(ValueError):
            list(plan("0"))

    def test_no_credit_for_partial_or_unmatched_results(self):
        cell = dict(scenario="power", backend="secret", trial=1)
        row = self.sample(cell)
        validate(row, cell)
        for key, bad in dict(run="43", trial=2, attempt="2", revision="old", image="other", stage="replacement",
                             scenario="kill", backend="pvc", first_ms=0, ready_ms=True, gap_ms=float("nan"),
                             predecessor="given back", rejoined=False, grace_verified=False, verified_exports=0,
                             grace=[GRACE.replace("0 refused", "1 refused")]).items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                validate({**row, key: bad}, cell)
        cell["scenario"] = "multi"
        with self.assertRaises(ValueError):
            validate({**self.sample(cell), "verified_exports": 1}, cell)

    def test_nearest_rank(self):
        self.assertEqual(distribution([]), "-")
        self.assertEqual(distribution([5000, 2000, 1000, 4000, 3000]), "3.00 / 5.00 / 5.00")
        self.assertEqual(distribution(list(range(20000, 0, -1000))), "10.00 / 19.00 / 20.00")

    def test_policy_pairs_are_per_backend(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path)
            for cell in plan("1"):
                folder = root / artifact(cell)
                folder.mkdir()
                row = self.sample(cell)
                if cell["scenario"] == "multi":
                    row["first_ms"] = 71000
                if cell["scenario"] == "multi-scoped" and cell["backend"] == "pvc":
                    row["transport"]["policy"]["after"]["target"] = 0
                (folder / "result.json").write_text(json.dumps(row))
            output, ok = report(root, "1")
            self.assertFalse(ok)
            self.assertIn("| pvc | 120 s default | 0/1 |", output)
            self.assertIn("| secret | 120 s default | 1/1 | 1 | 119 | 1 | 1 |", output)
            self.assertIn("| secret | 5 s scoped | 1/1 | 1 | 4 | 1 | 0 |", output)

    def test_summary_requires_matching_pairs(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path)
            for cell in plan("5"):
                folder = root / artifact(cell)
                folder.mkdir()
                row = self.sample(cell)
                if cell["scenario"] == "kill" and cell["trial"] == 3:
                    row["first_ms"] = 90000
                (folder / "result.json").write_text(json.dumps(row))
            output, ok = report(root, "5")
            self.assertTrue(ok)
            self.assertIn("Verified 46/46", output)
            self.assertIn("| 5 | multi | secret | 0.21 | 0.10 | 1 | 0.70 | 0.90 |", output)
            self.assertIn("1.00 / 90.00 / 90.00", output)
            self.assertFalse(report(root, "1")[1])
            missing = root / "state-1-3-kill-secret/result.json"
            missing.unlink()
            output, ok = report(root, "5")
            self.assertFalse(ok)
            self.assertIn("| kill | pvc | 5/5 | 4 |", output)
            self.assertIn("| kill | secret | 4/5 | 4 |", output)
            self.assertNotIn("1.00 / 90.00 / 90.00", output)
            self.assertIn("secret | missing", output)
            missing.write_text(json.dumps(dict(**identity(), trial=3, scenario="kill", backend="secret", stage="setup")))
            output, ok = report(root, "5")
            self.assertFalse(ok)
            self.assertIn("failed at setup", output)


if __name__ == "__main__":
    unittest.main()
