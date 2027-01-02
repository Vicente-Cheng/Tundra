"""Require evidence for both kernel clients, even if the totals look right."""

import re
import sys

HOLDER = "192.168.241.1"
PEER = "192.168.241.3"


def check_clients(logs, event):
    contacts = re.findall(r'NLM client ([0-9.]+) "([^"]+)": ' + re.escape(event), logs)
    print(f"NLM {event}: {contacts}", flush=True)
    if (len(contacts) != 2 or (PEER, "server-b") not in contacts
            or not any(ip == HOLDER and name != "server-b" for ip, name in contacts)):
        raise RuntimeError(f"expected distinct holder {HOLDER} and peer {PEER} for {event}")


if __name__ == "__main__":
    check_clients(sys.stdin.read(), "recorded,")
