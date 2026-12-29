import copy
import unittest
from unittest.mock import patch

import controller_ha as ha


class ControllerHATests(unittest.TestCase):
    @patch.dict(ha.os.environ, TUNDRA_EXPORTER_IMAGE="image")
    def test_writer_is_single_run_and_b_starts_gated(self):
        source = ha.writer("uid", ha.PRIMARY, "server-a", "a")
        standby = ha.writer("uid", ha.POD, "server-b", "b")
        self.assertEqual(source["metadata"]["labels"], {ha.LABEL: "uid"})
        self.assertNotIn("labels", standby["metadata"])
        self.assertEqual(standby["spec"]["schedulingGates"], [{"name": ha.GATE}])
        for pod in (source, standby):
            self.assertEqual(pod["spec"]["restartPolicy"], "Never")
            self.assertFalse(pod["spec"]["automountServiceAccountToken"])
            self.assertEqual(pod["spec"]["volumes"][2]["configMap"]["name"], "nfs-uid")

    def test_pins_and_reset_reservation_survive_one_manager_write(self):
        before = {"Version": {"OperationID": "transfer", "Term": 2, "Revision": 4},
                  "Transfer": {"Phase": "AwaitResets", "Operation": {}, "Deadline": "original",
                               "PlanDigest": "clients", "SpecDigest": "image", "Reason": ""},
                  "ResetsReserved": True, "Intent": ""}
        after = copy.deepcopy(before)
        after["Version"]["Revision"] += 1
        after["Transfer"]["Phase"] = "AwaitStart"
        after["Intent"] = "RequestStandardStart"
        ha.validate_decision(before, after, "AwaitStart", "RequestStandardStart")
        for section, key, value in (("Version", "Term", 3), ("Version", "Revision", 4),
                                    ("Transfer", "Deadline", "extended"), ("Transfer", "PlanDigest", "other"),
                                    (None, "ResetsReserved", False), (None, "Intent", "RequestResets")):
            with self.subTest(key=key), self.assertRaises(RuntimeError):
                changed = copy.deepcopy(after)
                (changed[section] if section else changed)[key] = value
                ha.validate_decision(before, changed, "AwaitStart", "RequestStandardStart")

    @patch("controller_ha.system_get")
    def test_lease_must_belong_to_the_sole_live_manager(self, get):
        pod = {"metadata": {"name": "manager", "uid": "new"},
               "spec": {"nodeName": "client-c", "containers": [{"args": ["--standard-ha-namespace=tundra-system"]}]}}
        for holder, pods in (("old_id", [pod]), ("manager_id", [pod, pod]), ("manager_id", [pod])):
            get.side_effect = [{"spec": {"holderIdentity": holder}}, {"items": pods}]
            self.assertEqual(ha.leader(), ("new", "manager_id") if holder == "manager_id" and len(pods) == 1 else None)

    @patch.dict(ha.os.environ, TUNDRA_MANAGER_MODE="steady")
    @patch("controller_ha.run")
    @patch("controller_ha.call")
    @patch("controller_ha.leader")
    def test_steady_manager_keeps_the_same_reservation_and_term(self, leader, call, run):
        lab = ha.ControllerLab()
        self.assertEqual(lab.experiment, "E54")
        lab.manager = leader.return_value = ("manager", "holder")
        saved = {"Version": {"Term": 1, "Revision": 3}, "ResetsReserved": True,
                 "Transfer": {"Phase": "AwaitResets"}}
        call.return_value = saved
        with patch.object(lab, "confirm"):
            self.assertEqual(lab.resume(saved, self.fail), saved["Version"])
            self.assertEqual(lab.checkpoint, saved)
            call.assert_called_once_with("checkpoint", {})
            run.assert_not_called()
            leader.return_value = ("replacement", "other")
            with self.assertRaises(RuntimeError):
                lab.resume(saved, self.fail)
