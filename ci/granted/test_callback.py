import unittest
from unittest.mock import patch

import callback


class CallbackTests(unittest.TestCase):
    args = ("10.42.1.4", "10.43.1.2", "37123")

    def test_only_one_translation_on_local_delivery(self):
        script = callback.rules(*self.args)
        self.assertIn("type nat hook input priority 100", script)
        self.assertIn("type filter hook input priority 110", script)
        changes = [line for line in script.splitlines() if "snat to" in line]
        self.assertEqual(changes, [
            'add rule ip tundra_e42_callback callback iifname "private0" ip saddr 10.42.1.4 '
            'ip daddr 192.168.241.3 tcp dport 37123 ct state new counter name translated snat to 10.43.1.2'
        ])

    def test_reject_unexpected_scope(self):
        for index, value in [(0, "10.42.0.0/16"), (0, "192.168.241.3"), (1, "10.42.1.4"),
                             (2, "111"), (2, "65536"), (2, "5000-6000")]:
            args = list(self.args)
            args[index] = value
            with self.assertRaises(ValueError):
                callback.rules(*args)

    def test_require_both_controls_and_one_translation(self):
        good = dict(translated=1, delivered=1, rpcbind=3, other_client=1)
        callback.verify(good)
        for name in good:
            with self.assertRaises(RuntimeError):
                callback.verify(good | {name: 0})
        with self.assertRaises(RuntimeError):
            callback.verify(good | {"translated": 2})

    @patch("callback.nft")
    @patch("callback.os.uname")
    def test_refuse_another_host(self, uname, nft):
        uname.return_value.nodename = "server-a"
        with self.assertRaises(RuntimeError):
            callback.main("install", *self.args)
        nft.assert_not_called()
