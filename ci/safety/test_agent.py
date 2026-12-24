import unittest

from agent import counters
from policy import Binding

TABLE = """
elements = { 10.42.0.7 expires 11s }
iifname "tundrabr0" ip daddr 192.168.241.1 tcp dport 43081 ip saddr @sources ip saddr 10.42.0.7 ct state new counter packets 2 bytes 120 snat to 10.43.0.5
iifname "tundrabr0" ip daddr 192.168.241.1 tcp dport 43081 ct original ip saddr 10.42.0.7 ip saddr 10.43.0.5 tcp flags & (syn | ack) == syn counter packets 3 bytes 180
"""


class AgentTest(unittest.TestCase):
    def test_snapshot(self):
        binding = Binding("uid", "10.42.0.7", "10.43.0.5")
        self.assertEqual(counters(TABLE, [binding], 43081), {"translated0": 2, "delivered0": 3})
        self.assertIsNone(counters(TABLE, [], 43081))
        self.assertIsNone(counters(TABLE, [binding], 43082))
        self.assertIsNone(counters(TABLE.replace(" expires ", " expired "), [binding], 43081))
        self.assertIsNone(counters(TABLE * 2, [binding], 43081))
        self.assertIsNone(counters(TABLE.replace("10.43.0.5", "10.43.0.50"), [binding], 43081))
