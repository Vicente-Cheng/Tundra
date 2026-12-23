import sys
import unittest
from pathlib import Path
from unittest.mock import patch

import guest
from transport import scoped_timeout

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "examples" / "conntrack"))
import nfs_timeout as policy


class PolicyTest(unittest.TestCase):
    service = "10.43.1.7"

    def test_match_precedes_dnat(self):
        batch = policy.rules(self.service)
        self.assertIn("create table ip tundra_nfs_0a2b0107", batch)
        self.assertIn("hook output priority -150", batch)
        self.assertIn("ip daddr 10.43.1.7 tcp dport 2049 ct state new", batch)
        self.assertIn("policy = { syn_sent: 5 }", batch)
        self.assertNotIn("flush", batch)

    def test_rejects_invalid_addresses(self):
        for value in ("::1", "0.0.0.0", "127.0.0.1", "10.43.1.7/24", "10.43.1.7; flush ruleset"):
            with self.assertRaises(ValueError):
                policy.rules(value)

    @patch.object(policy, "nft")
    def test_collision(self, nft):
        nft.side_effect = ["table ip tundra_nfs_0a2b0107", "table ip tundra_nfs_0a2b0107 {}"]
        with self.assertRaisesRegex(RuntimeError, "unrelated"):
            policy.configure(self.service, False)
        self.assertEqual(nft.call_count, 2)

    @patch.object(policy, "nft")
    def test_remove_only_our_table(self, nft):
        nft.side_effect = ["table ip tundra_nfs_0a2b0107", policy.rules(self.service), "", ""]
        self.assertIsNone(policy.configure(self.service, False))
        nft.assert_any_call("delete", "table", "ip", "tundra_nfs_0a2b0107")

    def test_counter_and_global_default(self):
        route = {"nft_before": -1, "control": {"syn_sent_s": 120, "nft_packets": -1}}
        self.assertEqual(scoped_timeout(route), 120)
        route["nft_before"] = 2
        route["control"]["nft_packets"] = guest.packets("counter packets 3 bytes 180")
        self.assertEqual(scoped_timeout(route), 5)
        route["nft_before"] = 3
        with self.assertRaisesRegex(ValueError, "no new NFS match"):
            scoped_timeout(route)
        route["control"]["syn_sent_s"] = 5
        with self.assertRaisesRegex(ValueError, "guest-wide"):
            scoped_timeout(route)
