# Fencing-aware recovery for NFSv3 exports

For ordinary NFSv3 recovery, see the [Standard HA policy](standard-ha.md).
The proposal below explores stronger per-lock guarantees and requires
additional server support. Tundra does not implement this protocol.
This proposal covers an abrupt loss of a locking exporter on node A and
a replacement on node B. It adds no CRD, Helm switch, CSI driver change or
permission to reset host sockets. Planned maintenance and ordinary
reconnects keep their existing procedures.

## Decision

Require an infrastructure provider to exclude the old writer, every enrolled
client kernel to account for its old transports, and the replacement server
to verify lock recovery before it accepts ordinary work. **One missing client
blocks the transfer.** An outage is preferable to two applications believing
they hold the same exclusive lock.

After fencing, reset stale TCP connections to **both** NFS port 2049
and NLM port 4045. In the [E45 experiment](testing.md#fenced-transport-recovery),
the holder on node C and the peer on B kept their original CSI mounts
across the power cut. The three nodes ran independent Linux kernels.

| Reset on both clients | Locks reclaimed | First verified holder I/O after power loss |
| --- | --- | --- |
| [Neither, E44 control](https://github.com/Vicente-Cheng/Tundra/actions/runs/51521704550/job/159226883487) | 0/2 | Unverified |
| [2049 only](https://github.com/Vicente-Cheng/Tundra/actions/runs/51521704550/job/159226883528) | 0/2 | Unverified |
| [4045 only](https://github.com/Vicente-Cheng/Tundra/actions/runs/51521704550/job/159226883642) | 2/2 | 190.84 s |
| [2049 and 4045](https://github.com/Vicente-Cheng/Tundra/actions/runs/51521704550/job/159226883643) | 2/2 | 69.00 s |

Both failed cases notified both clients and reported zero refusals. A fresh
peer acquired both locks before release. With 4045 alone, the subsequent
peer read took another 328 seconds by log timestamps. Each row is one
observation. The times include failure detection and disk transfer. They
do not set a timeout or predict production latency.

## What must exist before the first mount

Start with one IPv4 ClusterIP per export, dedicated data and state volumes,
and a fixed set of trusted Linux nodes mounting through the NFS CSI driver.
Require preserved source addresses and one identifiable connection per port
per mounted kernel. Exclude external mounts, shared backends, ambiguous
NAT, multiple connections per port and an exporter node that is itself a
required client of the failed export. The first implementation may block
on a perfectly healthy but idle mount with a missing socket.

| Participant | Responsibility |
| --- | --- |
| Infrastructure fencing provider | Enforce exclusive ownership across both volumes and isolate the previous server from clients, including after reboot. Only this provider can attest to fencing. |
| Tundra recovery coordinator | Serialize attempts per export, freeze membership, validate evidence, dispatch work and persist progress. It cannot attest to fencing or reset a remote socket directly. |
| Agent on each enrolled node | Track local mount and transport identities before loss. Act only on its own authenticated request and return its own result. |
| Exporter and storage admission controls | Prevent premature attachment or startup. Allow reclaims separately from normal requests and enforce the current ownership generation. |

The [fencing provider API](fencing-provider.md) defines the infrastructure
contract for these checks. It has no production adapter. Today's [reconciler](../internal/controller/nfsexport_controller.go)
applies a single-replica Deployment. Kubernetes can replace a Pod independently.
`Recreate`, a finalizer, a readiness probe or a late scale-to-zero cannot
enforce this ordering. Install a scheduling gate on every replacement Pod
at creation and restrict its removal to the coordinator. The storage provider
must independently deny attachment to a successor without an explicit grant.
Every exporter start, including a container restart in the same Pod, must
validate its grant before accessing either volume or serving. Reject enrollment
if any of these controls can be bypassed.

### Account for every client

An administrator enrolls a closed set of nodes before granting network
access. Record each node UID, boot ID and authenticated agent identity.
Enforce the allowlist at the network boundary, including direct Pod IP paths.
Require a managed mount path that registers intent before mounting and bars
new mounts and remounts during recovery. Existing static CSI examples do
not provide this admission control.

Agents continuously record the export UID, mount identity, local network
namespace, Service address and original backend. For each established
transport retain the original and reply conntrack tuples and kernel socket
cookie. Keep raw socket details local. An agent restart without the previous
record invalidates automatic recovery.

The coordinator freezes the **entire allowed set**, including nodes with
no current workload. Each must account for its mounts or prove continuous
absence of a mount under enforced admission, with no outstanding server
state. Require the exporter to persist client registrations outside the
failed node and make them available before transfer without attaching
the volumes to B. Reconcile the frozen set against those registrations.
Unknown contacts, missing records, unmonitored intervals, a reboot, a
new mount or an unreachable member block progress. Never shrink the set
after a timeout. Pod lists, CSI registration,
current sockets and NSM contacts each give only a partial view.

## Recovery protocol

Use a durable operation record in an administrator-controlled namespace.
The record needs three groups of fields. Their storage format remains open.

- **Identity** includes the cluster, NFSExport UID and generation, Service UID
  and ClusterIP, export path, handle key digest, both PVC UIDs and backing
  volume IDs, old Pod UID and IP, old node UID and provider instance ID.
- **Attempt** includes a unique operation ID, a monotonically increasing
  provider epoch, frozen member identities, phase, deadline and immutable
  plan digest. Pin the replacement node and Pod before authorizing startup.
- **Evidence** includes a provider proof reference and per-member results
  for preparation, reset and verification. Bind each result to the attempt,
  phase, node UID and boot ID. Preparation returns a local plan digest.
  Subsequent replies must also identify the frozen combined plan. Keep
  credentials and raw file handles out of status, events and logs.

Use resource-version preconditions for phase changes. The provider must
reject stale epochs even after controller failover or object recreation.
The controller's leader lease only coordinates work within Kubernetes.
Issue separate authorizations scoped to each participant and phase.
The provider must reject attachment until the coordinator has recorded
all reset receipts and bound the grant to B. Keep the export unavailable
during this process.

| Phase | Required evidence before advancing |
| --- | --- |
| **Hold** | Close mount admission, freeze membership and withhold successor grants. Record the last known healthy identities. Mark the export unavailable. |
| **Fence** | Verify a current provider proof for this attempt, old instance and both volumes. Confirm the old server cannot serve or regain access. Then remove the old Pod and require no active backend or scheduled successor. |
| **Prepare** | Every member authenticates the request, validates its boot, mounts and pinned transports, and reports a node-local plan digest or a verified absence. Freeze the combined plan. No resets yet. |
| **Reset** | Authorize only the frozen plan. Require every member's matching completion and a final check for surviving old transports. Only then release the scheduling gate for the chosen Pod on B and authorize attachment. |
| **Reclaim** | Start one successor on B in restricted mode on the original volumes with the same handle key and ClusterIP. Verify the new route from each client, enable restart notifications and account for all outstanding locks. |
| **Resume** | Require the server's complete recovery evidence and all members' route acknowledgements. Authorize ordinary traffic for existing mounts. Verify data access on each client, then reopen mount admission and publish Ready. |

Node heartbeat loss, a taint, a deleted Pod, an empty EndpointSlice and a
detached VolumeAttachment can prompt investigation. None proves exclusion
of the old writer. The provider must retain exclusion until an explicit
handover. An expired proof cannot return ownership to A. If the old writer
cannot be isolated, B stays offline and the coordinator reports that A may
still be serving.

### Dispatch and reset

The coordinator publishes one work item per member and phase. Agents watch
their assignments and relist after disconnects. On a notification, the agent
must read the current operation and validate the provider proof, phase,
deadline, node identity and authorization before acting. Use a
node-authenticated channel with per-node authorization for replies. A shared
DaemonSet ServiceAccount with write access to every acknowledgement would
allow one node to impersonate the rest. Export authors cannot issue commands,
supply socket selectors or approve recovery.

Recheck both conntrack tuples, old backend, local mount and socket cookies
immediately before execution. Destroy only the selected established sockets
using the exact tuple and cookie, as in the [E45 helper](../ci/safety/transport.py).
Require kernel acknowledgement and absence of each old cookie. Leave unrelated
exports, global conntrack state, mount options and callback ports alone.
Block on a changed cookie or a new route to A. Never retarget a retry to a
different socket.

Persist intent before execution and a receipt after each acknowledgement.
A duplicate request returns the saved receipt. A crash between
execution and durable acknowledgement leaves an unknown outcome. Stop there.
A missing socket alone cannot prove success. Withhold attachment and prevent
a later attempt from starting until all dispatched work is accounted for
or explicitly revoked and drained. Resets across clients cannot be rolled
back atomically.

### Separate lock recovery from normal service

[Locking Services](locking.md#nfsv3-locking) publish addresses before Pod
readiness. ArcticWolf sends notifications at startup. Hiding all routes
until Ready would also prevent reclaims. Conversely, clearing
`status.endpoint` cannot stop clients that already mounted the ClusterIP.

Require a server-enforced recovery mode before the first listener opens.
Permit only the RPCs needed to restore the registered clients and their old
locks. Keep ordinary file access, new lock grants and queued handoffs closed.
Before starting grace or notifying clients, have each mounted node probe
both ports through the original ClusterIP and confirm that the reply tuples
point to B's new Pod IP. Nodes without a mount must reconfirm absence.
The existing three-second delay cannot acknowledge route convergence.
The [callback agent](../internal/conntrack/bindings.go) depends on Ready,
so a successful GRANTED handoff belongs in post-recovery validation.

The server needs durable evidence of outstanding lock ownership at failure
and a way to compare reclaims by client, owner, file, range and lock mode.
This entails recording grants before acknowledging them and accounting for
unlocks, conversions and requests whose replies may have been lost.
Require an exact match, no unresolved in-flight changes and no refusals.
A notification count or a total of two grants cannot establish this for a
general workload. The [ArcticWolf version used in E45](https://github.com/polrstorage/arcticwolf/blob/2fd647d937ba0d0f5a22f274d9e4d5f3ba77ebda/README.md#L139-L147)
documents that late clients can lose locks silently. If grace ends with
incomplete evidence, the server must continue to block ordinary traffic.
Opening access requires explicit authorization for this epoch, even after
a successful reclaim. This requires upstream support. Reading logs after
grace ends is too late to enforce it.

After authorizing existing mounts, check a fresh operation on each original
mount using a reserved probe location or a workload-provided check. Respect
read-only exports. Record each client's time separately. A failed probe
leaves new admissions closed and reports degraded service. Existing clients
may already be issuing I/O. Never switch back to A automatically.

## Failure handling and rollout

On lost authority, an identity mismatch, a missing acknowledgement or an
expired phase deadline, stop advancing. Report the operation ID, phase,
reason, missing members and last confirmed ownership. Keep the admission
controls in place across controller restarts, upgrades and export deletion.
A new leader reloads the durable record and revalidates evidence before
resuming. A timeout never grants permission to proceed.

If evidence is irrecoverable, an operator must isolate writers, stop affected
workloads, account for outstanding requests and drain or fence every old
client before starting a new ownership epoch. Preserve both volumes and
the handle key. A cold remount requires application-level consistency checks
and reacquisition of locks. It cannot claim transparent recovery.

For example, if C confirms both resets and B loses its acknowledgement,
the coordinator records the attempt as blocked in Reset with B outstanding.
It may retrieve the original receipt from B. It cannot accept C's receipt
for B, retry against B's latest connections, or release the scheduling gate.
Expose the phase and reason on the export and keep detailed evidence in the
restricted operation record.

### Replay the coordinator simulation

From the repository root, use the [standalone Go model](../test/recovery/)
to inspect the decisions for one recovery attempt. The command prints six
synthetic traces and never contacts a cluster, resets sockets or attaches
storage. The tests also run under the existing `go test ./...` CI step.

```sh
go run ./test/recovery
go test -v ./test/recovery
```

B and C have mounts. D is enrolled but has verified absence, so it must
reply without receiving a reset. The trace lists decisions in order. A
reset decision records authorization only. The model still requires a
separate receipt for both ports and a final check for old connections.

| Scenario | Last phase | Result |
| --- | --- | --- |
| Offline member | Prepare | The deadline expires without authorizing resets. |
| Impersonation | Prepare | C's reply claiming to be B is rejected. B can still reply. |
| Lost receipt | Reset | The replacement leader cannot prove completion. Attachment stays blocked. |
| Partial reset | Reset | An NFS receipt without an NLM receipt stops the attempt. |
| Wrong lock | Reclaim | The grant count matches but the owner differs. Ordinary traffic stays closed. |
| Restart and replay | Ready | The new leader reuses the journal and ignores a duplicate. All checks pass. |

The command shares an in-memory journal across leader changes. The model
uses logical ticks and treats sender identity, fencing proof, registrations,
route probes and lock inventory as trusted inputs. A delayed valid receipt
can arrive while the attempt is waiting. Once blocked, the attempt is terminal.

### Test process crashes on Linux

Run the journal tests from the repository root. They need a local filesystem
that supports directory locks, atomic rename and fsync. No cluster or
privileged access is required.

```sh
go test -count=1 -v -run '^TestJournal' ./test/recovery
```

The test starts a child coordinator and kills it with SIGKILL. A new leader
reads the same attempt from disk, increments the term and keeps the original
deadline. A file records which simulated resets ran. Only the test reads
that file. The coordinator needs the original node receipts even when
a fresh observation shows that all old connections are gone.

| Crash point | What the new leader can do |
| --- | --- |
| Intent synced to a temporary file, before rename | Stay in Prepare. Accept the last preparation again and commit the first reset batch. |
| Intent committed, before execution | Wait in Reset. The new leader cannot tell whether the batch ran. |
| Both resets executed, B has no saved receipt | Keep C and D's replies. Never repeat the reset or authorize attachment. Block at the original deadline. |
| B saved its receipt, coordinator update still staged | Reject an old epoch. Accept the saved reply and recheck the transports before attachment. |
| Coordinator committed B's receipt | Revalidate the fence and transports. A duplicate reply produces no further action. |

The last two cases continue through grace, lock checks and client I/O to
Ready with valid proof. A separate case expires the proof before attachment
and verifies that the coordinator stops.

The test journal stores one checksummed snapshot per attempt in a private
directory. Each writer locks the directory, reloads the snapshot and checks
the term and revision. It syncs a new file, renames it and syncs the directory
before returning any new decisions. Restart ignores unfinished files and
fails on a missing, damaged or mismatched journal. These tests cover process
loss on one host. They do not establish power-loss durability, rollback
protection, distributed leadership or real node authentication.

### Test authenticated dispatch on Linux

Run the provider and agent simulations against the same local journal.

```sh
go test -count=1 -v -run '^TestAuth' ./test/recovery
```

A leader can lose authority after sending a command. Each simulated receiver
locks the journal directory, reloads the current term and checks the signed
command before recording an effect. The journal marks where each term's
decisions begin. Even the new leader cannot authorize an earlier decision
by signing it again.

The fixture pins separate ephemeral Ed25519 keys for the provider, each
leader term and each enrolled agent. The receiver selects the verification
key from those pins. The tests exercise three kinds of signed messages.

| Message | Receiver checks |
| --- | --- |
| Provider proof | Compare the signed proof to live provider state. Verify the epoch, isolation, both volumes and expiry. |
| Reset or attachment grant | Require a current decision for this attempt, term, phase, plan, action and target. Check the grant expiry and original phase deadline at execution. |
| Node receipt | Look up the enrolled key and validate the boot, plan, phase and result. A peer cannot acknowledge another node's work. |

An agent checks its local mount and socket plan before a reset. Duplicate
delivery returns its saved receipt. The provider requires a complete set
of validated reset receipts in the journal and rechecks transport absence
before attachment. Tests count effects at each receiver so that a rejection
after execution fails the test.

An unexecuted command from a previous leader must stop. An original signed
receipt for work already completed can still arrive after the election
while the attempt remains valid. This lets the new leader authorize
attachment after collecting the remaining evidence without repeating a reset.

These tests simulate one attempt on one host. They assume trusted enrollment,
a logical clock, live provider observations and a local lock shared with
elections. They do not provision real credentials, model agent restarts or
enforce fencing across machines. No host socket or volume is changed.

### Multi-node fault injection

The [E46 lab](testing.md#interrupted-transfers-and-missing-receipts)
interrupts transfer workers, drops a reset acknowledgement and checks
scheduler behavior before disk attachment. It also exercises tuple reuse
in a separate network namespace and keeps a second export mounted.

The [E47 lab](testing.md#network-partition-and-returning-writer) checks
that the original writer can still serve after losing API connectivity.
It tests recovery without transfer and a separate power-fenced takeover
with a controlled reboot of the old guest.

### ArcticWolf startup requirements

The [E48 provider](testing.md#qemu-fencing-provider-restart) authorizes
only a read-only probe. The [E49 negative control](testing.md#ordinary-startup-with-missing-reclaims)
tests what would happen if the ordinary exporter were started instead.

[ArcticWolf's Service check](https://github.com/polrstorage/arcticwolf/blob/03f2257ac8a6c67f768734c1c40a5085a216a299/src/nlm/routed.rs#L17-L78)
tries 16 consecutive replies from the server node. Notifications can
proceed after 15 seconds even without those replies. The listeners already
serve requests during the wait. The [grace clock](https://github.com/polrstorage/arcticwolf/blob/03f2257ac8a6c67f768734c1c40a5085a216a299/src/locks/grace.rs#L1-L45)
can expire with missing reclaims. Keep the ordinary image out of the
recovery path until the server enforces the following sequence.

1. Start restricted before opening any listener and bind the grant to
   this operation, epoch and instance. Reject stale grants on restart.
2. Wait for explicit route authorization from the coordinator before
   notifying clients. Account for each outstanding lock by identity.
3. Stay restricted on missing evidence or timeout, including after grace.
   Accept a separate resume authorization only after complete recovery.

### Next validation steps

1. Verify the same isolation and exclusive disk ownership with an external
   fencing provider, including stale grants after a provider restart.
2. With server support, withhold one reclaim beyond grace and try a conflicting
   lock from a fresh client throughout recovery. Require continued exclusion.
   On success verify committed data, each original client's I/O, both lock
   types before and after release, a new callback and cleanup. Report timings
   from power loss and from fencing separately over repeated runs.

Do not enable automatic resets in the shipped agent until the provider,
mount admission and server guarantees above have all been demonstrated.
