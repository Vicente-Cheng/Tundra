import os
import unittest
from unittest.mock import Mock, call, patch

import reset_control as control

LOCKS = """/data/flock
pos:    12
lock:   1: FLOCK  ADVISORY  WRITE 1 00:a0:14 0 EOF
/data/fcntl
lock:   1: POSIX  ADVISORY  WRITE 1 00:a0:15 0 EOF"""


class ResetControlTests(unittest.TestCase):
    def setUp(self):
        self.t = Mock(GRACE="grace ended:")
        self.export = Mock(ns=control.LAB, driver=None)
        self.other = Mock(ns=control.OTHER)
        self.mark = Mock()
        self.remote = self.enterContext(patch("fenced.remote"))
        self.reset = self.enterContext(patch("fenced.fence_and_reset", return_value=(1, 2)))

    def test_requires_both_full_local_write_locks(self):
        self.t.k.return_value = LOCKS
        control.local_locks(self.t)
        for bad in (LOCKS.split("/data/fcntl")[0], LOCKS.replace("FLOCK", "POSIX"),
                    LOCKS.replace("WRITE", "READ"), LOCKS.replace("0 EOF", "1 EOF"),
                    LOCKS.replace("lock:", "other:")):
            self.t.k.return_value = bad
            with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                control.local_locks(self.t)

    def test_loss_only_inspects_both_clients(self):
        plans = {"client-c": "first", "server-b": "second"}
        source = ("old", "pins", "pair", plans, "node")
        self.remote.side_effect = ["first", "second", "first", "changed"]
        with patch("fenced.inspect_source", return_value=source), patch("fenced.guard") as guard, \
                patch("fenced.release_source", return_value=(1, 2)):
            args = (self.t, self.export, self.other, "loss", self.mark)
            self.assertEqual(control.start(*args), 1)
            self.assertEqual(self.remote.call_args_list, [call(self.t, node, read="pair") for node in plans])
            guard.assert_called_once_with(self.t, self.export, "pins")
            with self.assertRaisesRegex(RuntimeError, "server-b changed"):
                control.start(*args)
        self.reset.assert_not_called()

    def test_only_nfs_may_be_reset(self):
        args = (self.t, self.export, self.other)
        self.assertEqual(control.start(*args, "nfs", self.mark), 1)
        with self.assertRaises(RuntimeError):
            control.start(*args, "nlm", self.mark)
        self.reset.assert_called_once_with(*args, "nfs", self.mark)

    def prepare(self):
        self.enterContext(patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted", SCENARIO="nfs"))
        self.t.k.return_value = self.t.GRACE + " " + control.ordinary.INCOMPLETE
        self.t.identity.return_value = "pins"
        new = {"metadata": {"name": "pod", "uid": self.export.binding.uid}}
        self.enterContext(patch("fenced.attach", return_value=(3, new)))
        self.enterContext(patch("reset_control.only_backend", return_value=True))
        self.locks = self.enterContext(patch("ordinary.check_locks"))
        self.local = self.enterContext(patch("reset_control.local_locks"))
        self.conflict = self.enterContext(patch("ordinary.conflicting_locks"))
        return (self.t, self.export, self.other, "pins", "nfs")

    def test_requires_evidence_around_conflict(self):
        control.exercise(*self.prepare())
        self.assertEqual(self.local.call_count, 3)
        self.assertEqual(self.locks.call_args_list, [call(self.t, self.export.server, False, 2),
                                                     call(self.t, "pod", False, 0)])
        self.conflict.assert_called_once_with(self.t, self.export.binding.pod, self.export.address)

    def test_partial_reclaim_and_probe_error_fail(self):
        args = self.prepare()
        line = self.t.k.return_value
        self.t.k.return_value = line.replace("0 reclaim", "1 reclaim")
        with self.assertRaisesRegex(RuntimeError, "grace result"):
            control.exercise(*args)
        self.conflict.assert_not_called()
        self.t.k.return_value = line
        self.conflict.side_effect = TimeoutError
        with self.assertRaises(TimeoutError):
            control.exercise(*args)

    def test_reject_changed_mount_or_control(self):
        args = self.prepare()
        self.t.identity.side_effect = ["pins", "other", "pins", "pins"]
        with self.assertRaisesRegex(RuntimeError, "clients changed"):
            control.exercise(*args)
        self.remote.side_effect = ["same", "other"]
        with self.assertRaisesRegex(RuntimeError, "control sockets changed"):
            control.exercise(*args)

    def test_guard_before_any_reset(self):
        args = self.prepare()
        self.export.driver = Mock()
        with self.assertRaises(RuntimeError):
            control.exercise(*args)
        self.reset.assert_not_called()
