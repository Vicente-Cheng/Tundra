"""E44/E45 negative controls. Prove lost exclusion when NLM is left connected to A."""

import os
import re
import time

import fenced
from fixture import LAB, OTHER, require, wait
import ordinary
from partition import only_backend

CASES = {"loss": "E44", "nfs": "E45"}


def local_locks(t):
    # fdinfo is local to C and does not need the stalled NFS transport.
    output = t.k("exec", "holder", "--", "sh", "-ec", """
        test -e /tmp/held && test ! -e /tmp/release && test ! -e /tmp/released || exit 1
        for fd in /proc/1/fd/*; do
            case "$(readlink "$fd")" in
                /data/flock|/data/fcntl)
                    readlink "$fd"
                    cat "/proc/1/fdinfo/${fd##*/}"
                    ;;
            esac
        done
    """, timeout=10)
    records = re.split(r"^/data/(flock|fcntl)$", output, flags=re.MULTILINE)
    require(len(records) == 5 and set(records[1::2]) == {"flock", "fcntl"}, "missing original descriptors")
    for name, record in zip(records[1::2], records[2::2]):
        kind = "FLOCK" if name == "flock" else "POSIX"
        require(re.search(rf"^lock:\s+\d+: {kind}\s+ADVISORY\s+WRITE\s+1 \S+ 0 EOF$", record, re.MULTILINE),
                f"holder lost its local {name} lock")
    print("Original holder still has both local write locks and no release signal", flush=True)


def start(t, export, control, scenario, mark):
    if scenario == "nfs":
        # This path checks both socket cookies and resets TCP 2049 only.
        return fenced.fence_and_reset(t, export, control, "nfs", mark)[0]
    require(scenario == "loss", "unexpected reset control")
    old, pins, pair, plans, uid = fenced.inspect_source(t, export)
    began, _ = fenced.release_source(t, export, old, pins, uid, mark)
    for node in fenced.CLIENTS:
        require(fenced.remote(t, node, read=pair) == plans[node], f"{node} changed before attachment")
    fenced.guard(t, export, pins)
    return began


def exercise(t, export, control, original, scenario):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and scenario in CASES
            and os.environ.get("SCENARIO") == scenario and export.ns == LAB and control.ns == OTHER
            and not export.driver, "requires the disposable ordinary exporter lab")
    label = CASES[scenario]

    def mark(event, began, stamp=None):
        print(f"{label} {event} at {((stamp or time.monotonic_ns()) - began) / 1e6:.1f} ms", flush=True)

    other = (control.address, control.binding.pod)
    untouched = fenced.remote(t, "client-c", read=other)
    ordinary.check_locks(t, export.server, False, 2)
    local_locks(t)
    began = start(t, export, control, scenario, mark)
    _, new = fenced.attach(t, export, began, mark)
    export.refresh("server-b")
    target = export.binding
    require(target.uid == new["metadata"]["uid"], "successor changed")
    pod = new["metadata"]["name"]
    wait(lambda: only_backend(export, target, "server-b"))
    wait(lambda: ordinary.incomplete(t, t.k("logs", pod, "-c", "arcticwolf")))
    print(label, t.GRACE, ordinary.INCOMPLETE, flush=True)
    export.ready()
    ordinary.check_locks(t, pod, False, 0)
    require(t.identity(export.uid) == original, "client, storage or Service changed")
    local_locks(t)
    ordinary.conflicting_locks(t, target.pod, export.address)
    local_locks(t)
    require(only_backend(export, target, "server-b") and t.identity(export.uid) == original,
            "backend or clients changed during the probe")
    require(fenced.remote(t, "client-c", read=other) == untouched, "control sockets changed")
