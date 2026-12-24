# File locking across clients

Tundra defaults to `nolock`. For cross-client exclusion, configure
[NFSv3 locking](#nfsv3-locking) before mounting the export.

With NFSv3 `nolock`, two clients can both successfully acquire an exclusive
`flock()` or POSIX `fcntl()` lock on the same file. This applies to Pods
using a ReadWriteMany claim on different nodes. Applications that depend
on these locks for mutual exclusion risk lost updates or data corruption.
Use a single writer or give each writer separate files. Keep workloads
that need distributed file locks off these mounts.

The kind suite checks this limitation on the two direct worker mounts.
E32 tests `flock()` and E33 tests `fcntl(F_SETLK)`. A separate process
must fail to take the lock on the holder's mount, succeed on the other
client, and succeed locally once the holder closes the file. Both clients
check the same random file contents before attempting a lock.

## NFSv3 locking

Starting with the v0.3 release line, set `spec.locking.enabled` to `true`
on a ClusterIP export to use the
NFSv3 Network Lock Manager (NLM). The default is `false`. Use a Tundra
controller with NLM serving support and an ArcticWolf image with
[lock recovery](https://github.com/polrstorage/arcticwolf/pull/113).
The legacy `arcticwolf:a3d078d` image lacks this support. Configure
[`exporter.clients`](exports.md#arcticwolf-client-access) for the client nodes.

The [writable CSI example](../examples/nfs-csi/README.md#writable-export-with-nfsv3-locking)
uses a dedicated source PVC and requests managed recovery storage.

Tundra opens TCP 4045 on the Service and uses its ClusterIP as the
server identity for restart notifications. ArcticWolf sends those notices
as soon as it starts listening. To let existing clients reclaim locks
immediately, only locking-enabled Services publish Pod addresses before
the readiness probes finish. An unprivileged init container runs
`sleep 3` from the ArcticWolf image to allow the new Pod address to
propagate before notifications. This delay cannot guarantee that every
node has updated its routes. All Service ports can receive traffic during
startup. Wait for the NFSExport to become Ready before mounting. Tundra
checks the rollout and requires a serving, non-terminating endpoint.

Mount the ClusterIP with
`nfsvers=3,tcp`. The static CSI example takes these options from the
endpoint. Each Linux client node needs `rpcbind` and `rpc.statd` running.
Preserve client addresses without SNAT and allow the exporter to reach TCP
111 and the port registered by `rpc.statd` on each node. A ready exporter
cannot verify these callbacks. A failed status monitor check can cause
`ENOLCK` on the first lock.

**Drain and unmount all clients before changing locking mode.** The
exporter restarts. Wait for the current generation to become Ready, then
recreate static CSI bindings and remount with the new options. Existing
mounts keep their original locking behavior. On upgrade, previously staged
exports with `enabled: true` can begin serving automatically.

Choose one storage option under `spec.locking.state`.

- Omit `state` to create a ReadWriteOnce filesystem PVC named
  `nfs-<export UID>-state` in the export namespace. The request defaults
  to `64Mi` and the cluster default StorageClass. Set `size` and
  `storageClassName` to override these values before creation. Tundra
  leaves existing PVC specs unchanged.
- Set only `existingClaim` to use a dedicated writable filesystem PVC
  in the same namespace. Keep it separate from the source and all other
  exports. Tundra waits for the named PVC and never creates it.

The controller records `status.statePVCName` and `status.statePVCUID` even
for pending claims. A StorageClass with `WaitForFirstConsumer` may leave the
claim pending until the exporter Pod is scheduled. Both PVCs must be
mountable on the same node. The exporter mounts recovery storage at
`/var/lib/arcticwolf` outside the share, writable even for read-only
exports. Persistent state alone does not guarantee cross-node recovery.

If a pinned PVC disappears
or its UID changes, Tundra reports `StatePVCLost` or `StatePVCReplaced` and
stops the exporter to prevent use of empty recovery storage. Restore the original selection
if you see `StatePVCChanged`.

Disabling locking keeps the recorded identity. Deleting the NFSExport
leaves both PVCs in place. Check for dependent clients and back up recovery
records before manually removing a retained claim. The Helm ClusterRole
adds PVC creation permission across namespaces. Restrict who can create
or update exports and apply storage quotas where appropriate.

## Long reconnect delays

A client can still wait for an old Service mapping after NLM recovery.
For Linux client nodes using IPv4 ClusterIP mounts, see the
[opt-in DaemonSet](conntrack.md) or the [manual per-IP policy](../examples/conntrack/).

## Abrupt node loss

A replacement server can notify every recorded client and still grant a
conflicting lock after grace. Treat an unverified reclaim as a risk to
mutual exclusion. Neither persistent state nor the optional conntrack
agent provides automatic fencing. See the [recovery design proposal](fenced-recovery.md)
for the evidence required before resuming service and the limits of the
[three-kernel experiment](testing.md#fenced-transport-recovery).
