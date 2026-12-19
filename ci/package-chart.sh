#!/usr/bin/env bash
# Build the same chart for a local upgrade rehearsal and for OCI publication.
set -euo pipefail
version=${1:?Expected a chart version}
controller=${2:?Expected a controller image}
exporter=${3:?Expected an exporter image}
destination=${4:?Expected a package directory}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp -R charts/tundra "$work/chart"
python3 - "$work/chart" "$controller" "$exporter" <<'PY'
import os
from pathlib import Path
import sys
import yaml

chart = Path(sys.argv[1])
values = chart / "values.yaml"
data = yaml.safe_load(values.read_text())
data["controller"]["image"] = sys.argv[2]
data["exporter"]["image"] = sys.argv[3]
# Preserve the existing reachability policy for the tested ArcticWolf build.
data["exporter"]["clients"] = ["*"]
values.write_text(yaml.safe_dump(data, sort_keys=False))

metadata = chart / "Chart.yaml"
data = yaml.safe_load(metadata.read_text())
data.setdefault("annotations", {}).update({
    "org.opencontainers.image.source": "https://github.com/" + os.environ["GITHUB_REPOSITORY"],
    "org.opencontainers.image.revision": os.environ["GITHUB_SHA"],
})
metadata.write_text(yaml.safe_dump(data, sort_keys=False))
PY

helm package "$work/chart" --version "$version" --app-version "v$version" -d "$destination"
