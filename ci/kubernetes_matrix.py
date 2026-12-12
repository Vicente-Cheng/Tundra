"""Resolve one N through N-2 matrix before the nightly jobs start."""
import json
import re
import subprocess
import sys
from pathlib import Path


def fetch(url):
    return subprocess.check_output(
        ["curl", "-fsSL", "--retry", "3", "--max-time", "30", url], text=True
    ).strip()


def matrix(stable, channels, kind_image):
    release = re.fullmatch(r"v1\.(\d+)\.\d+", stable)
    if not release:
        raise ValueError(f"Invalid Kubernetes stable release: {stable}")
    latest = int(release[1])
    versions = {item["id"]: item.get("latest") for item in channels["data"]}
    if not versions.get(f"v1.{latest}"):
        # Upstream sometimes releases a new minor before k3s ships it.
        print(f"::warning::No k3s channel for v1.{latest}. Using v1.{latest - 1} as N.",
              file=sys.stderr)
        latest -= 1

    jobs = []
    for minor in range(latest, latest - 3, -1):
        version = versions.get(f"v1.{minor}")
        if not version or not re.fullmatch(rf"v1\.{minor}\.\d+\+k3s\d+", version):
            raise ValueError(f"Missing or invalid stable k3s release for v1.{minor}")
        jobs.append({"cluster": "k3s", "version": version, "envtest": f"1.{minor}.0"})

    node = re.fullmatch(r"kindest/node:(v1\.\d+\.\d+)@sha256:[a-f0-9]{64}", kind_image)
    if not node:
        raise ValueError("Expected a versioned kind node image pinned by digest")
    jobs.append({"cluster": "kind", "version": node[1]})
    return {"include": jobs}


if __name__ == "__main__":
    stable = fetch("https://dl.k8s.io/release/stable.txt")
    channels = json.loads(fetch("https://update.k3s.io/v1-release/channels"))
    image = Path(__file__).with_name("kind-image").read_text().strip()
    print(json.dumps(matrix(stable, channels, image)))
