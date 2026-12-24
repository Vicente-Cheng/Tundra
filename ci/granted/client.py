"""Drive a single CSI file descriptor over a persistent kubectl exec stream."""

import errno
import sys
from contextlib import redirect_stdout
from fcntl import LOCK_EX, LOCK_NB, LOCK_UN
from pathlib import Path

from locks import LOCKS, check_mount


def drive(file, lock, commands):
    for command in commands:
        command = command.strip()
        if command == "wait":
            lock(file, LOCK_EX)
        elif command == "take":
            lock(file, LOCK_EX | LOCK_NB)
        elif command == "busy":
            try:
                lock(file, LOCK_EX | LOCK_NB)
            except OSError as error:
                if error.errno not in (errno.EACCES, errno.EAGAIN):
                    raise
            else:
                raise RuntimeError("acquired a conflicting lock")
        elif command == "release":
            lock(file, LOCK_UN)
        else:
            raise ValueError(command)
        print(command, flush=True)


if __name__ == "__main__":
    role, api, address = sys.argv[1:]
    root = Path("/data")
    with redirect_stdout(sys.stderr):
        check_mount(root, address)
    # Keep callback traffic separate from the recovery holder's two files.
    path = root / ("handoff-" + api)
    if role == "holder":
        path.write_text(address)
    with path.open("r+") as file:
        if file.read() != address:
            raise RuntimeError("lock file contents differ")
        file.seek(0)
        print("ready", flush=True)
        drive(file, LOCKS[api], sys.stdin)
