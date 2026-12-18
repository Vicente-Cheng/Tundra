# NFSv3 lock recovery through a ClusterIP

Run **NFSv3 lock recovery** from GitHub Actions on a branch containing
this workflow. Each job uses a fresh Ubuntu VM. The test installs packages,
starts rpcbind and rpc.statd and creates a test namespace and a static PV.
Use disposable clusters only.

The fixture runs ArcticWolf from [#113](https://github.com/polrstorage/arcticwolf/pull/113)
independently of the Tundra controller. It keeps the data PVC, recovery
PVC, signing key and Service across a Recreate rollout. The CSI PV and
the direct client mount the same ClusterIP that the exporter sends as
`notify_name`. Nodes must accept connections from the exporter to TCP 111
and the port registered by rpc.statd.

A CSI Pod holds two files open, one locked with flock and the other with
a POSIX record lock. A second CSI Pod and a direct NFS mount must see the
same data and fail to acquire both locks before and after replacement.
ENOLCK fails the test. The new server must count notifications and at least
two reclaims. After the original process closes both descriptors, both
peers must be able to acquire both locks.

On k3s the consumers share a single kernel NFS client. On kind they run
on different workers with separate network namespaces and status monitors.
The direct mount uses the peer's network namespace. Both workers share
the VM kernel. This tests Pod replacement on the original storage node.
It does not cover node failure, storage migration or client reboot.
