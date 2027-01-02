import os
from pathlib import Path
import select
import signal
import tempfile
import unittest
from unittest.mock import call, patch

import power_loss


class GuestIdentityTests(unittest.TestCase):
    def test_rejects_stale_pid_and_wrong_worker(self):
        with tempfile.TemporaryDirectory() as path:
            proc = Path(path)
            guest = proc / "server-a"
            exe = proc / "qemu-system-x86_64"
            exe.touch()
            (proc / "exe").symlink_to(exe)
            args = f"qemu-system-x86_64\0unix:{guest}/qmp,server=on,wait=off\0file={guest}/root.img,format=qcow2,if=virtio"
            (proc / "cmdline").write_text(args)
            power_loss.verify_guest(proc, guest)
            with self.assertRaises(RuntimeError):
                power_loss.verify_guest(proc, proc / "server-b")
            (proc / "cmdline").write_text("unrelated")
            with self.assertRaises(RuntimeError):
                power_loss.verify_guest(proc, guest)


class PowerLossTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name)
        guest = self.work / "server-a"
        guest.mkdir()
        (guest / "pid").write_text("123")
        self.enterContext(patch.dict(os.environ, RUNNER_ENVIRONMENT="github-hosted", TUNDRA_LAB=temp.name))
        self.enterContext(patch("power_loss.os.pidfd_open", return_value=42))
        self.enterContext(patch("power_loss.os.close"))
        self.signal = self.enterContext(patch("power_loss.signal.pidfd_send_signal"))
        self.verify = self.enterContext(patch("power_loss.verify_guest"))
        self.writer = self.enterContext(patch("power_loss.check_writer"))
        self.poll = self.enterContext(patch("power_loss.select.poll")).return_value
        self.poll.poll.return_value = [(42, select.POLLIN)]

    def test_vm_exit_and_both_writer_checks_required(self):
        start, exited, fenced = power_loss.cut_power()
        self.verify.assert_called_once_with(Path("/proc/123"), self.work / "server-a")
        self.signal.assert_called_once_with(42, signal.SIGKILL)
        self.assertEqual(self.writer.call_args_list, [call(self.work, True), call(self.work, False)])
        self.assertLessEqual(start, exited)
        self.assertLessEqual(exited, fenced)

    def test_invalid_guest_cannot_be_signaled(self):
        self.verify.side_effect = RuntimeError("wrong process")
        with self.assertRaisesRegex(RuntimeError, "wrong process"):
            power_loss.cut_power()
        self.signal.assert_not_called()

    def test_unconfirmed_exit_never_probes_released_images(self):
        self.poll.poll.return_value = []
        with self.assertRaises(TimeoutError):
            power_loss.cut_power()
        self.writer.assert_called_once_with(self.work, True)

    def test_writer_conflict_after_exit_stops_transfer(self):
        self.writer.side_effect = [None, RuntimeError("disk busy")]
        with self.assertRaisesRegex(RuntimeError, "disk busy"):
            power_loss.cut_power()
