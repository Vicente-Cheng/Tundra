# Standard HA for NFSv3

**Policy model only.** The [Go implementation](../internal/fencing/standard.go)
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

Close new mount admission and freeze the operation, client plan digest and
deadline. Pin the Service, handle key, successor, PVCs, backing volumes and
previous epoch. After committing the Fence request, begin in `AwaitFence`.
Each evaluation needs a fresh provider observation and trusted evidence
for the same operation and plan. The coordinator must authenticate and
validate all individual receipts before supplying aggregate results.

| Phase | Evidence needed to advance | Next step |
| --- | --- | --- |
| AwaitFence | A is isolated across reboot, both volumes are exclusive, the old backend is gone and every client has prepared or proved absence. | Record one request to reset the pinned connections. |
| AwaitResets | Every mounted kernel confirmed both 2049 and 4045 resets and a final check found no old transports. | Request a separate ordinary startup decision for B. |
| AwaitStart | B started under that independently enforced decision with the same proof and plan. | Pin the start reference and exporter process identity. |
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

The current provider has no ordinary start operation. Its `GrantRecovery`
and [E48 probe](testing.md#qemu-fencing-provider-restart) remain restricted.
A production adapter must serialize a separate ordinary start decision
against revocation and competing grants and independently enforce it for
the exact writer and both volumes. The policy rejects a conflicting
recovery grant. It assumes the coordinator verified the start reference
against the operation and current authority. A string alone proves nothing.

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
go test -race -run '^TestStandard' ./internal/fencing
```
