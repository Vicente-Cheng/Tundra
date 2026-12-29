import subprocess
import unittest
from unittest.mock import Mock, patch

import exec_ready

ERROR = ("error: unable to upgrade connection: error dialing backend: proxy error from "
         "127.0.0.1:6443 while dialing 192.168.241.2:10250, code 502: 502 Bad Gateway\n")
OK = '{"nlm_locks":{"held":2,"waiters":0,"frozen":0}}'


class ExecReadyTests(unittest.TestCase):
    def setUp(self):
        self.export = Mock(k=["kubectl", "-n", "tundra-lab"])
        self.export.binding.uid = "original"
        self.t = Mock()
        self.t.exporter.return_value = {"metadata": {"uid": "original", "name": "primary"},
                                        "spec": {"nodeName": "server-a"}}
        self.command = self.enterContext(patch("exec_ready.subprocess.run"))
        self.backend = self.enterContext(patch("exec_ready.only_backend", return_value=True))
        self.sleep = self.enterContext(patch("fixture.time.sleep"))

    def check(self):
        exec_ready.after_heal(self.t, self.export)

    def test_proxy_recovers(self):
        self.command.side_effect = [Mock(returncode=1, stdout="", stderr=ERROR), Mock(returncode=0, stdout=OK)]
        self.check()
        self.sleep.assert_called_once_with(2)
        self.backend.assert_called_once_with(self.export, self.export.binding, "server-a")
        self.assertEqual(self.command.call_count, 2)
        self.assertIn("pod/primary", self.command.call_args.args[0])

    def test_bounded_wait(self):
        self.command.return_value = Mock(returncode=1, stdout="", stderr=ERROR)
        with patch("fixture.time.monotonic", side_effect=[0, 0, 1, 91]), self.assertRaises(TimeoutError):
            self.check()
        self.command.assert_called_once()

    def test_other_failures_are_terminal(self):
        for message in ("permission denied", ERROR.replace("241.2", "241.3"), ERROR + "other error"):
            self.command.return_value = Mock(returncode=1, stdout="", stderr=message)
            with self.subTest(message=message), self.assertRaisesRegex(RuntimeError, "metrics exec failed"):
                self.check()
        for data in ("bad JSON", OK.replace(":2", ":0"), OK.replace("frozen\":0", "frozen\":1")):
            self.command.return_value = Mock(returncode=0, stdout=data)
            with self.assertRaises((ValueError, RuntimeError)):
                self.check()
        self.command.side_effect = subprocess.TimeoutExpired("exec", 12)
        with self.assertRaises(subprocess.TimeoutExpired):
            self.check()
        self.sleep.assert_not_called()

    def test_changed_backend(self):
        self.command.return_value = Mock(returncode=0, stdout=OK)
        self.backend.return_value = False
        with self.assertRaisesRegex(RuntimeError, "backend changed"):
            self.check()
        self.t.exporter.return_value["metadata"]["uid"] = "other"
        with self.assertRaisesRegex(RuntimeError, "exporter lost"):
            self.check()
        self.command.assert_called_once()
