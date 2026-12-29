"""E55. A writer-local probe renews one pre-created Lease every three seconds."""

from datetime import datetime, timezone
import json
from pathlib import Path
import socket
import ssl
import sys
import time
from urllib.request import Request, urlopen


def renew(name, lease_uid, pod_uid, address):
    credentials = Path("/var/run/secrets/kubernetes.io/serviceaccount")
    context = ssl.create_default_context(cafile=str(credentials / "ca.crt"))
    url = "https://192.168.241.1:6443/apis/coordination.k8s.io/v1/namespaces/tundra-system/leases/" + name
    while True:
        began = time.monotonic()
        try:
            for port in (2049, 4045):
                with socket.create_connection((address, port), timeout=1):
                    pass
            patch = [{"op": "test", "path": "/metadata/uid", "value": lease_uid},
                     {"op": "test", "path": "/spec/holderIdentity", "value": pod_uid},
                     {"op": "add", "path": "/spec/renewTime", "value": datetime.now(timezone.utc).isoformat()}]
            headers = {"Content-Type": "application/json-patch+json",
                       "Authorization": "Bearer " + (credentials / "token").read_text().strip()}
            request = Request(url, data=json.dumps(patch).encode(), headers=headers, method="PATCH")
            with urlopen(request, context=context, timeout=2) as response:
                response.read()
        except OSError as err:
            print("Heartbeat unavailable", err, flush=True)
        time.sleep(max(0, 3 - (time.monotonic() - began)))


if __name__ == "__main__":
    renew(*sys.argv[1:])
