# Testing Tundra

Run the commands in this guide from the repository root.

## End-to-end NFS tests on Linux

Use a fresh, disposable Ubuntu 24.04 amd64 VM with loop devices, ext4, and
kernel NFSv3 client support. Run as a regular user with passwordless sudo.
Install Docker, Go, Make, Git, Python 3 with PyYAML, and the Helm version
used in CI. The setup script installs k3s and system packages and mounts a test disk. Discard
the VM after testing.

```sh
ci/setup-k3s.sh
PATH="$PWD/bin:$PATH" KUBECONFIG="$PWD/bin/kubeconfig" make test-e2e
```

On k3s and kind, the runner installs the upstream NFS CSI chart 4.13.6
as a separate release using a verified archive and digest-pinned images. It runs the
[static CSI example](../examples/nfs-csi/) before the direct mount tests
because E13 uninstalls Tundra. The driver stays on the disposable VM.

Development runs resolve `ghcr.io/polrstorage/arcticwolf:head` once by
default. Tag builds use the [verified release pin](releases.md#select-the-arcticwolf-release).
The source build records the digest-qualified reference in
`bin/e2e-logs/image.txt` and tests it with the current controller.
If a run fails, download the `e2e-nfs`
artifact from GitHub Actions for NFSExport status, events, and Pod logs.

| Tests | What they verify |
| --- | --- |
| E01–E04 | A Pod seeds the PVC. A Linux client mounts the share, verifies the checksum, and confirms that the read-only export rejects writes. |
| E05–E08 | Access updates take effect, root and all squash map UIDs correctly, and two PVCs keep their data separate. |
| E09–E10 | Direct I/O through the same open file descriptor succeeds after exporter and controller restarts. |
| E11–E13 | Deleting an export removes its child resources and preserves the PVC UID and data. Uninstalling the chart preserves the CRD, the other export, and the source data. |
| E20–E23 | Check CSI registration, bind the example PV/PVC, verify the original bytes in a Pod and reject writes on a read-only mount. |
| E24–E26 | Write through a ReadWriteMany claim, check the data directly on the original PVC and share it between two Pods. |
| E31 | Release the retained PV and verify the source PVC UID and both checksums after deleting the export. |
| E34 | Bind a managed state PVC, disable locking, check Service ports and mount options, and verify PVC retention. |
| E35 | Use an existing state PVC and verify that CSI clients exclude competing `flock` and `fcntl` locks until release. |
| E36 | Verify NLM reclaim through CSI and a direct mount after replacing the exporter on the same node. |
| E37 | Upgrade a v0.2.0-rc1 export with an open file, verify the original nolock endpoint, then enable and disable locking. |
| E38 | Verify remote CSI lock recovery across exporter replacements on two independent Linux kernels. |
| E39 | [Move data and state PVCs between two workers](#three-kernel-failover-lab) before starting a CSI holder on a third kernel. |
| E40 | [Move the live exporter from A to B](#planned-failover) with the original CSI mount, both locks and verified I/O on C. |
| E41 | [Cut power to A](#unplanned-worker-loss), confirm disk release and measure recovery on B with the same locked CSI mount. |

E34–E36 run against the source chart and published charts from 0.3.0
prereleases onward. Published 0.1.x and 0.2.x charts retain the original
21 k3s tests.

### Lock recovery after an exporter restart

E36 keeps a CSI Pod's two file descriptors open across a Recreate rollout
of the Tundra-managed exporter. The holder takes each lock once. A second
CSI Pod and a direct Linux mount must see both locks as busy before the
rollout and after the grace period, then acquire them after release.

On k3s, the clients share a kernel lock table. To verify recovery on the
server, the test reads the replacement Pod's ArcticWolf grace-period log.
It requires all recorded clients to be notified (one on k3s, two on kind),
two granted reclaims and zero refusals. The test also checks that the
endpoint, source and state PVC identities, and signing key digest stay
the same. This covers a planned restart on the same node. Node loss and
storage migration remain untested.

The [standalone recovery test](../ci/nlm/) separately checks ArcticWolf
metrics with a pinned image and no Tundra controller.

### Independent kernel recovery

[NLM stability](../.github/workflows/nlm-stability.yml) runs E38 daily at
04:15 Taipei time, on manual dispatch and on changes to its test inputs.
The two regular jobs verify the published v0.3.0-rc2 archive against its pinned SHA-256
checksum. The baseline uses the chart defaults. The comparison job overrides
only the exporter with the resolved ArcticWolf head digest. Each job keeps
one holder running through ten consecutive exporter replacements.

The runner hosts the exporter and both probes. An Ubuntu VM holds the locks
across a private TAP link. Each node has its own kernel and rpc.statd.
E38 checks the boot IDs, early endpoint publication and the three-second
init delay. Each replacement must notify two clients, grant both reclaims,
refuse none and exclude both probes after grace. Both probes must succeed
after release. A failed cycle stops the run. Setup failures provide no
recovery evidence.

Ten replacements exercise Pod IP rotation beyond the four addresses that
ArcticWolf can record per client. RC2 includes the
[stale address fix](https://github.com/polrstorage/arcticwolf/pull/121).
#### Reading the E38 timings

While holding both locks, the remote CSI client writes an increasing
sequence number to a separate open file, calls `fsync`, verifies the value
with `pread` and sleeps for 200 ms. After both exclusion probes, the test
requires a fresh verified transaction before starting another restart.
A mismatch or a checkpoint timeout fails the test.

The job summary shows the median, maximum and peak cycle for each phase
in milliseconds. All intervals use monotonic clocks local to each machine.

- **I/O gap** is the largest interval between verified transactions in a
  cycle. It includes the sleep and scheduling delay. The write, fsync and
  read rows show separate per-cycle maxima. Reads may hit the page cache.
- **Rollout ready** and **Grace confirmed** both start at the restart
  request. They end when the runner observes rollout completion and the
  end-of-grace log with both reclaims granted, respectively. The latter
  includes polling delay. Neither measures the exact lock grant time.
- **Holder UID** times the Pod identity check. **CSI total** includes
  `kubectl exec`. **Direct total** includes launching the host probe. Each
  probe also times open, read, lock and close for each lock file. The direct
  probe runs after the CSI probe.

The recovery artifacts retain the full log and runner kernel diagnostics
for seven days, including successful runs. Search for `NLM latency` for
per-cycle JSON. Compare the holder's cumulative transport and RPC counters
in `io.mountstats` to the preceding cycle or the initial `NLM baseline`.
A phase taking at least 30 seconds produces a diagnostic warning.
Missing cycles fail the report. The threshold is a triage aid.
These observations cannot establish exact NFS downtime or node failover time.

#### Diagnosing a slow reconnect

The hosted E38 job uses the runner's private TAP link to observe TCP
connection attempts after the guest applies Service DNAT. The seven-day
artifact includes `nfs-tcp.log` with text summaries of SYN, FIN and RST
packets for TCP 2049. The report uses the runner's clock to match packets
to each restart window. It counts reserved-port SYNs sent to the old Pod
after rollout readiness and shows the first SYN to the replacement relative
to restart. Retransmitted SYNs count. A SYN alone cannot prove a connection
succeeded. Reused Pod IPs make the two destinations indistinguishable.

For each `NLM latency` record, compare these signals.

- **WRITE queue / RTT** shows accumulated RPC queue and round-trip time
  across all writes since the preceding checkpoint. Missing or decreasing
  counters produce `n/a`. One slow fsync can dominate the interval.
- **Fresh TCP** measures a new connection to the same ClusterIP on the
  holder VM after grace and both exclusion checks. It uses an ephemeral
  source port, sends no NFS requests and has a two-second timeout.
- **route.control** includes the VM's socket states before the check and
  conntrack tuples during it. Match the control source port and the
  reserved NFS port separately. The reply source shows the selected backend.

A fast new handshake during a long fsync shows that a new TCP flow could
reach a listener at that instant. Use the original flow's destination and
socket state to investigate the mounted client's delay. The guest snapshot
and TAP trace are specific to the disposable VM setup.

#### Comparing conntrack timeouts

The `rc2-scoped` job runs on pull requests that trigger NLM stability.
For a manual comparison, select **Include paired RC2 scoped and guest-wide
SYN_SENT timeout experiments**. This also runs the original `rc2-conntrack`
sysctl experiment on a separate disposable guest. Scheduled runs keep the
original RC2 and head jobs.

The [node helper](../examples/conntrack/) installs a five-second SYN_SENT
policy on the CSI holder VM for the export's IPv4 ClusterIP and TCP 2049.
A separate network namespace first checks actual conntrack lifetimes for
unanswered SYNs. The same address on TCP 4045 and another address on TCP
2049 must retain the 120-second default. The global experiment changes the
default across its entire guest and is only for comparison.

- Keep one RC2 exporter configuration, mount and lock holder for ten pairs
  of restarts. Each pair uses 120 s and 5 s in alternating order
  (120, 5, 5, 120, repeated five times). Keep the three-second startup delay.
- Both jobs require an initial 120 s default. The scoped job toggles the
  policy and checks that the guest default stays at 120 s. Each enabled
  cycle must increment the rule counter before the fresh control probe.
  Compare `route.nft_before` and `route.control.nft_packets` (absent policy
  is -1). Cleanup verifies removal. The global job restores its original
  setting. Neither job writes persistent settings.
- Compare peak fsync durations, gaps between verified writes, the time of
  the first SYN to the replacement and how often SYNs reached the old Pod
  after rollout readiness. The report counts affected cycles, including a
  separate count for any old-Pod SYN during the restart window.

Check both groups for attempts to reach a retired Pod. A run without a
baseline stall or without old-Pod attempts at 5 s is inconclusive. The
experiment requires the same reclaim, exclusion and final release checks
as E38. A green job confirms the checks ran successfully. Inspect the
timings to evaluate the effect on I/O. Any improvement applies to this
topology and does not establish a safe cluster-wide setting.

#### Reproducing E38

To repeat E38 on two disposable Linux machines, use a fresh k3s cluster
with local-path storage, routable node IPs and NFS client support. Start
rpcbind and rpc-statd on both machines. From the storage node, follow the
k3s test prerequisites above and run the following with node names matching
their Kubernetes hostname labels. The script installs Tundra and the CSI
driver. Discard the cluster after testing.

```bash
helm pull oci://ghcr.io/vicente-cheng/charts/tundra --version 0.3.0-rc2
unset TUNDRA_EXPORTER_IMAGE
TUNDRA_STORAGE_NODE=storage TUNDRA_HOLDER_NODE=client TUNDRA_RECOVERY_ROUNDS=10 \
  TUNDRA_RELEASE_CHART="$PWD/tundra-0.3.0-rc2.tgz" ci/e2e.sh
```

To test head with the same controller, add
`export TUNDRA_EXPORTER_IMAGE="$(ci/exporter-image.sh)"` after the `unset` line.

## Nightly NFS matrix

[Nightly NFS](../.github/workflows/nightly.yml) runs daily at 04:00 Taipei time
(20:00 UTC), on manual dispatch, and on pull requests that change the workflow,
cluster setup, or end-to-end tests. It resolves the ArcticWolf head tag once
and uses the same digest across all four jobs. A failure in one job leaves
the others running.

The nightly k3s jobs track the [stable Kubernetes release](https://dl.k8s.io/release/stable.txt)
(N) and the two preceding minor versions. Each run selects the latest stable
patch from each [k3s channel](https://update.k3s.io/v1-release/channels) and
uses the corresponding `1.<minor>.0` envtest assets. If the newest channel
is not available yet, CI warns and uses the previous minor as N. Missing
versions within the window fail the run. Run `python3 ci/kubernetes_matrix.py`
to see the current selection. The workflow summary records the exact versions.

The regular CI jobs use fixed Kubernetes 1.37 versions. The multi-node job
uses the node image pinned by digest in `ci/kind-image` independently of the
rolling k3s matrix.

| Cluster | Kubernetes | Coverage |
| --- | --- | --- |
| Single-node k3s | N, N-1, N-2 | Controller tests with the matching envtest minor version, E01–E13, E20–E26, E31 and E34–E36 |
| kind with two workers | 1.37.0 | E14–E19 and E32–E33 on worker networks, E27–E30 with CSI consumer Pods and E34–E36 |

The newest k3s job also runs E37. It checks the SHA-256 of the published
v0.2.0-rc1 archive, installs that version, and upgrades to a local
`0.3.0-dev` chart with the preloaded controller and resolved ArcticWolf
image. The other jobs exercise fresh installs. No candidate is published.

Each k3s job installs a cluster directly on its own GitHub-hosted Ubuntu VM.
The multi-node job runs two kind workers on a separate VM. Both workers
share that VM's Linux kernel. Each worker has its own network namespace
and ext4 storage directory. The runner uses `nsenter` to
mount the Service through each worker's network. This exercises cross-node
routing and PVC placement. For CSI tests, kubelet mounts one RWX claim
into Pods scheduled on different workers. These tests check separate
node plugins and network paths. They do not simulate independent host
failures.

| Tests | What they verify |
| --- | --- |
| E14–E15 | The exporter runs on the node that first mounted the RWO claim. Both workers can read the seeded data. |
| E16 | Each client writes a separate 16 MiB file and verifies the peer's file by SHA-256. |
| E17 | A client writes through one descriptor during exporter replacement. The other client checks the complete sequence after recovery. |
| E18 | A Helm upgrade of the same chart changes the controller pull policy and rolls out the manager. A new export generation reconciles while the original file handle stays usable. |
| E19 | Three more create/delete cycles clean up child resources and preserve the PVC UID and original data. |
| E27–E28 | Two Pods on different workers share one static CSI claim, compare checksums and exchange a new file after exporter replacement. |
| E29–E30 | A consumer moves to the other worker. After CSI node plugin replacement, a new Pod mounts the claim on the vacated worker and writes data visible to its peer. |

To reproduce a job, use a fresh VM as described above. Copy the full image
reference from the workflow summary or the job's `image.txt` artifact into
`TUNDRA_EXPORTER_IMAGE` and export it. Leave it unset to resolve the latest
head image. Install Helm with `ci/install-tool.sh helm`, then set the paths.

```sh
export PATH="$PWD/bin:$PATH"
export KUBECONFIG="$PWD/bin/kubeconfig"
```

For a single-node run, select the k3s release and matching envtest minor.

```sh
make test ENVTEST_K8S_VERSION=1.37.0
K3S_VERSION=v1.37.3+k3s1 ci/setup-k3s.sh
make test-e2e
```

For a multi-node run, use a separate VM with Python 3, kubectl, nsenter,
and Docker running in rootful mode.

```sh
ci/install-tool.sh kind
ci/setup-kind.sh
TUNDRA_CLUSTER=kind make test-e2e
```

## Three-kernel failover lab

Run **NFS failover lab** from GitHub Actions on a disposable Ubuntu 24.04
hosted runner. Pull requests changing the lab also run this workflow.
E39 is independent of the scheduled E38 restart comparisons.

| Node | Role |
| --- | --- |
| client-c | Runner VM, k3s control plane, Tundra manager, conntrack agent and CSI lock holder |
| server-a | QEMU worker, initial exporter |
| server-b | QEMU worker, alternate disk owner and CSI peer during the baseline |

The three nodes share a private bridge with host-gw routing. Each guest
uses a separate uplink for downloads. The job verifies three distinct
kernel boot IDs and CSI registration on each node. It builds Tundra from
the checkout and records the resolved ArcticWolf head digest in the setup
log. Only client-c enables the [scoped timeout agent](conntrack.md).

### Storage rehearsal

Two raw disk images on the runner hold separate ext4 filesystems for
the data and NLM state claims. The disks move together between workers
through the QEMU monitor. Each has a static local PV and a pre-bound RWO
claim. The PVs require the node label `test.tundra.io/disks=active`.
The harness adds that label only after checking both writer locks and
mounting the expected filesystem UUIDs. The volume directories live
inside the filesystems so an absent disk cannot expose an empty fallback.

Before NFS starts, a Pod writes distinct markers on A. After that Pod
exits, the lab removes the label, unmounts the filesystems and waits for
QEMU to release both devices. It checks that both images can be opened
for writing before attaching them to B. A Pod on B verifies the original
claims and markers. The lab repeats the checks on A after moving both
disks back. A failed check stops the run. This single-host disk model
does not test distributed storage, production fencing or control-plane HA.

### CSI baseline

Each workflow run resolves the ArcticWolf head digest once for E39,
E40 and both E41 jobs. Before mounting, the runner exempts TCP between B and A's exporter Pod
from source NAT on its bridge. Otherwise the exporter can record both client
names at C's address. Require separate initial records for B (192.168.241.3)
and C (192.168.241.1). After a transfer, require a successful notification
log for each of these addresses in addition to the grace summary. The lab
leaves Service DNAT in place. No policy is installed on production nodes.

E39 starts a locking NFSExport on A using both original claims. The holder
on C keeps `flock` and `fcntl` locks while writing, syncing and checking a
sequence number. The CSI peer on B must see the same lock file contents,
fail to acquire both held locks and acquire both after release. The job
checks the scoped SYN counter on C, deletes the consumers and export, then
detaches both disks. The workflow logs retain the checkpoints and collect
cluster diagnostics on failure. SSH keys, QEMU sockets and disk images
stay in a temporary directory on the disposable runner.

A pass establishes storage portability and a healthy starting mount.
No running exporter moves during E39.

### Planned failover

E40 runs on a separate three-node lab. It repeats the disk rehearsal and
starts the same clients as E39. The CSI holder on C keeps both lock files
and the heartbeat file open. A peer on B first checks both locks are busy.
The holder syncs a separate marker to the export before the transfer.

1. Cordon A and request normal deletion of its exporter Pod. Wait for that
   Pod to disappear and reject a replacement that is already scheduled.
2. Unmount and detach both disks from A. Use the E39 writer checks before
   mounting them on B. Only then label B for scheduling. The Deployment
   creates a new Pod and the original ClusterIP stays in use.
3. Check that the new exporter runs on B. Require the end-of-grace log to
   report both recorded clients notified, two reclaims granted and none
   refused. Wait for a fresh verified heartbeat after grace.
4. Check both client Pod UIDs, container IDs, mount information, claim
   bindings, export identity, endpoint, Service UID and handle key digest.
   The peer must read the committed marker and remain excluded from both
   locks after grace. It must acquire both after the holder releases them.

The Actions summary reports elapsed time from the deletion request,
including Kubernetes observation delays, disk operations, image pulls and
startup where applicable. Grace confirmation includes log polling. It is
an upper bound on the grant times for a successful run.

The holder and runner share the Linux monotonic clock on C. E40 and E41 opt
into per-transaction timestamps. The first verified I/O is the first
write, fsync and read-back completion observed after the disks left A.
The transfer gap spans the last verified completion before detach and
the first one after. It includes the 200 ms sampling sleep. The maximum
gap and peak fsync cover the entire checkpoint window. Reads can hit the
client page cache. One run cannot establish a recovery deadline.

This is a coordinated test on healthy workers with a single disk host.
The lab drives disk relocation explicitly. Abrupt node loss, automatic
fencing and recovery from a storage outage are outside this test.

### Unplanned worker loss

E41 runs in a separate three-kernel lab. It starts the E40 workload with
both locks held, a synced marker and the I/O sampler active on C. The
runner terminates the QEMU process for A with SIGKILL while A is Ready.
There is no cordon, Pod deletion request, guest shutdown or disk unplug
before the fault.

1. Match the executable, monitor socket argument and root disk argument
   to the disposable guest. Signal it through a Linux pidfd to guard
   against PID reuse. Confirm process exit and verify that both disk
   images have released their writer locks. Stop on any failed check.
2. Wait for Kubernetes to change A's Ready condition to False or Unknown.
   Check the node and original exporter Pod UIDs. A missing heartbeat
   alone cannot establish that the old writer has stopped.
3. The lab removes A's disk label and applies
   `node.kubernetes.io/out-of-service=nodeshutdown:NoExecute`. Wait for
   Kubernetes to remove the old Pod. Reject any premature placement.
   Recheck exclusive disk access, mount both original filesystems on B
   and only then enable scheduling there.
4. Apply the same identity, committed data, heartbeat, end-of-grace and
   peer lock checks as E40. The post-grace heartbeat and peer marker
   reads each allow up to 420 seconds for hard-mount recovery. The lab
   keeps the original mount options.

E41 milestones start at the signal request. The summary distinguishes VM
exit, release of both disk locks, observed Kubernetes failure detection,
the out-of-service intervention, Pod removal, placement and client
recovery. Detection includes polling delay. The E40 timing definitions
apply to the I/O gap, verified completion and grace confirmation.

This exercises loss of a guest while the runner, backing storage and
control plane survive. The lab supplies fencing evidence and applies the
taint. Production clusters need their own fencing and volume recovery
mechanisms. The test does not measure default eviction without intervention,
power loss at the disk host or recovery from a network partition.

#### Established TCP connections after VM loss

The two E41 jobs run independently and enforce the same recovery checks.
One observes the original client connections. The other tests a
**lab-only socket reset**. After A is fenced and its Pod is gone, but
before B receives the disks, the runner inspects conntrack on C and B.
It matches established TCP flows to the export ClusterIP on ports 2049
and 4045 whose reply tuple points to the dead Pod IP. The intervention
uses `ss -K` with the exact client and Service addresses and ports. Each
client must report a reset. No application reopens a file or retries a lock.

This experiment requires host network administration on the disposable
clients. The shipped conntrack agent only changes SYN_SENT timeouts.
It cannot reset an established transport. A successful intervention
does not establish that the original path is safe.

When a grace summary fails validation, the job probes the original CSI
peer while the holder has received no release request. It also checks
the holder's file descriptors and tries both locks from a fresh mount on
B directly to the new Pod IP. That diagnostic bypasses the old client
transport. An acquisition indicates a loss of mutual exclusion. Neither
probe can turn a failed reclaim into a passing run.
