"""Diagnose a failed reclaim on a separate mount to B without altering the verdict."""

import fcntl
from pathlib import Path
import subprocess
import sys
import tempfile

_, pod, service = sys.argv
with tempfile.TemporaryDirectory() as directory:
    subprocess.run(["mount", "-t", "nfs", "-o", "nfsvers=3,tcp", f"{pod}:/data", directory], check=True)
    try:
        for name, lock in (("flock", fcntl.flock), ("fcntl", fcntl.lockf)):
            with (Path(directory) / name).open("r+") as file:
                if file.read() != service:
                    raise RuntimeError("unexpected marker on fresh mount")
                try:
                    lock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    print(f"Fresh peer excluded for {name}")
                else:
                    print(f"Fresh peer ACQUIRED {name} before holder release")
    finally:
        subprocess.run(["umount", directory], check=True)
