# Share a PVC across two nodes

[Download the 63-second demo (MP4)](tundra.mp4?raw=true)

A writer on `tundra-worker` stores a report on `reports-data` before Tundra
is installed. A reader on `tundra-worker2` uses the separate `reports-nfs`
claim to mount the same data read-only. The writer appends another report
while the reader is still mounted. Both Pods must read the same two lines.

The workers are kind nodes on one Linux kernel. This demo checks cross-node
access and does not test failover or distributed file locking.

## Run the demo

Use a **fresh disposable Ubuntu 24.04 amd64 VM** with rootful Docker, kubectl,
Python 3 with PyYAML, curl, loop devices, kernel NFSv3 support and passwordless
sudo. Run from the repository root as an ordinary user.

```sh
demo/run.sh
```

The script installs pinned kind and Helm binaries under `bin/`. It reuses the
[CI cluster setup](../ci/setup-kind.sh), which installs NFS tools and mounts
a loopback ext4 filesystem on the host. It creates a dedicated kind cluster
named `tundra` with its own `bin/kubeconfig`. The script deletes the cluster
on exit after setup succeeds. Save the transcript and discard the VM to
remove the host packages and loop mount.

The [NFS CSI driver](../ci/setup-nfs-csi.sh) is installed separately before
the recorded steps. Tundra uses the published v0.3.0-rc2 chart. The demo
copies the [sample export](../config/samples/storage_v1alpha1_nfsexport.yaml)
to `bin/reports.yaml` and uses the [static CSI renderer](../examples/nfs-csi/)
to create the consumer binding. No existing cluster or user data is needed.

## Record the terminal

After a successful run, copy `bin/demo/*.txt` to the same location on your
recording machine. Alternatively, download the `demo-transcript` artifact
from a successful [Cross-node demo](../.github/workflows/demo.yml) run and
extract it into `bin/demo/`.

The recording replays commands and stdout from that run, adds English
captions and shortens waits. It never executes the captured commands.

Install [VHS](https://github.com/charmbracelet/vhs) (tested with v2.0.1),
FFmpeg, Python 3 and the DejaVu Sans Mono font.
Run these commands from the repository root.

```sh
vhs demo/quickstart.tape
demo/preview.sh
```

Review `bin/tundra.mp4` and `bin/preview.gif` before copying them into
`demo/`. The preview shows one frame per step for three seconds. If the
timing changes, adjust the offsets in [preview.sh](preview.sh).
