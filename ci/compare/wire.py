"""Read NLMv4 LOCK calls and their replies on the successor's private TAP."""

from contextlib import contextmanager
import os
import struct
import subprocess
import time

VIP = "192.168.241.4"
HOLDER = "192.168.241.1"
PEER = "192.168.241.5"


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


@contextmanager
def capture(path):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted", "disposable lab required")
    # Only NLM on B. Keep the capture private and never publish file handles.
    with path.open("xb") as out, subprocess.Popen(
            ["sudo", "-n", "tcpdump", "-n", "-i", "tundra3", "-U", "-s", "0", "-w", "-",
             "host", VIP, "and", "tcp", "port", "4045"], stdout=out, start_new_session=True) as proc:
        try:
            for _ in range(50):
                if path.stat().st_size >= 24:
                    break
                time.sleep(.1)
            require(path.stat().st_size >= 24 and proc.poll() is None, "NLM capture unavailable")
            yield
        finally:
            time.sleep(1)  # Allow the packet buffer to drain before stopping tcpdump.
            proc.terminate()
            proc.wait(timeout=10)


def read(path):
    fields = ("ip.src", "ip.dst", "tcp.stream", "tcp.seq", "tcp.payload")
    return subprocess.check_output(["tshark", "-n", "-r", str(path), "-Y", "tcp.len > 0",
                                    "-o", "tcp.relative_sequence_numbers:TRUE", "-T", "fields",
                                    *[arg for field in fields for arg in ("-e", field)]], text=True)


def records(rows):
    # Reassemble the small, single-fragment RPC records in this fixture.
    # Wireshark versions differ in their rendering of NLM booleans.
    streams = {}
    for row in rows.splitlines():
        src, dst, stream, seq, payload = row.split("\t")
        if {src, dst} not in ({HOLDER, VIP}, {PEER, VIP}):
            continue
        data, pos = streams.setdefault((stream, src), (bytearray(), 0))
        start = int(seq) - 1
        require(0 <= start <= len(data), "gap in NLM capture")
        chunk = bytes.fromhex(payload)
        overlap = min(len(data) - start, len(chunk))
        require(data[start:start + overlap] == chunk[:overlap], "inconsistent retransmission")
        data.extend(chunk[overlap:])
        while len(data) - pos >= 4:
            header, = struct.unpack_from(">I", data, pos)
            size = header & 0x7fffffff
            require(header >> 31 and 8 <= size <= 65536, "unexpected RPC record")
            if len(data) - pos < size + 4:
                break
            yield src, dst, stream, bytes(data[pos + 4:pos + 4 + size])
            pos += 4 + size
        streams[stream, src] = data, pos
    require(all(len(data) == pos for data, pos in streams.values()), "truncated RPC record")


def opaque(data, pos):
    size, = struct.unpack_from(">I", data, pos)
    end = pos + 4 + ((size + 3) & ~3)
    require(end <= len(data), "truncated XDR field")
    return data[pos + 4:pos + 4 + size], end


def exchanges(rows):
    pending = {}
    responses = {}
    for src, dst, stream, data in records(rows):
        xid, kind = struct.unpack_from(">II", data)
        key = (stream, xid)
        if dst == VIP and kind == 0:
            # RPC v2, NLM v4, LOCK. Ignore NULL, TEST and UNLOCK.
            if struct.unpack_from(">IIII", data, 8) != (2, 100021, 4, 2):
                continue
            _, pos = opaque(data, 28)  # credentials after flavor
            _, pos = opaque(data, pos + 4)  # verifier
            cookie, pos = opaque(data, pos)
            _, pos = opaque(data, pos + 8)  # caller after block and exclusive
            handle, pos = opaque(data, pos)
            _, pos = opaque(data, pos)  # owner
            require(len(data) == pos + 28 and handle, "malformed NLM LOCK")
            reclaim, = struct.unpack_from(">I", data, pos + 20)  # after svid, offset and length
            require(reclaim in (0, 1), "invalid reclaim flag")
            call = (src, bool(reclaim), cookie, handle)
            require(pending.setdefault(key, call) == call, "inconsistent LOCK replay")
        elif src == VIP and kind == 1 and key in pending:
            client, reclaim, expected, handle = pending[key]
            require(dst == client and data[8:12] == bytes(4), "invalid RPC reply")
            _, pos = opaque(data, 16)
            require(data[pos:pos + 4] == bytes(4), "unsuccessful RPC")
            cookie, pos = opaque(data, pos + 4)
            require(cookie == expected and len(data) == pos + 4, "unmatched LOCK response")
            status, = struct.unpack_from(">I", data, pos)
            result = (client, reclaim, status, handle)
            require(responses.setdefault(key, result) == result, "inconsistent LOCK reply")
    require(pending.keys() == responses.keys(), "missing LOCK reply")
    return list(responses.values())


def verify(rows, delayed):
    replies = exchanges(rows)
    reclaims = [(status, h) for client, reclaim, status, h in replies if client == HOLDER and reclaim]
    peer = [(status, h) for client, reclaim, status, h in replies if client == PEER and not reclaim]
    print("E50 holder reclaim statuses", [s for s, _ in reclaims], "peer LOCK statuses", [s for s, _ in peer])
    # D first requests a lock after the backing write was verified.
    require(peer and peer[0][0] == 4, "missing NLM4_DENIED_GRACE_PERIOD after verified write")
    decisions = [(s, h) for s, h in peer if s != 4]
    expected = [0, 0] if delayed else [1, 1, 0, 0]
    files = {h for _, h in decisions}
    require([s for s, _ in decisions] == expected and len(files) == 2
            and len({h for _, h in decisions[:2]}) == 2, "unexpected peer lock decisions")
    require([s for s, _ in reclaims] == ([] if delayed else [0, 0])
            and (delayed or {h for _, h in reclaims} == files), "unexpected holder reclaims")
    return len(reclaims)
