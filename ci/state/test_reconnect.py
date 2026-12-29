import unittest

from reconnect import analyze, endpoints, mappings, packets, write_stats


def example():
    old, new = ["old", "10.42.1.3"], ["new", "10.42.1.5"]
    client = "192.168.241.1"

    def flow(state, pod):
        return [[state, 877, pod, client, 32001]]

    return dict(start_ns=1_000_000_000, offset_ns=100_000_000_000, old=old, new=new,
                service="10.43.0.9", syn_sent_s=120, fsync_ms=907, control_gap_ms=210,
                write=dict(ops=2, extra=0, timeouts=0, queue_ms=900, rtt_ms=3),
                routes=[[0, [old]], [1_020_000_000, []], [1_210_000_000, [new]]],
                flows=[[0, flow("ESTABLISHED", old[1])], [1_100_000_000, flow("SYN_SENT", old[1])],
                       [1_905_000_000, flow("ESTABLISHED", new[1])]],
                syn=[[1_100_000_000, old[1], client, 32001], [1_700_000_000, old[1], client, 32001],
                     [1_900_000_000, new[1], client, 32001]])


class ReconnectTests(unittest.TestCase):
    def test_match_translated_tuple(self):
        row = ("tcp 6 117 SYN_SENT src=10.42.0.1 dst=10.43.0.9 sport=877 dport=2049 "
               "[UNREPLIED] src=10.42.1.3 dst=192.168.241.1 sport=2049 dport=32001")
        rows = [row, row.replace("877", "37777"), row.replace(".0.9", ".0.8"), row.replace("2049", "4045")]
        trace = example()
        pending = {}
        self.assertEqual(mappings("\n".join(rows), trace["service"], pending), trace["flows"][1][1])
        self.assertEqual(pending, {"10.42.1.3": 117})
        line = "101.700000 IP 192.168.241.1.32001 > 10.42.1.3.2049: Flags [S], seq 1"
        lines = [line, line.replace("[S]", "[S.]"), line.replace("32001", "877"),
                 line.replace("241.1", "241.3"), line.replace("1.3.2049", "1.6.2049")]
        self.assertEqual(packets(lines, trace), trace["syn"][1:2])

    def test_ready_routes(self):
        endpoint = dict(conditions=dict(ready=True), addresses=["10.42.1.3"], targetRef=dict(uid="uid"))
        self.assertEqual(endpoints([dict(endpoints=[endpoint, {**endpoint, "conditions": {"ready": False}}]),
                                    dict(endpoints=None)]), [["uid", "10.42.1.3"]])

    def test_timing(self):
        trace = example()
        trace["syn"].append([2_500_000_000, trace["old"][1], "192.168.241.1", 32001])
        self.assertEqual(analyze(trace, 1000), dict(endpoint_ms=210, connected_ms=905, new_syn_ms=900,
                                                    old_pending_ms=100, late_syn=1, last_old_ms=700))
        trace["syn"] = trace["syn"][2:]
        trace["flows"].pop(1)
        self.assertEqual(analyze(trace, 1000)["late_syn"], 0)
        self.assertIsNone(analyze(trace, 1000)["old_pending_ms"])

    def test_reject_unattributed_recovery(self):
        trace = example()
        for key, value in dict(new=["new", trace["old"][1]], routes=trace["routes"][:1],
                               flows=trace["flows"][1:], syn=[]).items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                analyze({**trace, key: value}, 1000)
        with self.assertRaises(ValueError):
            analyze(trace, 800)
        trace["syn"][-1][-1] += 1
        with self.assertRaises(ValueError):
            analyze(trace, 1000)

    def test_write_deltas(self):
        a = dict(mountstats=["WRITE: 1 1 0 102 55 0 1 1 0"])
        b = dict(mountstats=["WRITE: 3 4 1 202 99 300 12 312 0"])
        self.assertEqual(write_stats(a, b), dict(ops=2, extra=1, timeouts=1, queue_ms=300, rtt_ms=11))
        for bad in (dict(mountstats=[]), a):
            with self.assertRaises(ValueError):
                write_stats(b, bad)
