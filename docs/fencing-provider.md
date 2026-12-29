# Fencing provider API

The [internal Go contract](../internal/fencing/provider.go) defines what
Tundra would need from infrastructure during [fenced recovery](fenced-recovery.md).
It has no default adapter. The controller does not call it, and installing
the chart grants no additional fencing privileges. For Standard HA,
the [external fencing host](fencing-host.md) runs the contract outside the
cluster and requires a site-specific enforcement adapter.

In [E47](testing.md#network-partition-and-returning-writer), A still served
a fresh write and a peer read while Kubernetes reported `Ready=Unknown`.
Treat that observation as a reason to investigate. A takeover requires
independent evidence that A can neither serve clients nor regain access
to the data and lock state.

The [Standard HA policy](standard-ha.md) uses the same isolation proof.
It requires independent authorization for ordinary startup. No existing
recovery grant authorizes an ordinary exporter.

## Ownership before failure

An administrator selects a trusted provider for a cluster and enrolls the
current writer and both backing volumes before exposing an export. Pin a
positive provider epoch at enrollment. Refuse automatic recovery when the
provider cannot enforce exclusive access or cannot recover its own record.

Freeze one `Operation` per transfer. Bind the export UID and generation,
Service UID and IPv4 ClusterIP, export path and handle key digest, source
Pod IP, and both writers' Node, instance and Pod identities. Each volume
needs both the claim UID and the actual backing identity in the provider's
namespace. A new PVC pointing to the old disk must not start a new ownership
history. Resolve aliases and serialize competing operations on either disk,
even across different exports.

Three values have different lifetimes.

| Value | Authority | Meaning |
| --- | --- | --- |
| Operation ID | Recovery coordinator | Stable across retries and leader changes for one frozen transfer. |
| Previous epoch | Infrastructure provider | Compare with the durable owner record. Reserve exactly the next epoch once for both volumes. |
| Decision reference and term | Recovery journal | Identify the authorized action of a particular leader. A new leader cannot re-sign an earlier command. |

## Calls during recovery

A successful command acknowledges receipt. For each step, require a fresh
`Observe` result before acting on the infrastructure state.

| Call | Provider responsibility | What the coordinator can do next |
| --- | --- | --- |
| `Fence(ctx, request)` | Authenticate the issuer and independently resolve the current Fence decision. Check the enrolled owner and epoch, reserve the next epoch and isolate A across reboot. Withhold access from B. | Observe the same operation. No reset or attachment yet. |
| `Observe(ctx, operation)` | Read current isolation, both storage guarantees, proof identity and expiry, and any committed grant or run reservation. No side effects. | With a valid proof and no grant, proceed through Prepare and Reset subject to the client checks. |
| `GrantRecovery(ctx, request)` | Recheck the live proof and resolve the separate journal decision for the exact plan, term and pinned B. Commit at most one recovery grant. | Observe the grant. Allow only B to attach and start in restricted recovery mode through an enforcing admission point. |

The coordinator commits the second decision only after admission is closed,
the old backend is gone, all enrolled members have supplied matching
receipts or verified absence, and both old transports are gone on every
mounted client. If the provider cannot independently resolve this decision,
it must refuse the grant. A caller-supplied plan digest alone proves nothing.

The [checks](../internal/fencing/checks.go) compare values locally. Supply
the independently authenticated journal entry as the approved request and
use a trusted clock. An opaque reference supplies no authentication. Guard
the check and its effect against concurrent elections, revocation and
ownership changes. A cached successful check cannot authorize a later action.

- Use `FenceRequest.Check` before reserving ownership. Partial infrastructure
  progress leaves B offline.
- Use `Status.CheckReset` before a reset, alongside the agent's term, phase,
  enrollment and socket checks. Never replay a reset with an unknown outcome.
- Use `Status.CheckGrant` inside the provider's commit path for new grants.
  A grant cannot outlive its proof or decision.
- Use `Status.CheckStart` with the actual authenticated writer and grant
  reference on every recovery start, including a container restart in the
  same Pod. Revalidate the actual volumes and enforce access at attachment.
  Opening normal service still requires the separate server recovery checks.

## Standard HA capability

[Ordinary startup](standard-ha.md#ordinary-exporter-startup) uses the optional
`StandardProvider` interface. Its decision and grant are distinct from
`GrantRecovery`. Serialize both paths on one durable ownership record.
Reject a second grant type even after the first expires.

| Provider call | Required checks and effect |
| --- | --- |
| `GrantStandard` | Resolve the current ordinary approval independently. Use `Status.IssueStandard` on a fresh snapshot and persist the grant before replying. |
| `Observe` | Revalidate a committed ordinary grant with `Status.CheckStandard`. Return an error on revocation. Preserve the original record. |
| `AdmitStandard` | Resolve the current approval again. Run `Status.ReserveStandard` with trusted launch evidence, commit the reservation and allow only that launch. |

The helpers only update or validate a snapshot. Keep the authority lock
across validation, durable commit and the corresponding effect. Discard
uncommitted snapshots on errors. If admission times out, observe the
original reservation and the process independently. A repeated admission
fails even for the same run ID.

## Failure and retry rules

| Result | Required behavior |
| --- | --- |
| `ErrPending` | Evidence is incomplete. Keep admission closed and poll the same operation until the original deadline. |
| `ErrConflict` | Stop on a stale decision, different operation or ownership conflict. Never advance the epoch to force a retry. |
| `ErrDenied` | Stop on invalid, expired, unsupported or unauthorized work. |
| Timeout, cancellation, other error | Discard the entire result. The command may have committed. Observe the original operation before any retry. |

Persist ownership, operation identity, committed decisions and the grant
before acknowledging them. Exact duplicates cannot repeat an effect,
extend a deadline or mint a new grant. A provider restart must recover the
record and recheck live infrastructure. A missing record, uncertain isolation
or an unavailable authority keeps both new work and startup blocked.
Expiry stops authorization. It never releases the fence or restores A.

There is no automatic unfence or rollback. Safe handback requires a separate transfer with evidence that
the current writer has been excluded.

## Adapter validation

Run `go test -race ./internal/fencing`. The test adapter reconstructs one
provider record from JSON, simulates lost responses and concurrent requests,
and checks stale commands and expired grants. It models neither durable
infrastructure nor an actual provider process crash.

[E48](testing.md#qemu-fencing-provider-restart) exercises the Go interface
against two QEMU guests. Its lab-only adapter pins a gated read-only Pod
before the outage and reloads both records on each command. The probe
verifies storage admission without authorizing a normal NFS exporter.

A future Harvester or KubeVirt adapter would need to prove that the old
instance cannot return to service and that the storage layer rejects a
second writer for **each** disk. A storage-only adapter would also need
an independent way to isolate client traffic. Repeat E47 against the real
enforcement points, including provider restarts and delayed requests,
before enabling a controller integration.
