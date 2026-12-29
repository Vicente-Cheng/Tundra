"""E47. Wait for the read-only kubelet exec path after healing the API partition."""

import json
import re
import subprocess
import time

from fixture import require, wait
from partition import only_backend

# Node and EndpointSlice readiness can precede the k3s tunnel to A.
PROXY_502 = re.compile(
    r"error: unable to upgrade connection: error dialing backend: proxy error from "
    r"127\.0\.0\.1:6443 while dialing 192\.168\.241\.2:10250, code 502: 502 Bad Gateway"
)


def metrics(export, pod):
    result = subprocess.run(
        [*export.k, "exec", "pod/" + pod, "-c", "arcticwolf", "--", "./target/release/arcticwolfctl",
         "--socket", "/tmp/admin.sock", "--json", "metrics"],
        capture_output=True, text=True, timeout=12)
    if result.returncode and not result.stdout and PROXY_502.fullmatch(result.stderr.strip()):
        print("E47 waiting for the k3s exec tunnel to server-a", flush=True)
        return False
    if result.returncode:
        raise RuntimeError(f"exporter metrics exec failed: {result.stderr.strip()}")
    locks = json.loads(result.stdout)["nlm_locks"]
    require((locks["held"], locks["waiters"], locks["frozen"]) == (2, 0, 0),
            f"unexpected lock state after healing: {locks}")
    return True


def after_heal(t, export):
    original = export.binding
    start = time.monotonic()

    def ready():
        pod = t.exporter(export.uid)
        require(pod and pod["metadata"]["uid"] == original.uid
                and pod["spec"]["nodeName"] == "server-a" and not pod["metadata"].get("deletionTimestamp"),
                "original exporter lost during tunnel recovery")
        return metrics(export, pod["metadata"]["name"])

    wait(ready, timeout=90, interval=2)
    require(only_backend(export, original, "server-a"), "backend changed during tunnel recovery")
    print(f"E47 verified metrics on original writer after {time.monotonic() - start:.2f} s", flush=True)
