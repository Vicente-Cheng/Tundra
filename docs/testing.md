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

Each run resolves `ghcr.io/polrstorage/arcticwolf:head` once and records the
digest in `bin/e2e-logs/image.txt`. All tests use that digest and a controller
built from the current checkout. If a run fails, download the `e2e-nfs`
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

### Blocking lock handoff

[NLM GRANTED](../.github/workflows/granted.yml) runs E42 on manual dispatch
and changes to its inputs. Each run resolves one ArcticWolf head digest.
The three-kernel lab puts a standalone exporter with a private admin socket
on A, a CSI holder on C and a CSI waiter on B. It skips the controller and
conntrack agent. Each lock API gets fresh state and a new server so a failed
callback cannot suppress the next trial.

| Case | CSI mount target | `tell_waiters` | Required evidence |
| --- | --- | --- | --- |
| E42-A | Pod IP | true | One offer and one acknowledged GRANTED |
| E42-B | ClusterIP | true | Same checks through the Service |
| E42-C | ClusterIP | false | Eventual acquisition with zero offers and acknowledgements |
| E42-D | ClusterIP | true | One acknowledged GRANTED with scoped SNAT on the waiter |

The lab bridge can masquerade traffic between the guests. In that case
ArcticWolf sees both clients at C's address and B never sees the callback.
E42 exempts TCP between B and the exporter Pod from source NAT on the
disposable runner bridge and preserves the Pod source on A for traffic to B.
These rules leave Service DNAT intact. Check the recorded client address
and the SYN source at B. The lab does not rewrite callbacks to the Service IP
or install any rules on user clusters.

After at least 40 seconds of exporter uptime, the waiter checks exclusion
and makes one blocking call (`flock` or POSIX `F_SETLKW`). The runner requires
one held lock and one server-side waiter before requesting release. The new
owner must exclude the old holder until it unlocks. The original holder must
then reacquire and release the lock. Both server gauges must return to zero.

The runner measures from sending the release command to receiving the
waiter's acquisition response on persistent exec streams. This includes
control traffic. The five-second target for A, B and D is a lab check. A fast
poll alone cannot pass it. Compare the `nlm_grants` deltas and TCP SYN
headers on B's TAP with the mount address. Linux matches the GRANTED source
address against the mounted server. A Service can translate the original
LOCK without translating a new callback connection. The NSM `notify_name`
setting does not change that source address. E42 does not restart the server
or exercise reclaim.

#### Scoped callback SNAT experiment

E42-D repeats B with one temporary nftables table in the waiter VM.
After mounting, the test looks up NLM v4's TCP port through local rpcbind.
The NAT input hook matches a new TCP connection arriving on the private
interface from this exporter Pod to this waiter's lockd port. It maps the
source to the mounted ClusterIP before local delivery. Conntrack handles
the return path. Service routing and the exporter's network stay unchanged.

The TAP must still show the Pod IP. A later input hook must see the same
flow with the ClusterIP source. Require exactly one translation, plus two
unchanged controls (the Pod contacting TCP 111 and C contacting the same
lockd port). Check queueing, handoff and exclusion as in A. Delete the
table after each trial, including on error, and verify removal.

This lab assumes one known exporter, one waiter and a stable lockd port.
The rule matches addresses and a port, without authenticating RPC payloads.
It cannot distinguish multiple service identities for a shared backend.
Pod churn, address reuse, existing conntrack entries, restarts and concurrent
exports require separate validation before considering an agent change.

#### Callback safety and lifecycle

[Callback safety](../.github/workflows/callback-safety.yml) tests the [opt-in callback agent](conntrack.md#experimental-nlm-callback-snat) on C. It builds the controller from a separate source
archive with only the private ArcticWolf metrics socket enabled. The image
stays on the disposable runner. Each VM lab uses the same exporter digest
and the transfer helpers pinned from #28.

E43 exercises two kinds of reuse.

* Two isolated network namespaces use real TCP sockets. Withdraw a mapping
  during an established exchange, then remove and reassign the sender IP.
  New connections must see the original IP until a new mapping is installed.
  Move the listener port, check both ports, delete the table and connect again.
  This controls address reuse independently of Kubernetes IP allocation.
* Two NFSExports have separate PVCs, keys and ClusterIPs. Queue blocking
  requests on both before releasing either. Check each server and translation
  counter after each handoff. Unmount both CSI clients on C, wait for lockd
  to unregister, change its TCP port and verify the new RPC registration.
  Remount and reverse the release order. Remove one export and retest the other.

E44 keeps the holder on C and peer on B through an exporter restart, a
planned A to B transfer or a fenced power cut with and without scoped
socket resets. Two original locks and the I/O sampler stay active. Separate
files exercise callbacks to C before the transition and again after
successful recovery. The unassisted power cut is a [negative control](#fenced-transport-recovery).
The power cut and disk transfer are limited to the disposable QEMU lab.

Only the isolated address reuse control installs manual rules. The CSI
labs enable the agent through Helm and observe its table without signaling
transitions to it. They require exact per-export translation deltas and
post-NAT SYN delivery, withdrawal on lockd unregister, and removal on
disable with reconnect timeouts still enabled. The lab preserves Pod source
addresses using test-only egress exceptions. It verifies fresh callbacks
after recovery. It does not test a blocked request spanning failover, bound
discovery lag or automate fencing. Socket resets remain a lab-only control.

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

The holder and runner share the Linux monotonic clock on C. Only E40 opts
into per-transaction timestamps. The first verified I/O is the first
write, fsync and read-back completion observed after the disks left A.
The transfer gap spans the last verified completion before detach and
the first one after. It includes the 200 ms sampling sleep. The maximum
gap and peak fsync cover the entire checkpoint window. Reads can hit the
client page cache. One run cannot establish a recovery deadline.

This is a coordinated test on healthy workers with a single disk host.
The lab drives disk relocation explicitly. Abrupt node loss, automatic
fencing and recovery from a storage outage are outside this test.

### Fenced transport recovery

E45 in [Callback safety](../.github/workflows/callback-safety.yml) compares
resetting TCP 2049 only, TCP 4045 only and both ports on the original
clients. E44 keeps the unassisted and original scoped-reset controls.
Each case uses fresh guests.

| Scenario | Expected result |
| --- | --- |
| E44 restart, planned transfer or scoped reset | Recovery |
| E45 NLM-only or both ports | Recovery |
| E44 no reset or E45 NFS-only | Negative control for lost exclusion |

Recovery requires two successful reclaims, zero refusals, continued
exclusion, verified I/O, a fresh GRANTED callback and acquisition by the
peer after release. A failed grace check stops the case. A successful
callback before the power cut cannot satisfy it.

The negative controls leave the original NLM connections alone. Require
two held locks on A, both recorded clients notified by B, zero reclaims,
zero refusals and zero locks left on B after grace. A fresh peer on B
must acquire both locks on the original files while the holder on C
still reports both local write locks in fdinfo before and after the probe.
Check the original CSI mounts and the independent control export throughout.
A timeout, missing evidence, partial reclaim or successful recovery fails
the control. A passing control warns of lost exclusion and contributes
**no successful recovery**. Discard the lab with the original holder
unreleased.

Before cutting power, the lab records each client's established sockets
and both sides of their conntrack entries. It requires exactly one socket
per port for the target ClusterIP and exporter Pod IP. The transfer runs
only on a disposable GitHub-hosted runner with a private QEMU network.

1. Pin the original exporter, Service, storage identities and client sockets.
2. Verify the source VM has exited via its pidfd and both image writer
   locks are released. Node readiness alone cannot establish fencing.
3. Wait for removal of the old Pod and require no scheduled successor or
   remaining Service endpoints. Recheck identities and both clients before
   any reset. Each kernel must acknowledge destruction of the selected
   socket by exact tuple and cookie. This protects against tuple reuse.
4. Check the control export's NFS and NLM sockets on C. Attach the disks
   to B only after successful checks. A partial reset aborts the transfer.
   Operations on different clients are sequential and cannot be rolled back.
5. Report grace and post-transfer lock behavior. Measure first verified I/O
   for recovery cases only.
   The second export uses independent storage on B outside the callback
   allowlist. Check its heartbeats, locks and release even on failure.

The production agent never resets sockets. The lab knows both clients,
owns the VM lifecycle and controls when B can attach the disks. An empty
EndpointSlice, an expired lease or a node taint cannot supply those guarantees
in a cluster. Results do not cover partitions or a returning old writer.

The [fencing-aware recovery proposal](fenced-recovery.md) describes how a
future coordinator could enforce these prerequisites across client nodes.

### Interrupted transfers and missing receipts

E46 adds two jobs to [Callback safety](../.github/workflows/callback-safety.yml).
Each runs on a fresh hosted runner C with two QEMU guests A and B. The
three nodes have independent kernels. Both jobs start with a private
loopback namespace on C. For each of TCP 2049 and 4045, reuse an exact
four-tuple, require the kernel to reject the old cookie, exchange data on
the replacement and verify that destruction with its current cookie works.
These are disposable TCP connections. The NFS tests use the actual pinned
CSI transports and never deliberately replace a mounted client's socket.

The [lab supervisor](../ci/safety/faults.py) starts a worker per phase. Each
worker reads the prior checkpoint, performs its part of the transfer, syncs
a new checkpoint and dies by SIGKILL. Any other exit fails the test.
The supervisor never retries a failed operation.

| Checkpoint | Required evidence |
| --- | --- |
| Hold | A committed marker, the original exporter and both clients' socket plans for both exports. |
| Fence | A exited, both image writer locks were released and the old backend disappeared. |
| Prepare | The scheduler rejected the replacement for volume affinity. Both primary plans and the control sockets still match. |
| Reset | Both kernels acknowledged the selected NFS and NLM resets. Drop B's reply before recording it in the coordinator checkpoint. |
| Reclaim | Require B's original receipt, absence of all original cookies and fresh fencing checks before attaching on B. Pin the ready successor. |
| Resume | Verify the same successor, grace results, fresh holder I/O, committed data on the peer and control socket identity. |

- **Saved receipt.** B syncs its reply under `/run` before delivery. Retrieve
  it by attempt ID and check the Service, original backend, plan and both
  ports. After Resume, require the original clients and mounts, continued
  lock exclusion, a fresh GRANTED callback and acquisition after release.
- **Unknown outcome.** B has no saved reply. Require the transfer to stop
  in Reset even when all old cookies are gone. Recheck both writer locks,
  the unscheduled successor and empty endpoints. Leave the primary disks
  detached and hard mounts blocked until the runner is discarded. Do not
  count this as recovered I/O.

Both jobs check the second export's socket plans on B and C across the
faults, plus heartbeat progress, lock exclusion and release on independent
storage. The control export must remain on B. The existing E44 and E45
comparisons retain their own recovery assertions.

Run local tests with `python3 -B -m unittest discover -s ci/safety`. The
hosted jobs exercise actual clients, scheduling and disk transfers. The
phase workers are test processes. The supervisor survives, the receipt
cache does not survive a guest reboot, and the lab trusts its SSH channels.
This does not deploy the Go simulation, enforce production mount admission
or test an old writer returning from a partition.

### Network partition and returning writer

E47 in [Callback safety](../.github/workflows/callback-safety.yml) isolates
only the traffic from A to the runner's k3s API on TCP 6443. NFS and NLM
remain reachable. Require dropped packets, the original Node UID and
`Ready=Unknown`. While that condition holds, C must fsync a new file and B
must read its contents over their original CSI mounts. Both locks must
still exclude B. Check both clients' pinned transport plans and A's open
disk images before and after the observations.

| Case | What must happen |
| --- | --- |
| Heal | Remove the API rule without moving the disks. Require the original boot, exporter Pod and Service backend on A, fresh I/O and lock exclusion. |
| Return | Fence A by cutting VM power. Verify exit and both released image locks before resetting either client. Transfer to B and verify both reclaims, grace and I/O before rebooting A. |

After healing, Node readiness can precede recovery of the k3s exec tunnel.
Poll read-only metrics on the original Pod every two seconds with a
90-second retry window. Retry only the tunnel's HTTP 502 while dialing
A's kubelet. Require the same backend and two held locks with no frozen
locks or waiters before the final handoff. Never replay lock operations
or callbacks to work around a tunnel failure.

The [return test](../ci/safety/returning.py) starts the same root image
with its CPUs paused. Through QMP it tries to attach each export image for
writing. Both attempts must fail specifically on the writer lock. An
unrelated error or a successful attachment stops the test before the guest
can run. Check that B's QEMU process has both locked images open.

Rejoin A with its original node identity and a different boot ID. Remove
the shutdown taint and check that only B has the disk label and active
backend. Require no export disks, mounts or running ArcticWolf container
on A. From both client kernels check that TCP 2049 and 4045 are reachable
on B's new Pod IP and unreachable on A's old Pod IP. Repeat the write and
read, exclusion, GRANTED and release checks with A back in the cluster.
An independent export on B remains mounted through both scenarios.

Report the time to detect the API partition separately from recovery time
after the power cut. The lab relies on a trusted hypervisor, local image
locks and a controlled boot sequence. It does not transfer an export while
the original writer is alive or establish safety for a storage provider
that lacks independent fencing. Node readiness alone cannot authorize
takeover.

### QEMU fencing provider restart

E48 in [Callback safety](../.github/workflows/callback-safety.yml) exercises
the [Go provider](../test/qemu) in a fresh process for every command. Run
`go test -race ./internal/fencehost ./internal/fencing` and
`python3 -B -m unittest discover -s ci/safety` for the local fault tests.
The VM scenario requires the disposable GitHub-hosted lab.

1. Pin A, the Service, both backing images and a scheduling-gated probe Pod
   on B. A recovery taint keeps the ordinary exporter off B. Verify a fresh
   write, peer read and lock exclusion while A is unreachable from the API.
2. Fence A by pidfd and verify both writer locks have cleared. Repeat the
   command in a new process and observe a single epoch change. Reject a
   grant before the reset decision exists.
3. Reset the pinned TCP 2049 and 4045 sockets on C and B. The supervisor
   and provider independently check the exact receipts, old socket absence
   and empty backend. Reject a stale term and an unrelated grant reference.
4. Repeat the grant and admission commands. Require one stable grant and
   only one disk attachment. The pinned probe must observe both mounts as
   read-only and read the fsynced marker. The VM itself mounts ext4 normally.
5. Reboot A with its original root. Require writer-lock denial on each
   image, the same Node UID with a new boot ID, and no exporter or disks
   on A. Check the independent control export for uninterrupted ownership,
   lock exclusion and release.

A single trusted supervisor controls QEMU and the journal on one runner.
The provider syncs its own record before acknowledging commands. An
interrupted cut or attach leaves a pending record and stops the test.
Client receipts live in each client's /run directory. This covers process
restarts, not loss of the runner, a client reboot or a hostile supervisor.

The probe has no NFS listener. The primary Service stays offline and its
hard mounts remain blocked until runner disposal. E48 cannot demonstrate
ArcticWolf recovery-only startup, reclaim or client recovery latency.
Use E47 for the separate end-to-end transfer test.

### Ordinary startup with missing reclaims

E49 is a **negative control** in [Callback safety](../.github/workflows/callback-safety.yml).
A green job means the lab reproduced unsafe behavior. It never counts as a
successful recovery. E49 uses a separate disposable runner and the normal
Deployment. It never issues or consumes an E48 recovery grant.

- Start with two exclusive locks held on C. Check exclusion from B and
  count the two locks on A. Fence A and reset both transports as in E45.
- Before attaching the disks to B, drop only C's outgoing TCP 4045
  packets to this ClusterIP before DNAT. Leave NFS, restart notices, the
  other export and B's traffic alone. Require a nonzero drop counter.
- After both notifications, write a unique marker through B's original
  CSI mount, fsync it and read it from the backing disk on B. Require
  `arcticwolfctl --json locks list` to show active grace and zero held
  locks both before and after the transaction.
- Require a single grace summary with both clients notified, zero
  reclaims and zero refusals. Verify that the original holder still has
  both descriptors open without release. Probe both locks from a fresh
  mount on B to the successor Pod IP, then check the holder again.
- Require both conflicting acquisitions to reproduce the control. Missing
  evidence, timeouts or changed behavior require investigation. Remove
  the filter on exit, verify the independent export and discard the lab.

A successful E48 checks a different boundary. Replacing the pinned probe
image with the ordinary exporter image on the same gated Pod must fail
before disk attachment. Only the original read-only probe can proceed.
The lab trusts its supervisor to control Pod mutations. A production
deployment would need to enforce the same restriction through startup
and every subsequent container restart.

### NLM server comparison

[E50](../.github/workflows/server-comparison.yml) compares Linux knfsd,
NFS-Ganesha with the VFS backend and ArcticWolf. Each matrix job has
four independent kernels. A and B are disposable Ubuntu guests. The
runner C holds both locks and guest D probes them. Both clients use the
same NFSv3 TCP CSI volume. Each server uses its native grace settings.
The workflow records the kernel, package versions and resolved image.

A and B share a floating private address across the transfer. This isolates
server behavior from Kubernetes Service routing. The fixture uses k3s for
the clients and starts servers in the guests' host networks. It does not
install alternative exporters through the Tundra chart or use the E48 grant.

1. Verify that D cannot take C's flock and POSIX lock. Pin client mounts
   and TCP sockets. Cut power to A, confirm VM exit and release of both
   image writer locks, then reset only the pinned NFS and NLM sockets.
2. Attach the original ext4 data and state images on B. Preserve the NSM
   monitor directory for the native daemons or ArcticWolf's own state and
   handle key. Move the address only after fencing.
3. Overwrite a pre-existing file with a unique marker on D's original
   CSI mount, fsync it and read it from B's disk. Avoid testing CREATE
   and SETATTR as part of the WRITE probe. Only then ask for a new lock. Require NLMv4 status 4 to establish
   that grace was still active. A timeout or missing RPC is inconclusive.
4. Match LOCK replies by TCP stream and RPC transaction ID. Retain no
   packet captures outside the runner. Check the original client and
   mount identities and both open holder descriptors through the probe.

| Case | Required observations |
| --- | --- |
| Normal | Two successful reclaims. D remains excluded on both files until C releases them, then takes both. |
| Delayed | Drop only C's TCP 4045 traffic to the floating IP through the conflict checks. Require actual drops and no successful reclaims. A fresh mount on D takes both locks before C releases them. |

A passing delayed job reproduces the loss of exclusion. It is a negative
control, never a successful recovery. The filter is removed on exit. The
test does not adjudicate late retries after removal. A change in behavior
requires reviewing the evidence.

Times start at the power cut. C measures its first verified heartbeat using
the runner monotonic clock. Peer time includes both probes and command
overhead. It is an upper bound on when both outcomes were observable,
not an exact grace duration. Compare repeated runs before drawing latency
conclusions. Run `python3 -B -m unittest discover -s ci/compare` locally
to check the evidence parser.

### ArcticWolf state backend comparison

E58 in [ArcticWolf state backends](../.github/workflows/state-backends.yml)
compares a mounted state PVC with ArcticWolf's Kubernetes `state_secret`.
This experiment runs standalone Pods. It does not change the controller,
Helm chart or the supported NFSExport API. Each cell starts a fresh
three-kernel k3s lab with client C, writer A and peer B. B also hosts the
successor in cross-node trials. The workflow resolves ArcticWolf head once
and pins the same digest for all jobs in the matrix.

Both modes move the same two QEMU disks to keep the storage fixture
constant. Only the PVC writer mounts the state disk. The Secret writer
uses a dedicated service account with get/update on one existing Secret
in its own namespace. The file handle key is separate and stable. Each
export has at most one running writer. Starting a Secret-backed server
claims ownership, so there is no running standby.

| Case | Intervention and checks |
| --- | --- |
| delete | Delete the Pod normally and start a fresh Pod on A. Check for a clean Secret handoff. |
| kill | SIGKILL the exact container on A, confirm exit 137 and replace it on A. |
| planned | Stop A, detach both disks and attach them on B before starting the successor. |
| power | Cut power to the pinned guest. Verify process exit and release of both disk locks before out-of-service handling. Reset only the two pinned NFS and NLM transports on each client. Attach on B, then reboot A without either disk and verify continued exclusion. |
| partition | Block A's API path for at least 19 seconds. Check the local freeze metric over SSH, fresh fsync and peer read, then thaw and the same owner. Never start B. |
| multi | Hold locks through two distinct Services on the same client nodes. Replace only the second exporter on A and verify both exports. The second export uses separate local-path storage. |

For Secret replacements require the same Secret UID, the original holder
marked `given back` on a clean stop or still `held` after a crash, and a
new token after startup. For every replacement require notifications to
both distinct clients, two granted reclaims and zero refusals. Keep both
original CSI mounts and descriptors open. Verify peer exclusion for flock
and fcntl before release, then acquisition of both after release. A healthy
Pod or a successful file operation alone cannot pass a case.

Each trial produces one sample. Time starts at the delete or kill request,
or at the VM power cut. The first verified
I/O is the first write, fsync and read-back sample after the old writer
was confirmed offline. Gap spans the two samples around that interruption.
Pod readiness and final grace observation are separate runner timestamps.
Measurements include scheduling, image pulls, a five-second routing init
container and any node detection or disk transfer. They do not isolate
the server's internal wait. The partition trial has no replacement.

Inspect each job log and its 14-day result artifact. Missing, failed and
mixed-attempt trials cannot pass the summary. Re-run all jobs for a new
comparison. Results apply only to this topology. A Secret claim neither
isolates storage nor prevents a disconnected writer from serving file I/O.

### State backend stability matrix

E59 extends [E58](#arcticwolf-state-backend-comparison) in the same
workflow. Trial 1 covers all six original scenarios plus the E61 scoped
variant. Subsequent trials repeat SIGKILL, planned A-to-B transfer and
both second Service restart variants. Each job uses a new lab. The
default five trials give 46 jobs including the six single-run controls.
Manual dispatch accepts 1, 5, 10 or 20 trials per backend for the
repeated scenarios.

The [summary](../ci/state/summary.py) counts verified jobs separately
from complete pairs. A pair requires one PVC and one Secret result with
the same scenario, trial number, image digest, revision, run and attempt.
Both must pass all checks, including the unchanged export in the
two-Service case. Only complete pairs contribute to timing distributions.
Setup failures, missing evidence and failed checks leave the run red.
Inspect the failing job to distinguish a lab issue from a recovery failure.

Read the individual rows alongside the nearest-rank p50, p95 and maximum.
At five or ten samples p95 equals the maximum. Independent runners can
differ in scheduling and download time. Compare Pod readiness with first
verified I/O before attributing a delay to state handoff. These samples
cannot establish a production latency bound or qualify a new default.

Run `python3 -B -m unittest discover -s ci/state` to check the matrix
and evidence rules locally.

### Multi-Service I/O stalls

E60 adds passive diagnostics to the E59 `multi` and `delete` trials.
Both replace one exporter on A. The single-Service control runs once
per backend and uses different storage from the second Service. In
`multi`, the first Service stays up and its holder records the largest
gap between verified I/O samples while the second recovers. The lab
uses NFS CSI without Tundra's conntrack agent. E60 leaves timeout
settings and existing flows unchanged.

Read the [reconnect timeline](../ci/state/reconnect.py) from the delete
request on C's monotonic clock. The per-trial JSON includes the original
and replacement Pod identities, sampled transitions and matched SYNs.

- Poll the target EndpointSlice and IPv4 TCP 2049 conntrack entries on C
  with 400 ms and 200 ms pauses respectively. Timestamps are observations
  after each read. A transition can be missed. Endpoint readiness alone
  cannot establish when kube-proxy installed the new rules.
- Capture outbound NFS SYN headers on A's TAP. Match the original Service
  and reserved port before NAT, then the observed reply tuple on the wire.
  Count retries to the old Pod after the successor endpoint was observed
  and before the first verified I/O. Report the first new SYN and the
  first observed established mapping separately. Reject reused Pod IPs,
  incomplete traces and missing successor SYNs. No packet files are saved.
- Compare peak fsync with WRITE transmissions beyond the operation count,
  major timeouts and cumulative RPC queue and round-trip time from the
  holder's mountstats. These deltas span both checkpoints. TCP SYN retries
  do not necessarily increment RPC retransmissions.

Look for late old-Pod SYNs during long gaps, then compare the first
new SYN with recovered I/O. This test measures correlation.

### Multi-Service scoped conntrack mitigation

E61 pairs each E60 `multi` baseline with a fresh `multi-scoped` lab using
the same state backend, trial number, image digest, revision, run and
attempt. The first Service remains active in both labs. Both exports
must retain their mounts and pass flock and fcntl checks, including
acquisition after release. The replacement must also pass grace checks.

- In an isolated network namespace, [check the helper](../ci/recovery/check_scope.py)
  against unanswered connections. Require five seconds on the test
  address at TCP 2049 and 120 seconds on TCP 4045 and a second address.
- In the scoped lab, install the [existing policy](../examples/conntrack/nfs_timeout.py)
  on C after both mounts are active, only for the second ClusterIP at
  TCP 2049. Leave both guests alone. Require a counter increase during
  replacement and verify removal afterwards. The baseline installs
  no policy on C. Both arms check the original 120-second host default
  and absence of a helper table for the untouched Service.
- Compare only complete policy pairs within each backend. Read the
  distribution of first verified I/O and peak fsync alongside late SYNs
  and the maximum control gap. TTL is the largest sampled remaining
  SYN_SENT lifetime for the old Pod. A five-second setting does not
  bound I/O latency. Repeated SYNs and client backoff can extend a stall.

The report flags inconclusive comparisons if the baseline never shows
a stall of at least 30 seconds with a late old-Pod SYN, or if the scoped
trials never sample a pending old-Pod mapping. The threshold is for
triage. This standalone lab evaluates the rule, not automatic discovery
or the [DaemonSet lifecycle](conntrack.md).

### Controller-managed reconnects during failover

E62 in [Callback safety](../.github/workflows/callback-safety.yml) runs
the Helm controller and conntrack DaemonSet with two locking NFSExports
in separate namespaces. Only client C runs the agent. Its reconnect set
covers both Services even though the callback allowlist covers only
the moving export. The observer reads the release's nftables table.
It never installs the manual timeout helper.

| Job | Transfer and timing origin |
| --- | --- |
| E62 planned | Cordon A and stop the ordinary exporter. Move both disks to B before the Deployment can start the replacement. Measure from the delete request. |
| E54 + E62 power loss | Run the steady-manager Standard HA path below. Measure from the QEMU power cut, including node detection, fencing checks, authorized transport resets and admission. |

The control export stays on B and uses separate local-path volumes. It
warms the exporter image on B. Keep the original E44 planned job as the
single-export comparison. Do not attribute differences in total recovery
time to the timeout alone.

1. Require an empty managed set, then the first ClusterIP and finally both
   ClusterIPs. Verify the five-second TCP 2049 rule, its OUTPUT priority
   and the original 120-second host SYN_SENT default.
2. Sample membership and counters during the move with a 500 ms pause
   between reads. Fail if either IP disappears at a sample, a counter
   drops, or the target's sampled SYN_SENT lifetime exceeds five seconds.
   A fast handshake can pass between samples. An empty `pending_s` means
   no pending lifetime was observed.
3. Require an increased shared SYN counter. Independently check that C's
   NFS and NLM sockets now reach B with new kernel cookies. Both control
   sockets must keep their original tuples and cookies. Check committed
   data, original CSI mounts, both lock reclaims, exclusion until release
   and subsequent acquisition. Inspect the control heartbeat gap and the
   `Managed transfer` log alongside each job's first verified I/O.
4. Delete the control export and require only the moving Service to
   remain. Delete the last export and require the managed set to be empty
   while the DaemonSet is still running.

### Managed reconnects on both clients

E63 repeats the E62 planned transfer and steady-manager Standard HA
power cut in fresh labs. C holds both locks. B mounts the same export
as a peer before the move and becomes the new server. The two clients
have independent Linux kernels. The [peer setup](../ci/safety/peer-agent.sh)
renders only the chart's conntrack DaemonSet and RBAC for B. It uses the
same image as C with a separate table. The controller and callback SNAT
stay on C.

Each kernel must independently pass the E62 discovery, timeout, counter,
socket and deletion checks. Compare cookies within one kernel only.
Require both control sockets on each node to stay unchanged. Check both
lock reclaims and verify that B remains excluded until C releases the
locks. The Standard HA job still requires fencing and both clients'
explicit reset receipts. The reconnect timeout cannot retire an
established transport.

B writes, fsyncs and reads back a separate sequence on its original CSI
mount every 200 ms. Require a checkpoint before the move and another
after grace and exclusion checks. C must read at least the final
checkpoint sequence written by B. The `E63 server-b` log reports B's
maximum interval between verified writes and peak fsync time. This gap
includes the sampling interval. B's monotonic clock has a different
origin from C's, so only C reports time from the transfer trigger.
The additional peer writes change the workload. Comparing E62 and E63
alone cannot establish the latency benefit of the second agent.

### Standard HA takeover

[Callback safety](../.github/workflows/callback-safety.yml) runs E51 on
three Linux kernels. A and B are QEMU guests with separate boot disks.
C holds flock and POSIX locks on a CSI mount. B is both the peer client
and the successor. Both clients use the original ClusterIP throughout.

1. Create a gated, single-run Pod from the exporter template. Keep it
   outside the Service until A is gone. Pin its UID, launch ID, spec,
   resolved configuration, signing key and both volume identities.
2. Cut power to A through the provider. Confirm process exit and both
   disk releases before applying the shutdown taint. Let the original
   ReplicaSet adopt the pinned Pod. A separate taint on B excludes normal
   Deployment replacements. Stop if adoption fails or any Pod runs early.
3. Run the [Standard HA policy](standard-ha.md) against fresh observations.
   Reserve one reset batch for the four pinned sockets. Discard the reply,
   reload the checkpoint and change leaders. Reject a stale revision, an
   old leader and a repeated reset. Verify both clients' original receipts
   and old socket absence before approval.
4. Reject a stale term and a changed image on the same Pod. Replay grant
   issuance across processes. Persist the run reservation before attaching
   both disks. Recheck the spec and remove the gate with a conditional
   patch. Change leaders again after startup. Reject duplicate admission
   both before and after this handoff.
5. Check the serving process and its container ID. Require the observed
   grace report to show both clients notified, both reclaims granted and
   zero refusals. Verify committed data, fresh post-grace I/O, both routes
   on both client kernels and unchanged CSI mounts. Require Available,
   exclusion until release, a fresh GRANTED callback and both locks free
   after release. Verify the independent export and clean up.

Report first verified holder I/O from power loss and from confirmed
fencing separately. These measurements include lab orchestration time.
E51 requires two reclaims because it controls the exact two locks.
Available alone makes no such assertion for arbitrary applications.

The supervisor controls all clients, Pod changes and initial enrollment.
Go commits subsequent decisions under the provider lock. A launch ID binds one Never-restart Pod to its
observed container. The directory lock, QEMU image locks and scheduling
gate exercise the protocol within this lab. The production controller
does not implement this admission path.

#### Interpreting node detection time

The [lab installer](../ci/setup-k3s.sh) uses k3s v1.37.3+k3s1, which
[pins Kubernetes v1.37.3-k3s1](https://github.com/k3s-io/k3s/blob/v1.37.3+k3s1/go.mod#L65).
For an established node, the [default grace period and polling interval](https://github.com/k3s-io/kubernetes/blob/v1.37.3-k3s1/pkg/controller/nodelifecycle/config/v1alpha1/defaults.go#L40-L53)
are 50 and 5 seconds. The kubelet normally renews its
[40-second Lease](https://github.com/k3s-io/kubernetes/blob/v1.37.3-k3s1/pkg/kubelet/apis/config/v1beta1/defaults.go#L149-L151)
[every quarter of its duration](https://github.com/k3s-io/kubernetes/blob/v1.37.3-k3s1/pkg/kubelet/kubelet.go#L1155-L1156).

The [node controller](https://github.com/k3s-io/kubernetes/blob/v1.37.3-k3s1/pkg/controller/nodelifecycle/node_lifecycle_controller.go#L952-L1008)
uses the time it last observed a fresh heartbeat. Power loss can occur
several seconds later. A roughly 45-second interval from power loss to
`Ready=Unknown` is plausible. Polling, cache and API delays also affect
this measurement. E51 separately checks VM exit and both disk locks before
applying the out-of-service taint. Detection time alone gives no guarantee
about fencing, Pod deletion, client I/O or lock recovery.

### Standard HA controller guards

[E52](../ci/test-standard-ha.sh) deploys the packaged manager to the
disposable k3s cluster. Verify that a disabled manager and an enabled
manager without a provider both withhold the writer. Ignore a tenant
journal. Commit an expired synthetic attempt as ManualRequired. Restart
the manager and reject a changed export without replacing the journal.

E52 tests the controller boundary. It never supplies a live fencing proof.
E51 exercises a separate QEMU provider and real client kernels. Neither
test establishes that a particular production provider enforces fencing.

### Controller-driven Standard HA takeover

[Callback safety](../.github/workflows/callback-safety.yml) runs E53 and E54
on three independent kernels per job, as in E51. Both enable Standard HA in the Helm
release and create a locking export with `spec.haMode: Standard`. The
[lab provider](../ci/safety/controller_ha.py) supplies a single-run Pod on
A and an unscheduled, gated Pod on B. No exporter Deployment is allowed.

1. Verify the manager Lease, initial serving assertion, original CSI mounts,
   both locks and a GRANTED handoff. Pin the journal UID and both volumes.
2. Enroll the attempt and withdraw the endpoint. Power off A, verify process
   exit and both disk locks, then wait for node detection and Pod removal.
3. Send versioned observations to the release namespace. Require the manager
   to consume each observation and advance exactly one revision in the
   journal and NFSExport status. The Go provider rejects local `advance`.
4. Reserve the scoped reset batch and reset both sockets on both clients.
   Discard the reply and verify the original reservation and deadline.
   E53 rolls the manager Deployment before submitting receipts. Require a
   new Pod UID and Lease holder before incrementing the journal term.
   E54 keeps the original manager, Lease holder and term through publication.
5. Reject mismatched terms, duplicate resets, workload substitution and duplicate
   admission. Supply the original receipts and verify the manager's startup
   approval before the provider attaches either disk and opens B's gate.
6. Withhold the serving assertion until both clients were notified, both
   locks reclaimed without refusals, both routes checked on each client and
   fresh post-grace I/O verified. Require the original ClusterIP and mounts,
   a new GRANTED handoff, exclusion until release and subsequent acquisition
   of both locks. Check the independent control export throughout.

E53, E54 and the E55 matrix use the [external fencing host](fencing-host.md)
with the [QEMU adapter](../ci/safety/fence_adapter.py). The supervisor
registers A and both backing IDs before the initial serving assertion.
Each command uses a new host process. The manager owns transfer decisions.
The adapter owns observations, term changes, hardware actions and launch admission.
It serializes provider calls under a directory lock and conditionally
patches the ConfigMap using its UID and resource version. A conflicting
write stops the experiment. The runner, API server and provider storage
survive this test. It does not simulate loss of the control plane or
provide a production fencing driver.

#### Reading the takeover timeline

Use **first verified I/O after power loss** for client recovery. The CSI
holder and the QEMU supervisor share the runner's monotonic clock. The
I/O gap spans the last verified sample before transfer and the first one
afterward, including sampling time. A successful write can precede or
follow the Pod Ready observation. The controller publishes the endpoint
only after further checks, including a fresh post-grace write.

The [job summary](../ci/safety/latency.py) reports cumulative and incremental
times for node detection, out-of-service handling, Pod removal, resets,
attachment, gate removal and startup. E53 also times rollout and subsequent
Lease observation. Election can overlap rollout. Journal timings start
before the observation patch and end when the lab sees consumption. They
include API calls and up to one polling interval (200 ms) between reads.
They overlap the main timeline and should not be added to it.

Both jobs include safety probes and provider checks on the critical path.
Compare repeated runs with the same images. A single pair on separate
runners cannot establish the cost of a restart or a recovery guarantee.

### Fast failure detection

E55 repeats the E54 steady-manager test with `spec.fastFailureDetection`
enabled. Both guests import the manager image from this build. The
[Go heartbeat agent](../internal/heartbeat/agent.go) runs in the writer
Pod as a [native sidecar](standard-ha.md#tundra-heartbeat-sidecar). E55
enrolls the export with Helm and impersonates the writer account to verify
patch access to its Lease and denial for another Lease and the journal.
The [provider renderer](../cmd/render-heartbeat/main.go) prepares both
writers from live objects. The lab overrides the API address before
approval so the partition reaches the sidecar. E55 checks for a running
sidecar and a fresh renewal on each writer. Only the
sidecar receives a projected token for the named Lease. The API partition
covers the guest and the exact writer Pod IP so it also works when the
network preserves the Pod source address.

- Block A's API path while preserving NFS traffic. Require heartbeat
  expiry before Kubernetes marks the node unhealthy. Verify the same
  disk owner, a fresh cross-client write and read, both locks, unchanged
  transports, no transfer checkpoint and a gated successor. Restore the
  API path and require the original writer to regain readiness.
- Cut power to A and wait for the same signal before enrolling the
  transfer. The [lab adapter](../ci/safety/fast.py) checks the pinned
  guest, pidfd exit and both image locks. The provider rechecks the
  operation, process absence and exclusive disk access under its lock.
  Only after proof verification may this disposable lab remove the disk
  label and retire the exact Pod with a UID precondition and zero grace.
  No production controller path performs these actions.
- Reuse E54 reset, admission, client and lock checks. Require a fresh
  heartbeat from B on the original Lease before publishing readiness.

Compare the power-cut-to-first-verified-I/O interval with E54 in the
same workflow. A sub-minute recovery is the experimental target. The
comparison includes both earlier detection and expedited, fenced Pod
retirement. It cannot isolate the cost of either change.

### Fast detection stability matrix

E56 aggregates independent [E55 trials](#fast-failure-detection) in
[Callback safety](../.github/workflows/callback-safety.yml). Pull requests
matching that workflow and manual runs with `trials=all` run five E55
trials alongside the other safety checks. To run only the fast detection
matrix, select **Run workflow** and choose 5, 10 or 20 trials. Each trial
uses a fresh hosted runner, three independent Linux kernels, a new pair
of disks and new CSI mounts. Up to five trials run concurrently. All
trials in a run use the same Tundra revision and resolved ArcticWolf digest.

Each trial first isolates the API path and verifies recovery on the same
writer without a transfer. It then cuts power to A and checks fenced
takeover by B. The summary reports these intervals in milliseconds.

- API partition detection starts when the lab blocks API traffic.
- Heartbeat expiry, fence verification, first verified I/O on the original
  mount, grace confirmation and export readiness start at power loss.
  The Lease runs from its last renewal, which can precede power loss.
- The transfer gap spans the two verified client samples around takeover.
  The maximum gap covers the full checkpoint window, including the API
  partition. Both include the sampler interval.

Lock recovery requires both recorded clients notified, two grants, zero
refusals, peer exclusion until release, acquisition of both locks after
release and a fresh GRANTED callback. The report counts verified outcomes
against all planned trials. A cleanup failure can leave lock recovery
verified while excluding the trial from latency statistics.

Only complete trials enter nearest-rank P50, P95 and maximum calculations.
With fewer than 20 observations P95 is the maximum. Treat the results as
observations of the disposable lab. A missing, invalid or incomplete trial
fails E56 even if other trials pass. Inspect the last recorded phase and
the corresponding job log to identify the cause. A setup failure alone
provides no lock recovery evidence.

Each trial uploads `fast-trial.json` in `fast-<attempt>-<trial>` for 14 days.
The summary checks the run, attempt, revision, image and trial ID. Use
**Re-run all jobs** to collect a new complete sample. Rerunning only
failed jobs leaves the other trials missing from the new attempt.
