"""Hold two exclusive locks in a CSI Pod, or test both from a peer."""

import errno
import fcntl
import json
import sys
import time
from contextlib import ExitStack
from pathlib import Path

MEASURE_IO = Path("/test/io_probe.py").is_file()
LOCKS = {"flock": fcntl.flock, "fcntl": fcntl.lockf}


def check_mount(root, server):
    for line in Path("/proc/mounts").read_text().splitlines():
        source, target, fs, options = line.split()[:4]
        if target == str(root):
            print(line, flush=True)
            if (source == f"{server}:/data" and fs == "nfs"
                    and {"vers=3", "proto=tcp", "local_lock=none"} <= set(options.split(","))):
                return
    raise RuntimeError(f"expected a TCP NFSv3 mount with remote locks at {root}")


def hold(root, marker):
    # Keep both descriptors open across server replacement. Only the kernel
    # may reclaim these locks. Never retry or reopen them in the application.
    with ExitStack() as stack:
        for name, lock in LOCKS.items():
            file = stack.enter_context((root / name).open("x+"))
            file.write(marker)
            file.flush()
            lock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # Only E38 mounts the sampler in the client ConfigMap.
        if MEASURE_IO:
            from io_probe import sample
            sample(root)
        else:
            Path("/tmp/held").touch()
            while not Path("/tmp/release").exists():
                time.sleep(0.2)
    Path("/tmp/released").touch()


def probe(root, marker, expect_busy):
    timings = {}
    for name, lock in LOCKS.items():
        start = time.monotonic_ns()
        with (root / name).open("r+") as file:
            opened = time.monotonic_ns()
            if file.read() != marker:
                raise RuntimeError(f"{name}: peer sees different data")
            read = time.monotonic_ns()
            try:
                lock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError as error:
                locked = time.monotonic_ns()
                if not expect_busy or error.errno not in (errno.EAGAIN, errno.EACCES):
                    raise
                result = f"excluded ({error})"
            else:
                locked = time.monotonic_ns()
                if expect_busy:
                    raise RuntimeError(f"{name}: peer acquired a held lock")
                result = "acquired after release"
        closed = time.monotonic_ns()
        print(f"{name}: {result}")
        timings[name] = {
            "open": (opened - start) / 1e6, "read": (read - opened) / 1e6,
            "lock": (locked - read) / 1e6, "close": (closed - locked) / 1e6,
        }
    print("NLM probe " + json.dumps(timings))


if __name__ == "__main__":
    role, path, address = sys.argv[1:]
    directory = Path(path)
    check_mount(directory, address)
    if role == "holder":
        hold(directory, address)
    elif role in ("busy", "free"):
        probe(directory, address, role == "busy")
        sys.exit(0)
    elif role != "peer":
        sys.exit(f"unknown role {role}")
    # Keep the peer available through the 20-restart experiment.
    time.sleep(3600 if MEASURE_IO else 900)
