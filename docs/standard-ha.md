# Standard HA for NFSv3

**Experimental lab only.** The [Go implementation](../internal/fencing/standard.go)
evaluates one transfer of a locking export after an abrupt node failure.
The shipped controller does not run it. There is no Helm or CRD switch for
automatic takeover.

Standard HA aims to restore one serving writer on the original data and
state volumes. It relies on normal NFSv3 grace and client reclaim. An
application that needs continuous lock ownership must independently
validate its state before continuing after a failure.

## What availability means

[E50](testing.md#nlm-server-comparison) observed the same behavior with
knfsd, Ganesha VFS and ArcticWolf. An existing mount could overwrite a file
while new locks still received grace denials. When the holder could not
reclaim, a peer acquired both locks after grace while the holder still had
both files open. [E49](testing.md#ordinary-startup-with-missing-reclaims)
also saw every recorded client notified and zero refusals in this case.

An ordinary exporter can accept I/O before Tundra has verified service.
Closing admission for new mounts cannot stop existing mounts. A successful
transfer reports **service availability only**. Preserve the grace summary
for diagnostics and treat lock continuity as unverified. An idle client may
have no locks to reclaim, and a missed reclaim can also yield zero grants.
No fixed grant count distinguishes these cases.

## Transfer decisions

Before an outage, enroll both volumes and the writer with a trusted
[fencing provider](fencing-provider.md). Enforce attachment and startup
controls independently of the Deployment. Track the allowed client kernels,
their boots and their mounts, including both original TCP connections.
A node heartbeat failure alone cannot establish that the old writer stopped.

Close new mount admission and freeze the operation, client plan digest,
exporter spec digest and deadline. Pin the Service, handle key, successor, PVCs, backing volumes and
previous epoch. After committing the Fence request, begin in `AwaitFence`.
Each evaluation needs a fresh provider observation and trusted evidence
for the same operation and plan. The coordinator must authenticate and
validate all individual receipts before supplying aggregate results.

| Phase | Evidence needed to advance | Next step |
| --- | --- | --- |
| AwaitFence | A is isolated across reboot, both volumes are exclusive, the old backend is gone and every client has prepared or proved absence. | Record one request to reset the pinned connections. |
| AwaitResets | Every mounted kernel confirmed both 2049 and 4045 resets and a final check found no old transports. | Request a separate ordinary startup decision for B. |
| AwaitStart | The provider reserved the approved grant for one run. The observed process matches that run, writer and workload. | Verify service on that process. |
| VerifyService | The same run is serving. Grace ended with all recorded clients notified and zero refusals. Every mounted node verified both routes to B and completed fresh post-grace I/O on the original mount. | Record Available for this attempt. |
| ManualRequired | A guard failed or the deadline expired. | Stop automatic work. Retain the fence and investigate. |

Use read-only probes for read-only exports. Reconfirm absence on enrolled
nodes without a mount. Preserve client source addresses and the original
ClusterIP, export path, handle key and persistent NSM state.

`Advance` only emits requests. Commit each phase and its request atomically
under the coordinator's current term and revision before dispatch. Recheck
authority at every effect, including storage attachment and exporter startup.
An observer may wait for pending evidence until the original deadline.
After restart reload the same attempt and retrieve existing receipts.
Never repeat an uncertain reset or extend the deadline on retry.

## Coordinator restart and leader changes

The [Go coordinator](../internal/recovery/coordinator.go) tracks a single
enrolled transfer. Every command that advances the transfer carries the
operation ID, leader term and checkpoint revision. Under the same lock,
the E51 adapter reloads the checkpoint, rejects stale versions and commits
the new phase and intent before dispatch. Each leadership change increments
both the term and revision. The provider's volume epoch is independent.

- Reserve the entire reset batch before contacting either client. If the
  reply is lost, retrieve each client's original receipt and recheck both
  sockets. Never infer success from the reservation. Missing evidence
  blocks progress. An ambiguous effect requires manual intervention.
- After a leadership change, an unused approval from the previous term
  cannot start B. A new leader can continue to observe an already reserved
  run under its original approval. It cannot issue a replacement approval
  or launch another process.
- A missing or damaged checkpoint stops the adapter. Retain the original
  fence, deadline and enrollment throughout the attempt.

E51 uses a trusted supervisor for leadership changes. It keeps the frozen
enrollment separate from the checksummed provider and coordinator snapshot.
A local directory lock, file sync, atomic rename and directory sync protect
updates on one host. The checksum detects accidental damage. This setup
assumes trusted storage without rollback. It does not implement distributed
leader election, cross-host persistence or controller failover.

## Ordinary exporter startup

The optional [StandardProvider](../internal/fencing/start.go) capability
requires a separate decision for one ordinary exporter run. The [E51 lab](testing.md#standard-ha-takeover)
exercises it with a single gated exporter. The [E48 provider](testing.md#qemu-fencing-provider-restart)
still admits only its read-only probe. If the capability is absent, keep
the successor offline.

1. Freeze `SpecDigest` before fencing. Use a lowercase SHA-256 digest with
   the `sha256:` prefix over the agreed canonical workload description.
   Include immutable image digests, commands, arguments, security settings,
   volume mappings and resolved configuration. Pin mutable dependencies by
   content. A Pod UID alone cannot detect an image change.
2. After both resets, `ApproveStart` rechecks the transfer and records the
   decision, term, proof and both digests. The decision must expire by the
   earlier of the proof expiry and the transfer deadline. Persist this
   approval in the journal before sending `GrantStandard`.
3. The provider independently verifies the current decision and live fence.
   It commits one grant and returns the same reference on exact issue retries.
   This closes the reset and recovery-only paths. Observe the grant before
   attempting startup.
4. At the storage and launch boundary, authenticate the actual writer,
   resolve both backing identities and recompute the workload digest. Assign
   a unique run ID before access. `AdmitStandard` must durably reserve this
   ID before starting the exporter. Hold exclusive authority through the
   effect. A second launch, even in the same Pod, cannot use that grant.
5. Observe both the reservation and the real process. A reservation can
   survive a crash before execution. If the outcome is unknown, stop and
   investigate. Never infer a successful launch or authorize a retry from
   a missing process. Continue checking the same authority through service
   verification.

The provider and the policy consume trusted observations. The Go checks
compare digests and identities. An adapter must define and enforce the
canonical workload representation at both collection points, authenticate
the journal and serialize decisions with revocation.

## When to intervene

- **Before startup**, keep B offline if the fence is invalid, identities
  change, a reset outcome is uncertain or a deadline expires. Check the
  provider's owner record and original client receipts.
- **After startup**, treat a changed exporter process, lost fence, incomplete
  final notification report, refused reclaim or observed lock loss as an
  incident. Existing clients may already be writing. Stop affected workloads,
  isolate writers, check committed data and reacquire locks before resuming.
  Never unfence A automatically.

`Available` and `ManualRequired` end this transfer. Neither changes the
running exporter. Further failures need a fresh assessment of the current
owner. The [policy tests](../internal/fencing/standard_test.go) exercise
these decisions without touching a cluster.

```sh
go test -race ./internal/fencing ./internal/recovery ./test/qemu
```
