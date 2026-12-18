"""Hold two exclusive locks in a CSI Pod, or test both from a peer."""

import errno
import fcntl
import sys
import time
from contextlib import ExitStack
from pathlib import Path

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
        Path("/tmp/held").touch()
        while not Path("/tmp/release").exists():
            time.sleep(0.2)
    Path("/tmp/released").touch()


def probe(root, marker, expect_busy):
    for name, lock in LOCKS.items():
        with (root / name).open("r+") as file:
            if file.read() != marker:
                raise RuntimeError(f"{name}: peer sees different data")
            try:
                lock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError as error:
                if not expect_busy or error.errno not in (errno.EAGAIN, errno.EACCES):
                    raise
                print(f"{name}: excluded ({error})")
            else:
                if expect_busy:
                    raise RuntimeError(f"{name}: peer acquired a held lock")
                print(f"{name}: acquired after release")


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
    time.sleep(900)
