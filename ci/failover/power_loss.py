"""Cut power to the disposable server-a guest and verify that it lost disk access."""

import os
from pathlib import Path
import select
import signal
import time

from disks import check_writer


def verify_guest(proc, guest):
    # The PID file alone does not establish which process would be killed.
    args = (proc / "cmdline").read_bytes().decode().split("\0")
    if ((proc / "exe").resolve(strict=True).name != "qemu-system-x86_64"
            or f"unix:{guest}/qmp,server=on,wait=off" not in args
            or f"file={guest}/root.img,format=qcow2,if=virtio" not in args):
        raise RuntimeError("refusing to signal a process other than the lab's server-a VM")


def cut_power():
    if os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted":
        raise RuntimeError("disposable hosted runner required")
    work = Path(os.environ["TUNDRA_LAB"])
    guest = work / "server-a"
    pid = int((guest / "pid").read_text())
    # Pin the original process before checking /proc to prevent PID reuse.
    fd = os.pidfd_open(pid)
    try:
        verify_guest(Path("/proc") / str(pid), guest)
        check_writer(work, True)
        poll = select.poll()
        poll.register(fd, select.POLLIN)
        start = time.monotonic_ns()
        signal.pidfd_send_signal(fd, signal.SIGKILL)
        if not any(events & select.POLLIN for _, events in poll.poll(30000)):
            raise TimeoutError("server-a VM exit was not confirmed")
        exited = time.monotonic_ns()
    finally:
        os.close(fd)

    # No QMP unplug, guest shutdown, sync or unmount on A. Require a
    # write-capable open of each image before any Kubernetes intervention.
    check_writer(work, False)
    return start, exited, time.monotonic_ns()
