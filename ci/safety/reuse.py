"""Exercise real local SNAT and address reuse without relying on CNI allocation order."""

import socket
import subprocess
import sys
from contextlib import contextmanager

from policy import Binding, CLIENT, Policy


@contextmanager
def connection(namespace, port, expected):
    # Both ends exchange bytes. The client must also see a working reverse path.
    script = """
import socket, sys
with socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=10) as s:
    for data in (b'a', b'b'):
        s.sendall(data)
        if s.recv(1) != data:
            raise RuntimeError("bad reply")
"""
    with socket.socket() as listener:
        listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        listener.settimeout(6)
        listener.bind((CLIENT, port))
        listener.listen()
        with subprocess.Popen(["ip", "netns", "exec", namespace, "python3", "-c",
                               script, CLIENT, str(port)]) as proc:
            conn, (peer, _) = listener.accept()
            with conn:
                conn.settimeout(6)
                print(f"Listener {port} saw {peer}, expected {expected}")
                if peer != expected:
                    raise RuntimeError("unexpected callback identity")
                for data in (b"a", b"b"):
                    if conn.recv(1) != data:
                        raise RuntimeError("short transfer")
                    if data == b"b":
                        yield
                    conn.sendall(data)
            if proc.wait(timeout=10):
                raise RuntimeError("return path failed")


def main(namespace):
    policy = Policy(())
    old = Binding("old", "10.42.1.4", "10.43.0.1")
    new = Binding("new", old.pod, "10.43.0.2")
    try:
        policy.apply([old], 39001)
        with connection(namespace, 39001, old.service):
            policy.check(1)
            policy.apply([], 39001)
        # Withdraw and reassign the same source address to a new sender.
        for action in ("del", "add"):
            subprocess.run(["ip", "-n", namespace, "addr", action, old.pod + "/32", "dev", "exporter"],
                           check=True)
        # Linux can discard the device route with its last IPv4 address.
        subprocess.run(["ip", "-n", namespace, "route", "replace", CLIENT + "/32",
                        "dev", "exporter", "src", old.pod], check=True)
        with connection(namespace, 39001, old.pod):
            pass
        policy.apply([new], 39001)
        with connection(namespace, 39001, new.service):
            policy.check(1)
        policy.apply([new], 39002)
        with connection(namespace, 39001, old.pod):
            policy.check(0)
        with connection(namespace, 39002, new.service):
            policy.check(1)
        policy.close()
        with connection(namespace, 39002, old.pod):
            pass
    finally:
        policy.close()


if __name__ == "__main__":
    main(sys.argv[1])
