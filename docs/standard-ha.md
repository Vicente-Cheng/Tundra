# Standard HA for NFSv3

**Experimental and disabled by default.** The NFSExport controller can
coordinate a single Standard HA transfer with a trusted infrastructure
provider. The optional [external fencing host](fencing-host.md) requires
a trusted site adapter. The QEMU adapter runs only in the disposable lab.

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

## Controller integration

Use a dedicated release namespace where only trusted infrastructure
administrators, the controller and the provider can write ConfigMaps or
run workloads. Restrict NFSExport status writes to the controller. Update
the CRD and controller before creating Standard exports. Older versions may
prune the field or create an ordinary Deployment. Never roll back to such a
version while these exports exist.

1. Install the external provider and its independent storage and launch
   controls. Protect both volumes from alternate writers, including on
   export deletion. The provider must enforce mount admission separately.
2. Set Helm `controller.standardHA=true` to use the release namespace for
   provider journals. The manager requires leader election. This switch
   alone adds no RBAC. The chart installs no storage, client or fencing adapter.
3. Create a **new** locking export with the following spec. Omission of
   `haMode` selects `Disabled`. The API rejects switching modes in place.

```yaml
apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: shared-files
spec:
  haMode: Standard
  source:
    persistentVolumeClaim:
      claimName: data
  exportPath: /data
  locking:
    enabled: true
    state:
      existingClaim: lock-state
```

With the switch off, this export reports `HADisabled`. With the switch on,
the controller prepares the PVC identities, signing key, Service and export
configuration. It never creates a Deployment for a Standard export. The
provider owns the initial writer, the successor and their termination.
Without enrollment, expect `Ready=False` with reason `HAProviderPending`.
Disabling the switch or losing readiness cannot fence a running writer.

### Fast failure detection

For a **new** Standard export, set `spec.fastFailureDetection: true` only
if the trusted provider supports writer heartbeats. It defaults to false
and cannot be changed in place. Upgrade the CRD and controller first.

1. The provider creates a separate `coordination.k8s.io/v1` Lease named
   `tundra-ha-<export UID>` in the release namespace. Use the writer Pod
   UID as `spec.holderIdentity` and set `spec.leaseDurationSeconds: 7`.
2. Renew `spec.renewTime` every three seconds from the writer's node
   while the enrolled process is healthy. Keep clocks synchronized.
   Restrict renewals to this Lease and check its UID and holder on every
   write. Do not give the exporter access to the manager's credentials.
3. The controller pins the first fresh Lease UID in `status.ha.leaseUID`.
   It checks the Lease directly during serving reconciles, normally every
   three seconds. Under normal API conditions, expect detection roughly
   7–10 seconds **after the last renewal**. A missing or changed Lease,
   wrong holder, invalid duration or future renewal blocks publication.
4. On expiry the controller clears `status.endpoint` and sets
   `Ready=False` with reason `HAHeartbeatExpired`. An API partition can
   produce the same signal as a crash. Existing mounts may still write.
   The provider must independently check the writer before enrollment.
   A fresh renewal can restore readiness while the same writer is serving.
5. Keep the same Lease through a fenced transfer. Only after exclusive
   admission, switch the holder to the successor with a conditional update,
   discard the previous renewal and require a new heartbeat. The provider
   must still publish a fresh serving assertion for the admitted run.

Expiry alone never requests resets, removes a Pod or grants access to
storage. The controller does not modify the Service selector on expiry.

#### Tundra heartbeat sidecar

The controller image can run as a native sidecar with `--heartbeat`.
Use Kubernetes 1.33 or later for stable restartable init containers.
The trusted provider builds both writer Pods and owns the Lease lifecycle.
Helm only provisions per-export identities and configuration. Ordinary
exports and installations with an empty `heartbeat.exports` list are unchanged.

**Enroll the export.** Use a trusted writer namespace. Anyone able to
create Pods there may be able to use the writer account. Restrict Pod
creation, mutation and access to ServiceAccount tokens. Keep the release
namespace protected, including the image configuration. Pin the controller
image and arrange pull credentials separately in each writer namespace.

After creating the Standard export with fast detection enabled, verify
its UID against the provider enrollment. The following example assumes
a release named `tundra` with one enrolled export and an existing writer
namespace. Supply the **entire list** on upgrade. Helm replaces arrays.

```sh
uid=$(kubectl -n storage get nfsexport shared-files -o jsonpath='{.metadata.uid}')
helm upgrade tundra charts/tundra -n tundra-system --reuse-values \
  --set controller.standardHA=true \
  --set-json "heartbeat.exports=[{\"namespace\":\"storage\",\"exportUID\":\"$uid\"}]"
```

The chart creates `tundra-heartbeat-<export UID>` as a ServiceAccount in
the writer namespace and as a ConfigMap, Role and RoleBinding in the
release namespace. The Role grants only `patch` on the named
`tundra-ha-<export UID>` Lease. Kubernetes RBAC cannot restrict which
fields the account can patch. The manager receives no new privileges.
Remove the entry only after retiring both writers safely. Recreating an
export requires a new enrollment even if its name stays the same.

**Prepare the writer.** Create the seven-second Lease without a holder
before constructing the first Pod. Record the Lease UID from the create
response and keep it through failover. Use the [Go provider package](../pkg/provider/heartbeat.go)
or the following offline renderer. Supply the provider's pinned UIDs,
the live objects and a new provider-owned Pod manifest in `writer.json`.
The Pod must specify the export namespace, a single `arcticwolf` container,
`restartPolicy: Never` and no ServiceAccount or automatic token mount.

```sh
go build -o bin/render-heartbeat ./cmd/render-heartbeat
kubectl -n storage get nfsexport shared-files -o json > export.json
kubectl -n tundra-system get lease "tundra-ha-$uid" -o json > lease.json
kubectl -n tundra-system get configmap "tundra-heartbeat-$uid" -o json > config.json
jq -n --slurpfile e export.json --slurpfile l lease.json --slurpfile c config.json \
  --slurpfile w writer.json '{export:$e[0], lease:$l[0], config:$c[0], writer:$w[0]}' |
  bin/render-heartbeat --release-namespace=tundra-system --export-uid="$uid" \
    --lease-uid="${lease_uid:?supply the pinned Lease UID}" > candidate.json
```

Render before workload approval and include the resulting spec in the
approved digest. The renderer appends the sidecar after any routing delay,
preserves storage and scheduling gates, and mounts the projected token
and CA only in the sidecar. The provider must still validate the full
workload and enforce independent fencing and admission. Assign the
admitted Pod UID as holder and clear the previous renewal atomically.
Require a fresh renewal before publication. The sidecar reads its Pod UID
from the Downward API and tests the Lease UID, holder and duration in one
JSON Patch that writes only `spec.renewTime`.

The sidecar checks local TCP listeners on `127.0.0.1:2049` and
`127.0.0.1:4045` every three seconds. Each attempt, including the API
request, has a two-second deadline. Failed attempts retry on the next
tick. TCP connectivity alone cannot establish data integrity or lock
recovery. The provider must continue to verify the writer and storage.

### Provider journal

The provider creates a ConfigMap named `tundra-ha-<export UID>` in the
**release namespace**. It is a trusted coordination channel. Do not place
credentials or key material there. Use resource-version preconditions for
every change. The controller pins the Service and journal UIDs. Deletion
or replacement stops progress. Keep the journal for investigation.

The [controller](../internal/controller/ha.go) watches journal ConfigMaps in
the configured release namespace. A journal event queues the Standard HA
export with the matching UID. The controller reads the journal directly
from the API server and validates it before acting. A three-second
recheck covers missed events, expiring evidence and backend health.
Each data key contains one JSON object using the Go field names.

| Key | Writer and contents |
| --- | --- |
| `serving.json` | Provider assertion with `ExportUID`, `Generation`, `ServiceUID`, `PodUID`, `RunID`, `ContainerID` and `ObservedAt`. Refresh while the enrolled process holds exclusive ownership. |
| `checkpoint.json` | Provider initializes a [Checkpoint](../internal/recovery/coordinator.go) with `Begin` for the committed fence request. The controller pins the operation, plan, spec and deadline before advancing. The trusted adapter owns `Elect` and `ReserveResets`. |
| `observation.json` | Provider supplies the checkpoint's exact `Version`, `ObservedAt`, [StandardView](../internal/fencing/standard.go), [Status](../internal/fencing/provider.go) and optional `FencePending`. The JSON fields for the two observations are `View` and `Status`. |

Use synchronized clocks and RFC 3339 timestamps. Observations must be
less than 30 seconds old. A conditional patch commits the next checkpoint
and consumes the observation together. A stale report cannot refresh the
deadline. The controller checks for remaining Service backends before
requesting resets or approving startup. The provider must independently
revalidate each effect under its own authority lock. Kubernetes leader
election and a ConfigMap update alone cannot provide this exclusion.

For initial service, publish only the serving assertion. Close admission
before introducing the checkpoint. During transfer, follow the decisions
below. The provider must reserve the reset batch before touching clients,
enforce the single-use startup grant and bind the run ID to the actual
container. Never dispatch from NFSExport status. The [envtest fixture](../internal/controller/ha_test.go)
exercises both sides of the exchange with simulated infrastructure.
[E53 and E54](testing.md#controller-driven-standard-ha-takeover) drive this
exchange through a deployed manager and the disposable QEMU provider.

Inspect `status.ha` for the last accepted phase, term and revision, then
check `Ready` for current health. Even after `Available`, publication
requires a fresh serving assertion for the same run and one serving
EndpointSlice backend matching its Never-restart Pod and container.
Changes to export generation invalidate the pinned attempt. This version
supports one attempt per export and requires operator review after a
second failure. The provider must retain exclusion through cleanup.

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
go test -race ./internal/fencing ./internal/recovery ./internal/fencehost
```
