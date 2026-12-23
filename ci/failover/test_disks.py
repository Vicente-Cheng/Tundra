import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import Mock, patch

import disks


class DiskTests(unittest.TestCase):
    def test_unplug_waits_for_ack_and_matching_event_in_either_order(self):
        ack = {"return": {}}
        deleted = {"event": "DEVICE_DELETED", "data": {"device": "dev-data"}}
        other = {"event": "DEVICE_DELETED", "data": {"device": "dev-state"}}
        for messages in ([ack, other, deleted], [deleted, other, ack]):
            stream = Mock()
            stream.readline.side_effect = map(json.dumps, messages)
            disks.command(stream, "device_del", id="dev-data")
            self.assertEqual(stream.readline.call_count, 3)

    def test_unplug_error_stops_the_transfer(self):
        stream = Mock()
        stream.readline.return_value = '{"error":{"desc":"busy"}}'
        with self.assertRaisesRegex(RuntimeError, "busy"):
            disks.command(stream, "device_del", id="dev-state")

    @patch("disks.subprocess.run")
    def test_only_a_writer_conflict_counts_as_exclusion(self, run):
        probe = subprocess.CompletedProcess([], 1, stderr='Failed to get "write" lock')
        run.return_value = probe
        disks.check_writer(Path("/tmp"), True)
        self.assertEqual(run.call_count, 2)
        with self.assertRaises(subprocess.CalledProcessError):
            disks.check_writer(Path("/tmp"), False)
        for code, message in [(1, "permission denied"), (0, "")]:
            run.return_value = subprocess.CompletedProcess([], code, stderr=message)
            with self.assertRaises(RuntimeError):
                disks.check_writer(Path("/tmp"), True)
