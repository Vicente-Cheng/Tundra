"""Run in the disposable CSI node with the E45 socket helpers loaded."""

import json
import subprocess
import sys

expected = json.loads(bytes.fromhex(sys.argv[1]))
local = sys.argv[2]
flows = []
for line in subprocess.check_output(["ss", "-ntH", "state", "established"], text=True).splitlines():
    src, dst = line.split()[-2:]
    if dst not in ("192.168.241.4:2049", "192.168.241.4:4045"):
        continue
    address, port = src.split(":")
    if address != local:
        raise RuntimeError("unexpected source")
    flow = [local, int(port), "192.168.241.4", int(dst.split(":")[1])]
    token = transport.cookie(flow)
    if token is None:
        raise RuntimeError("missing cookie")
    flows.append(flow + [token])
flows.sort(key=lambda f: f[3])
if [f[3] for f in flows] != [2049, 4045]:
    raise RuntimeError("unexpected TCP transports: " + str(flows))
if expected is not None:
    if expected != flows:
        raise RuntimeError("changed transport")
    for flow in flows:
        transport.destroy(flow)
print(json.dumps(flows))
