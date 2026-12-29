import os
import unittest
from unittest.mock import call, patch

import mitigation
from test_reconnect import example


def state(target=None):
    return dict(target=target, default=120, control=None)


def evidence(scoped):
    return dict(target="10.43.0.9", control="10.43.0.10", initial=state(), final=state(),
                before=state(0 if scoped else None), after=state(4 if scoped else None))


@patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted")
class MitigationTests(unittest.TestCase):
    @patch("mitigation.policy")
    @patch("mitigation.snapshot")
    def test_scope_and_cleanup(self, snapshot, policy):
        for case in mitigation.CASES:
            scoped = case == "multi-scoped"
            record = evidence(scoped)
            snapshot.side_effect = [record[k] for k in ("initial", "before", "after", "final")]
            trace = example()
            trace["pending_s"] = {trace["old"][1]: 4 if scoped else 119}
            with mitigation.compare(case, record["target"], record["control"], trace):
                pass
            self.assertEqual(trace["policy"], record)
            mitigation.verify(case, trace)
            expected = [call("install", record["target"]), call("remove", record["target"])] if scoped else []
            self.assertEqual(policy.call_args_list, expected)
            policy.reset_mock()

    @patch("mitigation.policy")
    @patch("mitigation.snapshot")
    def test_cleanup_after_failure(self, snapshot, policy):
        snapshot.side_effect = [state(), state(0), state()]
        with self.assertRaisesRegex(RuntimeError, "replacement failed"):
            with mitigation.compare("multi-scoped", "10.43.0.9", "10.43.0.10", {}):
                raise RuntimeError("replacement failed")
        self.assertEqual(policy.call_args_list, [call("install", "10.43.0.9"), call("remove", "10.43.0.9")])

    @patch("mitigation.policy")
    @patch("mitigation.snapshot", return_value=state(4))
    def test_refuse_existing_table(self, snapshot, policy):
        with self.assertRaises(RuntimeError):
            with mitigation.compare("multi-scoped", "10.43.0.9", "10.43.0.10", {}):
                self.fail("used an existing table")
        policy.assert_not_called()

    def test_missing_or_wrong_policy(self):
        trace = dict(**example(), policy=evidence(True), pending_s={})
        mitigation.verify("multi-scoped", trace)  # A fast recovery may miss the polling window.
        with self.assertRaises(ValueError):
            mitigation.verify("multi", trace)
        for key, bad in dict(control=trace["service"], target="10.43.0.8", before=state(4),
                             after=state(True), initial=state(0), final=state(1)).items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                mitigation.verify("multi-scoped", {**trace, "policy": {**trace["policy"], key: bad}})
        for key, bad in dict(control_gap_ms=float("nan"), syn_sent_s=5, pending_s={"10.42.1.3": 119}).items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                mitigation.verify("multi-scoped", {**trace, key: bad})
        for key, bad in (("control", 1), ("default", 5)):
            record = evidence(True)
            record["after"][key] = bad
            with self.assertRaises(ValueError):
                mitigation.verify("multi-scoped", {**trace, "policy": record})
