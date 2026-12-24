import unittest
from unittest.mock import Mock

from policy import Binding, Policy, rules, verify


class SafetyTests(unittest.TestCase):
    first = Binding("first", "10.42.1.4", "10.43.0.2")
    second = Binding("second", "10.42.1.5", "10.43.0.3")

    def test_scope_and_replacement(self):
        script = rules([self.first, self.second], 32123)
        self.assertEqual(script.count("snat to"), 2)
        self.assertIn('iifname "tundrabr0" ip daddr 192.168.241.1 tcp dport 32123 ip saddr 10.42.1.4', script)
        changed = rules([self.second], 32124, 2)
        self.assertTrue(changed.startswith("flush chain"))
        self.assertNotIn("delete table", changed)
        self.assertIn("ct state invalid return", rules([], 32124, 1))
        for retired in (self.first.pod, self.first.service, "32123"):
            self.assertNotIn(retired, changed)

    def test_ambiguous_owners_are_rejected(self):
        for key in ("uid", "pod", "service"):
            other = Binding(**(vars(self.second) | {key: getattr(self.first, key)}))
            with self.assertRaisesRegex(ValueError, key):
                rules([self.first, other], 32123)

    def test_bounds(self):
        for port in (0, 111, 65536, "3000-4000"):
            with self.assertRaises(ValueError):
                rules([self.first], port)
        with self.assertRaises(ValueError):
            Binding("uid", "10.42.1.0/24", self.first.service)

    def test_failed_update_still_cleans_up_owned_table(self):
        policy = Policy()
        policy.nft = Mock(side_effect=["", RuntimeError("failed"), "", ""])
        policy.apply([self.first], 32123)
        with self.assertRaises(RuntimeError):
            policy.apply([self.second], 32123)
        policy.close()
        self.assertIsNone(policy.previous)
        self.assertEqual(policy.nft.call_count, 4)

    def test_no_cleanup_after_create_collision(self):
        policy = Policy()
        policy.nft = Mock(side_effect=RuntimeError("exists"))
        with self.assertRaises(RuntimeError):
            policy.apply([self.first], 32123)
        policy.close()
        policy.nft.assert_called_once()

    def test_counters_must_match_each_mapping(self):
        counts = dict(translated0=1, delivered0=1, translated1=0, delivered1=0)
        verify(counts, [1, 0])
        for key in counts:
            with self.assertRaises(RuntimeError):
                verify(counts | {key: 1 - counts[key]}, [1, 0])
