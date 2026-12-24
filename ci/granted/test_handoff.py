import errno
import io
import sys
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "nlm"))
from client import LOCK_EX, LOCK_NB, LOCK_UN, drive
from handoff import check_result, state


def counters(**values):
    counts = dict.fromkeys(("offers", "granted", "denied", "not_reached", "no_reply", "not_sent",
                            "not_told", "grace_period", "other_status", "rejected", "taken_before_told"), 0)
    return counts | values


class HandoffTests(unittest.TestCase):
    def test_blocking_call_is_not_retried(self):
        lock = Mock(side_effect=[BlockingIOError(errno.EAGAIN, "busy"), None, None])
        with redirect_stdout(io.StringIO()) as stream:
            drive(None, lock, ["busy", "wait", "release"])
        self.assertEqual(stream.getvalue(), "busy\nwait\nrelease\n")
        self.assertEqual([call.args[1] for call in lock.call_args_list], [LOCK_EX | LOCK_NB, LOCK_EX, LOCK_UN])

    def test_busy_requires_real_exclusion(self):
        with self.assertRaises(RuntimeError):
            drive(None, Mock(), ["busy"])
        with self.assertRaises(OSError):
            drive(None, Mock(side_effect=OSError(errno.ENOLCK, "no locks")), ["busy"])

    def test_success_requires_acknowledgement(self):
        check_result(True, counters(offers=1, granted=1), 0.1)
        for delta in (counters(), counters(offers=1, denied=1), counters(offers=1, granted=1, no_reply=1)):
            with self.assertRaises(RuntimeError):
                check_result(True, delta, 0.1)
        with self.assertRaises(RuntimeError):
            check_result(True, counters(offers=1, granted=1), 5.1)

    def test_polling_control(self):
        check_result(False, counters(), 30)
        with self.assertRaises(RuntimeError):
            check_result(False, counters(offers=1), 30)

    @patch("handoff.metrics")
    def test_require_server_queue(self, metrics):
        metrics.side_effect = [{"nlm_locks": {"held": 1, "waiters": n}, "nlm_grants": counters()}
                               for n in (0, 1)]
        with redirect_stdout(io.StringIO()):
            self.assertEqual(state([], 1, 1), counters())
        self.assertEqual(metrics.call_count, 2)
