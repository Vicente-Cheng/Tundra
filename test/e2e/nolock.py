"""Check local exclusion and the absence of inter-client locking on NFSv3."""
import errno
import fcntl
import multiprocessing
import os
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path
import sys
from tempfile import TemporaryDirectory


def acquire(stream, api):
    # lockf with LOCK_NB uses fcntl(F_SETLK) over the whole file.
    lock = {"flock": fcntl.flock, "fcntl": fcntl.lockf}[api]
    lock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)


def probe(path, marker, api):
    with path.open("r+b") as stream:
        if stream.read() != marker:
            raise RuntimeError(f"{path} does not contain the shared test data")
        try:
            acquire(stream, api)
        except OSError as error:
            if error.errno in (errno.EAGAIN, errno.EACCES):
                return False
            raise
        return True


def check(api, local, remote):
    # A separate process and independent open are essential for both lock types.
    with TemporaryDirectory(dir=local) as directory, ProcessPoolExecutor(
        max_workers=1, mp_context=multiprocessing.get_context("spawn")
    ) as contender:
        path = Path(directory) / "lock"
        peer = remote / path.relative_to(local)
        marker = os.urandom(32)
        path.write_bytes(marker)

        def acquired(target):
            return contender.submit(probe, target, marker, api).result(timeout=15)

        with path.open("r+b") as holder:
            acquire(holder, api)
            if acquired(path):
                raise RuntimeError(f"{api} failed to exclude the local contender")
            if not acquired(peer):
                raise RuntimeError(f"{api} unexpectedly excluded the other NFS client")
            if acquired(path):
                raise RuntimeError(f"{api} lost the original lock during the peer probe")
        if not acquired(path):
            raise RuntimeError(f"{api} remained locked after closing the holder")


if __name__ == "__main__":
    check(sys.argv[1], Path(sys.argv[2]), Path(sys.argv[3]))
