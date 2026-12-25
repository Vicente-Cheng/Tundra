from pathlib import Path
import unittest
from unittest.mock import Mock

from returning import deny_disks, returned


class ReturnTests(unittest.TestCase):
    def test_both_disks_denied(self):
        for step in ("blockdev-add", "device_add"):
            def reply(stream, name, **args):
                if name == step:
                    raise RuntimeError('Failed to get "write" lock')

            command = Mock(side_effect=reply)
            deny_disks(command, None, Path("/lab"))
            self.assertEqual([call.kwargs["node-name"] for call in command.call_args_list
                              if call.args[1] == "blockdev-add"], ["data", "state"])
            self.assertEqual(sum(call.args[1] == "blockdev-del" for call in command.call_args_list),
                             2 if step == "device_add" else 0)

    def test_unrelated_error_or_partial_success(self):
        denied = RuntimeError('Failed to get "write" lock')
        for failure, reason in (([RuntimeError("missing image")], "missing image"),
                                ([denied, None, None], "unexpectedly acquired state")):
            with self.assertRaisesRegex(RuntimeError, reason):
                deny_disks(Mock(side_effect=failure), None, Path("/lab"))

    def test_return_requires_original_node_and_new_boot(self):
        node = {"metadata": {"uid": "a", "labels": {}},
                "status": {"nodeInfo": {"bootID": "new"}, "conditions": [{"type": "Ready", "status": "True"}]}}
        self.assertTrue(returned(node, "a", "old", "new"))
        self.assertFalse(returned(node, "a", "old", "other"))
        for uid, boot in (("different", "new"), ("a", "old")):
            with self.assertRaises(RuntimeError):
                returned(node, uid, "old", boot)
        node["metadata"]["labels"]["test.tundra.io/disks"] = "active"
        with self.assertRaisesRegex(RuntimeError, "disk label"):
            returned(node, "a", "old", "new")
