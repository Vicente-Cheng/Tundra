# Automatic NFS reconnect timeouts

Use this optional DaemonSet when Linux clients stall on old Service mappings
during exporter replacement. Start with one client node. The feature is
disabled by default and requires a chart and controller image built with the
agent. Older releases such as v0.3.0-rc2 lack it.

## Check the dataplane

The host must support nftables sets with timeouts and conntrack timeout
objects. The controller image includes the nft executable. The NFS client
must send IPv4 packets through host OUTPUT before Service DNAT, as with
host-network NFS CSI mounts and kube-proxy in iptables mode. Socket-level
load balancing can bypass the rule. Remove any [manual timeout policies](../examples/conntrack/)
for the same destinations before enabling the agent.

The rule matches new local TCP SYNs to port 2049 on **all** eligible
NFSExport ClusterIPs, including exports with locking disabled. It runs at
priority -150 and sets the SYN_SENT timeout to five seconds. It applies to
every local process connecting to these addresses. Slow networks may see
more mapping churn. NLM, established sessions, global sysctls and mount
options stay unchanged. See the [paired experiment](testing.md#comparing-conntrack-timeouts)
for the measured scope. Endpoint updates, TCP retransmissions and lock
recovery can still delay I/O.

## Enable on selected clients

Use the same release, namespace, chart and image overrides as in the
[installation guide](installation.md). Label a client node and add these
options to the Helm install or upgrade command.

```sh
kubectl label node "$CLIENT_NODE" tundra-client=true
```

```sh
--set conntrack.enabled=true --set-string conntrack.nodeSelector.tundra-client=true
```

The empty node selector covers Linux nodes where Kubernetes can schedule
the DaemonSet. Use `conntrack.tolerations` for tainted clients. Each Pod
uses host networking and runs as UID 0 to pass its sole capability,
`NET_ADMIN`, to nft. This grants broad control of host networking. Use
trusted images and restrict changes to the release. Pod Security Admission
may reject these settings. The manager keeps its original security context.
The agent has a separate ServiceAccount with cluster-wide list and watch
access to NFSExports and Services.

## Verify and remove

```sh
kubectl -n tundra-system rollout status daemonset/tundra-conntrack
kubectl -n tundra-system logs daemonset/tundra-conntrack
```

On each selected node, substitute the table name from the agent log.
Inspect the IPs and check that the counter increases on a fresh connection.

```sh
sudo nft -n list table ip "$TABLE"
```

The agent uses the Service's primary IPv4 ClusterIP and checks the live
export owner, namespace, UID, labels, selector and NFS port. It ignores
LoadBalancers and terminating objects. A temporary loss of exporter
readiness leaves the rule in place. Watches trigger an update after one
second of batching. Each node also reads exports and labeled Services
every 15 seconds. Only successful reads renew membership for 60 seconds.
Immediate IP reuse can briefly affect an unrelated Service. Wait for
removal from the set before deliberately reassigning an address.

Set `conntrack.enabled=false` on upgrade to remove the DaemonSet. On normal
termination each agent deletes its own table. After a forced stop or API
outage, addresses expire in the kernel even if the table remains. Existing
connections keep their assigned timeouts. The next Pod reconciles the
same table. If the agent is permanently disabled, confirm no agent is
running, verify the rule comment `Tundra managed NFS SYN timeout v1`, and
remove only that release's leftover table with `sudo nft delete table ip "$TABLE"`.

## Experimental NLM callback SNAT

A blocking NLM request can wait for a retry when Linux expects the server
ClusterIP but receives GRANTED from an exporter Pod IP. On trusted client
nodes the agent can rewrite the source of new inbound connections to local
lockd. This option is independent of the server's locking API and **off by
default**, including when reconnect timeouts are enabled.

Use only with a trusted IPv4 dataplane that preserves the actual Pod source,
delivers callbacks to the node's primary IPv4 address through one known
interface, and supports nftables input NAT and reverse conntrack. Verify
these properties first. Masqueraded traffic, host-network exporters, IPv6
and other client addresses are unsupported. Require local rpcbind on UDP
127.0.0.1:111 with NLM v4 registered over TCP on a port of at least 1024.
The agent does not change routing, sysctls, exporter egress or mount options.

Add the following to the client pool settings above. Substitute the actual
ingress interface and existing trusted export namespaces.

```sh
--set conntrack.callbackSNAT.enabled=true \
--set-string conntrack.callbackSNAT.ingressInterface=br0 \
--set-json 'conntrack.callbackSNAT.namespaces=["storage"]'
```

The release adds a Role and RoleBinding in each listed namespace to list
Pods and list/watch EndpointSlices. Listing Pods permits reading full Pod
specifications there. Restrict who can change workloads, Services, slices
and export resources. This rule trusts source addresses, **not RPC
identities**. Any connection matching the tuple can appear to come from
the ClusterIP. Never use this on networks accepting spoofed Pod traffic
or with untrusted tenants.

The agent checks the ready locking export, owned ClusterIP Service, NLM
port, single controller-managed IPv4 slice and ready non-terminating Pod
UID and IP. The input NAT rule matches the configured interface, Pod source,
node destination and discovered TCP port. Inspect the logged
`tundra_cb_<release ID>` table with `sudo nft -n list table ip "$TABLE"`.
Check both the translation counter and the post-NAT SYN counter.

Slice events trigger discovery. Each client also refreshes after four
seconds, including a local port lookup and fresh Kubernetes lists.
Discovery errors request immediate withdrawal. If updates stop, the
source set expires 15 seconds after the last successful renewal.
Changes are asynchronous and the reads are not an atomic Kubernetes
snapshot. Rapid IP or port reuse can still match stale state. Established
connections may retain their NAT mapping. No sockets are reset. This
feature cannot guarantee recovery after a node failure.

Disable `conntrack.callbackSNAT.enabled` and verify the callback table
disappears after rollout. The reconnect table should remain. After a
forced stop, inspect the comment `Tundra managed NLM callbacks v1` and
confirm no agent owns that table before removing it manually.
