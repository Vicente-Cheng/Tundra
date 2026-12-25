"""E46. Exercise stale socket cookies on loopback in a fresh network namespace."""

import errno
import os
import socket
import struct

import transport


def connect(listener, port):
    peer = socket.socket()
    peer.settimeout(5)
    peer.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    peer.bind(("127.0.0.1", port))
    peer.connect(listener.getsockname())
    return peer


def exercise(port):
    with socket.socket() as listener:
        listener.settimeout(5)
        listener.bind(("127.0.0.1", port))
        listener.listen()
        with connect(listener, 0) as old, listener.accept()[0]:
            flow = [*old.getsockname(), *old.getpeername()]
            token = transport.cookie(flow)
            # Abort our own test connection so its source port is reusable.
            old.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
            old.close()
        with connect(listener, flow[1]) as replacement, listener.accept()[0] as server:
            server.settimeout(5)
            current = transport.cookie(flow)
            if not current or not token or current == token:
                raise RuntimeError("did not exercise a new socket on the original tuple")
            kind, data = transport.exchange(transport.request([*flow, token]))
            error, = struct.unpack_from("=i", data)
            if kind != 2 or error not in (-errno.ESTALE, -errno.ENOENT):
                raise RuntimeError(f"unexpected stale cookie response {kind}, {error}")
            replacement.sendall(b"x")
            if server.recv(1) != b"x" or transport.cookie(flow) != current:
                raise RuntimeError("replacement socket was affected")
            # A permission error or unavailable destroy support cannot pass.
            transport.destroy([*flow, current])
            print(f"E46 {flow} old cookie {token} rejected ({error}), replacement {current} verified")


if __name__ == "__main__":
    if os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted" or socket.if_nameindex() != [(1, "lo")]:
        raise RuntimeError("requires a disposable loopback-only namespace")
    for port in transport.PORTS["both"]:
        exercise(port)
