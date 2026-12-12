import io
import unittest
from contextlib import redirect_stderr

from kubernetes_matrix import matrix


class MatrixTest(unittest.TestCase):
    image = "kindest/node:v1.37.0@sha256:" + "a" * 64

    def setUp(self):
        self.channels = {"data": [
            {"id": f"v1.{minor}", "latest": f"v1.{minor}.2+k3s1"}
            for minor in range(35, 39)
        ]}

    def test_rolls_forward_only_after_upstream_release(self):
        for n in (37, 38):
            jobs = matrix(f"v1.{n}.4", self.channels, self.image)["include"]
            self.assertEqual(jobs[:-1], [
                {"cluster": "k3s", "version": f"v1.{minor}.2+k3s1", "envtest": f"1.{minor}.0"}
                for minor in (n, n - 1, n - 2)
            ])
            self.assertEqual(jobs[-1], {"cluster": "kind", "version": "v1.37.0"})

    def test_waits_one_minor_for_k3s_with_warning(self):
        with redirect_stderr(io.StringIO()) as warnings:
            jobs = matrix("v1.39.0", self.channels, self.image)
        self.assertIn("::warning::", warnings.getvalue())
        self.assertEqual(jobs, matrix("v1.38.0", self.channels, self.image))

    def test_rejects_missing_or_mismatched_channel_and_prerelease(self):
        for value in (None, "v1.35.2+k3s1", "v1.36.3-rc1+k3s1"):
            self.channels["data"][1]["latest"] = value
            with self.assertRaises(ValueError):
                matrix("v1.37.4", self.channels, self.image)
