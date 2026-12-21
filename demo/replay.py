"""Replay the verified stdout from demo/run.sh. Never execute transcript text."""

import os
from pathlib import Path
import textwrap
import time


SCENES = [
    ("source", "Start with an existing volume",
     "The writer stores its report on a ReadWriteOnce claim."),
    ("install", "Install Tundra with Helm",
     "The NFS CSI driver was installed separately on this cluster."),
    ("export", "Share reports-data through NFSv3",
     "The export serves /reports read-only inside the cluster."),
    ("bind", "Bind a second claim to the share",
     "We create the static PV and consumer PVC separately from Tundra."),
    ("read", "Read the report on a different node",
     "The reader mounts reports-nfs. The writer keeps reports-data."),
    ("update", "Append a report while the reader is mounted",
     "Write through the original PVC, then read through NFS."),
]


def show(text, style="0", end="\n"):
    print(f"\033[{style}m{text}\033[0m", end=end, flush=True)


def command(line, width):
    show("$ ", "1;36", end="")
    parts = textwrap.wrap(line, width - 5, break_long_words=False, break_on_hyphens=False)
    for i, part in enumerate(parts):
        if i:
            show(" \\\n  ", "36", end="")
        for start in range(0, len(part), 2):
            show(part[start:start + 2], "1;37", end="")
            time.sleep(0.045)
    time.sleep(0.35)
    print()


def play():
    width = os.get_terminal_size().columns - 1
    for step, (name, title, caption) in enumerate(SCENES, 1):
        lines = Path(f"bin/demo/{name}.txt").read_text().splitlines()
        if not lines or any(not line.isprintable() for line in lines):
            raise ValueError(f"Invalid transcript for {name}")
        show("\033[2J\033[H\033[?25l", end="")
        show(" TUNDRA ", "1;30;46", end="")
        show("  Share an existing PVC".ljust(width - 15), "1;37", end="")
        show(f"{step:02} / {len(SCENES):02}", "36")
        show("━" * (width * step // len(SCENES)), "36", end="")
        show("─" * (width - width * step // len(SCENES)), "90")
        show(title, "1;33")
        show(caption)
        time.sleep(1.1)
        for line in lines:
            if line.startswith("$ "):
                print()
                command(line[2:], width)
                time.sleep(0.3)
            else:
                show(line, "1;32" if line.startswith("Report ") else "0")
                time.sleep(0.07)
        if step < len(SCENES):
            time.sleep(3.3)
    show("\nBoth Pods see the same two reports.", "1;36")
    input()  # Hold the final frame until VHS finishes.


if __name__ == "__main__":
    play()
