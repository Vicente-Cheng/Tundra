# External fencing host for Standard HA

**Experimental.** [tundra-fence](../cmd/tundra-fence/main.go) runs a
single Standard HA transfer on an independent Linux authority host.
It provides durable reservations, checks the manager's journal and calls
a trusted site executable for physical fencing, client resets and writer
admission. Helm does not install it. The only adapter in this repository
is for [disposable QEMU tests](testing.md#controller-driven-standard-ha-takeover).
The optional [Go supervisor](#supervise-a-transfer) automates the transfer
on that host. The site must provide the adapter, authorization and facts.

## Trust boundary

- Use one authority host per storage domain with a private local filesystem
  supporting `flock`, atomic rename, file and directory fsync. The authority
  must survive loss of either writer. Keep all exports that can share a disk
  under a single root. Protect that root against deletion, rollback and
  use by another authority. Never use an exported volume for host state.
- Only the trusted supervisor may select the binary, arguments, directory,
  adapter, environment, working directory, PATH and kubeconfig. Use a
  dedicated OS account and protect every ancestor directory. The caller
  has infrastructure privileges. Never expose this CLI to tenants, a
  webhook, an NFSExport or an unauthenticated job queue.
- Use a protected release namespace and a dedicated kubectl identity with
  `get` and `patch` on the named journal ConfigMap. The site handles
  initial journal creation, client enrollment, writer preparation, leadership
  and ongoing [serving assertions](standard-ha.md#provider-journal). Serialize
  these writes with the host. Neither heartbeat expiry nor a missing node
  proves that the old writer has stopped.
- The site must enforce ownership at the hypervisor, network, storage and
  launch boundaries. Resolve immutable identities and aliases, reject stale
  epochs and prevent alternate writers, including after reboot. Verify the
  current decision, both volumes and exact launch at the point of effect.
  A positive adapter reply is trusted infrastructure testimony. A malicious
  adapter can lie. The challenge only prevents accidental reply reuse.

## Provision before failure

Build the host with `go build -o bin/tundra-fence ./cmd/tundra-fence`.
Create a private root and an empty transfer directory immediately below
it, both owned by the host account with mode 0700. Use one transfer
directory per attempt. The site executable must be a regular executable
owned by root or the host account with no group or other write access.

Before publishing the initial writer, the administrator records its
independently verified identities in `<root>/owners.json`. The map key is
the export UID. Use the same canonical volume IDs across all entries.
For example, the following record uses illustrative IDs.

```json
{
  "export-uid": {
    "ProviderID": "site-a",
    "ClusterID": "cluster-uid",
    "JournalUID": "configmap-uid",
    "Source": {"NodeUID": "node-uid", "InstanceID": "instance-id", "PodUID": "pod-uid"},
    "Data": {"ClaimUID": "data-uid", "VolumeID": "disk-one"},
    "State": {"ClaimUID": "state-uid", "VolumeID": "disk-two"},
    "PreviousEpoch": 1,
    "Reservation": ""
  }
}
```

The host reserves the pair together by filling `Reservation` on enrollment.
It checks all other entries for overlapping claims or backing IDs.
Preserve every reservation during registry updates. All registry writers
must hold the root directory lock, followed by the transfer directory lock
when updating both. Publish files by synced temporary write, rename and
directory sync. An interrupted commit can require manual intervention.

## Drive a transfer

After independently deciding to isolate A, the trusted site writes
`<dir>/journal.json` under the same locks. Freeze the following fields
before submitting any command. Use Go field names and RFC 3339 timestamps.

| Field | Required contents |
| --- | --- |
| `Fence` | Committed [FenceRequest](../internal/fencing/provider.go) with the full pinned operation, original deadline, reference and term |
| `PlanDigest` | SHA-256 of the frozen reset plan, 64 lowercase hex characters |
| `SpecDigest` | SHA-256 of the effective approved workload, prefixed with `sha256:` |
| `RunID` | Unique, preallocated successor launch identity |
| `JournalUID` | UID of the existing `tundra-ha-<export UID>` ConfigMap |

The host reads the file independently of standard input. It checks the
reservation on every subsequent invocation and persists provider progress in
`<dir>/provider.json`. The manager advances the ConfigMap checkpoint. Use
the same site-controlled arguments for every command. Choose either the
one-shot commands below or the [supervisor](#supervise-a-transfer).

```sh
dir=/var/lib/tundra-fence/transfer-01
jq '.Fence.Operation' "$dir/journal.json" |
  bin/tundra-fence --dir "$dir" --adapter /opt/site/bin/nfs-fence \
    --namespace tundra-system observe
```

| Command | JSON on stdin | Effect |
| --- | --- | --- |
| `enroll` | Operation | Check owner, reserve both volumes and initialize the checkpoint |
| `fence` | FenceRequest | Persist the next epoch and pending cut, then isolate A |
| `observe` | Operation | Return current Status after fresh site verification |
| `checkpoint` | `{}` | Return the synchronized checkpoint |
| `elect` | `{"Version": ...}` | Advance the term after a verified leadership change |
| `reset-standard` | `{"Version": ...}` | Reserve the manager's one reset intent and dispatch the batch |
| `grant-standard` | `{"Version": ..., "Request": ...}` | Verify receipts and commit the exact StandardRequest approved by the manager |
| `admit-standard` | `{"Version": ..., "Start": ...}` | Persist one StandardStart reservation before attachment and launch |

Use [the coordinator sequence](standard-ha.md#transfer-decisions) between
commands. Each invocation has a three-minute execution budget after locking.
Exit 2 indicates denial or conflict. Treat every other nonzero exit or timeout
as an unknown outcome. Stop and inspect the original records and actual
infrastructure. Never replay an uncertain reset or launch. Missing records,
expired authority, lost isolation or a pending effect block new admission.
There is no automatic unfence, handback or second transfer.

## Supervise a transfer

Run one process per private directory on the independent authority host.
The supervisor needs the same privileges and protected inputs as the CLI.
It holds `.authority.lock` for its lifetime to exclude other supervisors
and one-shot commands. Keep this file in place across restarts.

```sh
go build -o bin/tundra-supervisor ./cmd/tundra-supervisor
bin/tundra-supervisor --dir /var/lib/tundra-fence/transfer-01 \
  --adapter /opt/site/bin/nfs-fence --namespace tundra-system
```

The process can start before the outage. It waits for the site's atomic
publication of `journal.json`. Publishing this file authorizes enrollment.
Never generate it solely from missed heartbeats. After enrollment, the
site reports independent observations in `<dir>/evidence.json` using
the same atomic publication rules. Use the exact checkpoint `Version`,
the time the facts were observed and a
[StandardView](../internal/fencing/standard.go). For example, after verifying
the manager has withdrawn the endpoint and writer admission is closed,
construct the initial report from the enrolled checkpoint.

```sh
jq --arg at "$observed_at" '{
  Version: .Version, ObservedAt: $at,
  View: (.Transfer | {Operation, PlanDigest, SpecDigest, AdmissionClosed: true})
}' checkpoint.json
```

Use UTC RFC 3339 timestamps and synchronized clocks. Reports must be less
than 30 seconds old. Keep all identity fields and positive prerequisites
in each subsequent report. Recheck them before publishing.

| Checkpoint | Site evidence and supervisor behavior |
| --- | --- |
| AwaitFence | Confirm admission closure as above. Go issues the authorized cut. After verifying the exact proof and continued isolation, retire A and prepare the frozen client plan. Replace the report at the same revision with `BackendGone` and `ClientsPrepared` true. |
| AwaitResets | Go reserves and dispatches once. With `ResetsReserved` true, verify every receipt and old socket removal. Report `ResetsConfirmed` and `OldTransportsGone` true. Go independently queries the adapter for receipts. |
| AwaitStart | Refresh those facts at the new version. Go obtains the approved grant and publishes its status. Only after the manager pins `StartRef` may Go admit the reserved run. |
| AwaitStart with a pinned grant | After launch verify the exact live run and report `Start` with all [StandardRun](../internal/fencing/standard.go) identities and serving state. Leave `Grace` absent. |
| VerifyService | Verify the original run, routes and fresh post-grace I/O. Include the final grace counters, `RoutesVerified`, `PostGraceIO` and any observed lock loss. |
| Available | The supervisor exits successfully. The site must continue to verify and publish fresh `serving.json` for that exact container. |

Go reads live provider status under lock, preserves the observation time and
conditionally publishes one observation per revision. The manager alone
advances the policy. An older revision in the same term waits for replacement.
The supervisor never overwrites a pending observation or elects a leader.
Stop it before an independently authorized leadership change.

SIGTERM requests a stop between transactions. On interruption, inspect
the original files, manager journal and physical state before restarting
with identical arguments. A reserved reset requires independent receipts
even if no reply arrived. A pending cut or launch, stale evidence, API
error or conflicting decision stops progress. Keep admission closed and
investigate. Never clear reservations or retry an ambiguous effect.
See [E57](testing.md#external-supervisor-restart) for the QEMU crash test.

## Site adapter protocol

The host invokes the configured executable directly with one action argument
and a [JSON request](../internal/fencehost/adapter.go) on stdin. It passes
`Protocol` (`tundra.fencing/v1`), `Action`, a fresh `Challenge`, `Epoch`,
`Enrollment`, `Checkpoint` and `Status`. The epoch is the original value for
`owner` and the next value thereafter. File descriptors 3 and 4 hold the
transfer and root directory locks. Retain them through the synchronous
effect. Do not let background processes inherit the locks.

Return one JSON object on stdout, at most 64 KiB. Send diagnostics to
stderr. An empty success response fails. Echo `Protocol`, `Action` and
`Challenge`. Report the verified `Epoch`, `SourceInstance`, `DataID`,
`StateID`, `Result` and `RunID` (empty except for running results).
All actions after `owner` must establish and report `SourceIsolated`,
`DataExclusive` and `StateExclusive` as true. Fail without a positive
response if any required fact is uncertain. Exit 42 signals denial.

| Action | Result | Independent verification required |
| --- | --- | --- |
| `owner` | `enrolled` | Original writer and both registered backing identities match the enrolled epoch |
| `cut` | `detached` | Exclude A from clients and both disks across reboot, withhold both disks from B |
| `detached` | `detached` | Fresh read of continued isolation and withheld disks |
| `reset` | `reset` | Act only on the reserved batch, exact clients and both pinned transports |
| `receipts` | `verified` | Recheck every receipt, socket absence, gated successor and approved spec |
| `start` | `running` | Enforce the reserved run and live proof during exclusive attachment and one launch |
| `attached` | `running` | Verify continued exclusion, exclusive B ownership and the original live process |

Before enabling a site adapter, test partial disk exclusion, stale requests,
lost replies, authority restart, API partition, return of A and attempts to
launch a second writer against the actual infrastructure. The QEMU matrix
cannot validate these properties for a different backend.
