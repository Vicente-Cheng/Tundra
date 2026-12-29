import base64
import os
import unittest
from unittest.mock import patch

import backend
from summary import validate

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

    @patch.dict(os.environ, GITHUB_SHA="revision", GITHUB_RUN_ATTEMPT="1", TUNDRA_EXPORTER_IMAGE=IMAGE)
    def test_no_credit_for_partial_or_unmatched_results(self):
        row = dict(backend="secret", scenario="power", image=IMAGE, revision="revision", attempt="1",
                   predecessor="held", stage="complete", ready_ms=10, first_ms=11, gap_ms=9,
                   grace_ms=25, rejoined=True)
        validate(row, "power", "secret")
        for key, bad in dict(attempt="2", revision="old", image="other", stage="replacement", first_ms=0,
                             gap_ms=float("nan"), predecessor="given back", rejoined=False).items():
            with self.assertRaises(ValueError):
                validate({**row, key: bad}, "power", "secret")


if __name__ == "__main__":
    unittest.main()
