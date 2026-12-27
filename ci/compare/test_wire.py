import struct
import unittest

import wire


def lock(client, xid, reclaim, result):
    def packet(src, dst, message):
        payload = struct.pack(">I", 0x80000000 + len(message)) + message
        return f"{src}\t{dst}\t{xid}\t1\t{payload.hex()}\n"

    # RPC credentials, verifier and lock cookie are empty in this fixture.
    number = 1 if xid in (1, 3, 4, 6) else 2
    call = struct.pack(">6I", xid, 0, 2, 100021, 4, 2) + bytes(32)
    call += struct.pack(">II", 4, number) + bytes(24) + struct.pack(">II", int(reclaim), 0)
    reply = struct.pack(">8I", xid, 1, 0, 0, 0, 0, 0, result)
    return packet(client, wire.VIP, call) + packet(wire.VIP, client, reply)


class WireTests(unittest.TestCase):
    def setUp(self):
        self.first = lock(wire.HOLDER, 1, True, 0)
        self.grace = lock(wire.PEER, 3, False, 4)
        self.busy = lock(wire.PEER, 4, False, 1) + lock(wire.PEER, 5, False, 1)
        self.free = lock(wire.PEER, 6, False, 0) + lock(wire.PEER, 7, False, 0)
        self.reclaims = self.first + lock(wire.HOLDER, 2, True, 0)

    def test_recovery(self):
        self.assertEqual(wire.verify(self.reclaims + self.grace + self.busy + self.free, False), 2)

    def test_missing_or_late_grace(self):
        for rows in ("", self.reclaims + self.busy + self.grace):
            with self.assertRaisesRegex(RuntimeError, "GRACE"):
                wire.verify(rows, False)

    def test_no_double_count_or_refusal(self):
        for second in (self.first, lock(wire.HOLDER, 2, True, 4)):
            with self.assertRaisesRegex(RuntimeError, "reclaims"):
                wire.verify(self.first + second + self.grace + self.busy + self.free, False)

    def test_wrong_peer_or_partial_results(self):
        for replies in (self.busy, lock(wire.PEER, 6, False, 0)):
            with self.assertRaisesRegex(RuntimeError, "peer"):
                wire.verify(self.grace + replies, True)

    def test_delayed_is_a_separate_control(self):
        self.assertEqual(wire.verify(self.grace + self.free, True), 0)
        with self.assertRaisesRegex(RuntimeError, "reclaims"):
            wire.verify(self.first + self.grace + self.free, True)
