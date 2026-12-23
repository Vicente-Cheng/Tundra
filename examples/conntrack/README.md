# Shorten NFS reconnect delays on a Linux client node

This optional node-local workaround targets NFSv3 mounts through one IPv4
ClusterIP. During a restart an unanswered reconnect can keep the same
Service-to-Pod mapping long after the old Pod disappears. A new TCP
connection can reach the new Pod while a mounted client still waits.

The helper installs an nftables conntrack timeout policy for new local TCP
SYNs to the chosen IP on port 2049. It requests a five-second SYN_SENT
lifetime. The client may still wait for TCP retransmission, endpoint updates,
server startup and lock recovery. Five seconds is not a recovery deadline.

## Scope and prerequisites

- Linux clients using host-network mounts, including the NFS CSI node
  plugin. The node must run Python 3, nftables and a kernel supporting
  nftables conntrack timeout objects. Installation needs network admin
  privileges on the **client** node.
- The packet must traverse the host IPv4 OUTPUT hook with the Service IP
  still visible. Priority -150 runs after connection tracking and before
  standard kube-proxy destination NAT. Socket-level load balancing, alternate
  dataplanes, Pod-local mounts, IPv6 and LoadBalancer addresses are untested.
- The rule applies to all local TCP clients of that IP and port, regardless
  of process or mount. It does not change the global sysctl, NFS mount
  options, established TCP session settings or other destination ports.
  Check for existing timeout policies before installing.
- This is a manual example. The chart does not install a privileged agent.
  Try it on a disposable node first. Shorter timeouts may affect connections
  on slow networks. Keep the original mount options and monitor I/O and locks.

## Install and verify

From a workstation with cluster access, select a Ready ClusterIP export.
Record its address for removal, including when retiring the export.

```sh
kubectl -n default get nfsexport shared-files -o jsonpath='{.status.endpoint.server}{"\n"}'
```

On **each client node**, run the following from a trusted checkout. Replace
the example IP with the value above. Review the generated rule first.

```sh
IP=10.43.1.7
python3 examples/conntrack/nfs_timeout.py render "$IP"
sudo python3 -I examples/conntrack/nfs_timeout.py install "$IP"
sudo python3 -I examples/conntrack/nfs_timeout.py show "$IP"
```

Check that the packet counter increases on a new mount or reconnect.
Already tracked attempts keep their existing timeout. An unchanged counter
can indicate that the traffic bypassed the rule. Installation is idempotent
and uses a dedicated table per address. Reserve that table for this helper.

## Remove

```sh
sudo python3 -I examples/conntrack/nfs_timeout.py remove "$IP"
```

Remove the policy **before deleting or replacing the Service** so a reused
ClusterIP cannot inherit it. Removal deletes only the helper's table and
does not flush existing connections. The helper writes runtime rules only.
It does not manage persistence, node replacement or address changes.

See the [paired recovery experiment](../../docs/testing.md#comparing-conntrack-timeouts)
for isolation checks and measurement limits.
