---
title: Node-local Sandbox Proxy for VM-based Sandboxes
authors:
  - "@pierre-gong"
reviewers:
  - "@zhzhuang-zju"
approvers:
  - "@acsoto"
creation-date: 2026-12-28
last-updated: 2026-12-31
status: draft
tracking-issue: https://github.com/volcano-sh/agentcube/issues/430
---

# Node-local Sandbox Proxy for VM-based Sandboxes

## Summary

This proposal describes the node-local TCP data path for sandboxes running
inside the placeholder pod. A privileged init container preconfigures one
network namespace, veth pair, and tap per slot. The `sandbox-proxy`
DaemonSet listens on the node's TCP port `10443`, selects a running sandbox
from the first request bytes, and relays the connection to that slot's
node-routable `veth_ip`.

The guest address (`169.254.0.21`) and guest/tap MAC are shared across slots; each
guest is isolated in its own network namespace. The host-side veth address,
proxy route address, and host-veth MAC are slot-specific. TC rewrites IPv4
addresses between the proxy-facing route and the shared guest address. On
guest-to-host traffic, TC also rewrites the Ethernet destination to the current
slot's host-veth MAC, so a restored guest's stale gateway-neighbor entry does
not break traffic after a slot change.

The node-local manager integration allocates slots, configures the selected
sandbox backend, checks readiness directly through the slot route, and
publishes the running state. The proxy reads and watches the same atomic JSON
state file. The network architecture does not require Kata or DAN. The current
implementation uses containerd/Kata with DAN as one backend-specific way to
attach and configure the guest network. A different backend can be integrated
if it provides equivalent network attachment, lifecycle, and readiness
behavior.

## Motivation

Each sandbox needs a stable TCP entry point without exposing a shared guest
subnet directly to callers. At the same time, sandbox images use the same
guest-side address, so each VM must have an isolated network namespace and a
slot-specific node route.

The design provides:

1. A single node-local TCP listener for routed sandbox traffic.
2. Protocol-independent TCP relay for HTTP, TLS, SSH, gRPC, and other TCP
   services; the proxy does not terminate TLS.
3. Identical guest IP/gateway configuration in separate network namespaces.
4. Direct manager health checks that do not depend on the proxy.
5. Node-local slot persistence with safe atomic updates and proxy route reload.
6. Host `OUTPUT` and `FORWARD` rules that prevent unauthorized direct access
   to the sandbox route range.

### Goals

- Route TCP requests by sandbox ID and the target port encoded in the first
  request bytes.
- Isolate each precreated slot in `netns-N` with a veth pair and a tap.
- Preserve the shared guest IP and VM/tap MAC while giving each slot its own
  host route and host-veth MAC.
- Allow the manager to publish a route only after the guest health check
  succeeds.
- Support restart and snapshot-restore behavior without duplicate network
  devices or stale gateway-MAC failures.

### Non-goals

- Multi-node routing or cross-node sandbox migration.
- HTTP routing beyond extracting the sandbox ID and target port.
- TLS termination, protocol translation, or application-level load balancing.
- Using `vm_ip` as a unique sandbox identity; it is a shared guest address.

## Architecture

```mermaid
flowchart LR
    caller["TCP caller / upstream Router"]

    subgraph node["Kubernetes worker node (host network namespace)"]
        proxy["sandbox-proxy<br/>UID 10002<br/>listen :10443"]
        state[("sandbox-net-state.json<br/>hostPath directory")]
        manager["sandbox-manager runtime<br/>UID 10001 by deployment contract"]
        hostVeth["veth-N<br/>HOST_IP/32<br/>HOST_MAC(N)"]

        subgraph netns["netns-N"]
            nsVeth["veth<br/>VM_MAC"]
            tap["tap<br/>VM_MAC"]
            vm["Sandbox VM<br/>169.254.0.21 via 169.254.0.1<br/>guest NIC MAC = VM_MAC"]
            nsVeth -->|"TC ingress: rewrite IP to guest pair"| tap
            tap -->|"TC ingress: eth dst = HOST_MAC(N)<br/>rewrite source IP to VETH_IP"| nsVeth
            tap <-->|"Backend network attachment<br/>(Kata DAN in current implementation)"| vm
        end

        caller -->|"TCP :10443"| proxy
        proxy -->|"TCP VETH_IP:target-port"| hostVeth
        hostVeth <-->|"veth pair"| nsVeth
        proxy -. "read/watch routes" .-> state
        manager -. "allocate/update/release slot" .-> state
        manager -. "configure backend and attach sandbox" .-> tap
    end
```

### Component responsibilities

#### `sandbox-net-init`

The init container runs as root with network privileges. It prepares the
configured slot count (64 by default), sets host routes and neighbor entries,
installs TC rules, enables IPv4 forwarding, and installs the host firewall
rules. It also creates the initial state file if absent.

On restart, if the state file exists, it exits immediately without changing the
network, iptables rules, or state file. If the state file is absent, it checks
all configured namespace names before making network changes and fails if any
of them already exist. Otherwise, it creates the namespaces and applies the
network and firewall configuration. This avoids silently reusing stale
namespaces when there is no state file to identify their ownership.

#### `sandbox-manager`

The node-local manager runtime allocates the first free slot, creates the
backend-specific network configuration, starts the sandbox through its runtime,
waits for `GET http://VETH_IP:49983/health`, and marks the slot `running` only
after a successful 2xx response. On failure it cleans up the runtime resource,
backend configuration, slot claim, and resource accounting. Deletion releases
the slot but retains its preprovisioned network metadata and MAC.

The guest uses the shared `vm_ip` and gateway. The backend must attach its
network interface to the slot's tap and configure the guest NIC MAC from the
slot's `mac` field, along with a per-slot gateway neighbor using the current
host-veth MAC. In the current implementation, Kata DAN supplies this
backend-specific configuration.

#### `sandbox-proxy`

The proxy runs as UID/GID `10002`, listens on the node's TCP port `10443`, and
uses the shared state directory read-only. It watches the state directory,
debounces file events, and atomically replaces its in-memory route snapshot
after a valid reload. Failed reloads leave the last valid snapshot in service.

For each connection, the proxy extracts a sandbox ID and destination port,
looks up a running record, dials `VETH_IP:destination-port`, and relays the
original TCP stream. It does not use `vm_ip`, `mac`, or the stored `vm_port` to
choose the backend destination.

## Slot addressing and MAC model

For slot index `N` (zero-based, `0..63`) using the manifest defaults:

| Value           | Formula                      | Example `N=0`       | Example `N=1`       | Meaning                                                   |
| --------------- | ---------------------------- | ------------------- | ------------------- | --------------------------------------------------------- |
| Namespace       | `netns-N`                    | `netns-0`           | `netns-1`           | Isolated network namespace                                |
| Host veth       | `veth-N`                     | `veth-0`            | `veth-1`            | Host-side endpoint of the veth pair                       |
| `HOST_IP`       | `169.254.100.(1+N)/32`       | `169.254.100.1/32`  | `169.254.100.2/32`  | Actual address assigned to host `veth-N`                  |
| `VETH_IP`       | `172.20.0.(10+N)`            | `172.20.0.10`       | `172.20.0.11`       | Proxy destination; host `/32` route points it at `veth-N` |
| `HOST_MAC(N)`   | `02:42:ac:15:00:` + hex(`N`) | `02:42:ac:15:00:00` | `02:42:ac:15:00:01` | Host-side veth MAC, unique per slot                       |
| `VM_MAC`        | Fixed/configurable           | `02:42:ac:14:00:0a` | `02:42:ac:14:00:0a` | Namespace veth, tap, and guest NIC MAC                    |
| `VM_IP`         | Shared                       | `169.254.0.21`      | `169.254.0.21`      | Guest address inside each isolated namespace              |
| `VM_GATEWAY_IP` | Shared                       | `169.254.0.1`       | `169.254.0.1`       | Guest default gateway address                             |

`HOST_IP` is configured on the host-side veth. `VETH_IP` is not assigned to
that interface: the init script installs `VETH_IP/32 dev veth-N src HOST_IP`.
The proxy and manager use `VETH_IP`; the host uses the route to deliver packets
over the corresponding veth pair.

The host installs a permanent neighbor entry `VETH_IP -> VM_MAC` on each
host-side veth. The guest needs a neighbor entry `VM_GATEWAY_IP ->
HOST_MAC(N)`. The namespace-side veth, tap, and guest NIC use `VM_MAC`; the
host-side veth uses the slot-specific `HOST_MAC(N)`. The current Kata backend
configures this guest neighbor through DAN.

The JSON state stores `veth_ip`, shared `vm_ip`, and `mac` (`VM_MAC`). It does
not currently store `HOST_IP` or `HOST_MAC`; the manager obtains the host-veth
MAC from the interface when it creates the backend network configuration (DAN
in the current implementation).

## TC packet transformations

Every slot uses the same TC rule structure, with its own `VETH_IP`, `HOST_IP`,
and `HOST_MAC`.

### Host/proxy to guest

1. The proxy connects to `VETH_IP:target-port`. The host `/32` route sends the
   packet through `veth-N`; the host neighbor entry maps `VETH_IP` to `VM_MAC`.
2. The namespace-side `veth` ingress filter matches destination `VETH_IP`.
3. `pedit` changes IP source to `VM_GATEWAY_IP` and destination to `VM_IP`.
   `csum ip4h tcp udp` updates the IPv4 and transport checksums.
4. `mirred egress redirect` sends the packet to `tap`, which the selected
   backend attaches to the guest.

### Guest to host/proxy

Two tap-ingress filters handle the guest traffic:

- The gateway/response filter matches `src VM_IP, dst VM_GATEWAY_IP`; it
  rewrites Ethernet destination to the current `HOST_MAC`, IP source to
  `VETH_IP`, and IP destination to `HOST_IP`.
- The general guest-egress filter matches `src VM_IP`; it rewrites Ethernet
  destination to the current `HOST_MAC` and IP source to `VETH_IP`.

Both update IPv4/TCP/UDP checksums and redirect to the namespace-side veth.
Rewriting Ethernet destination handles a guest restored from a snapshot whose
static gateway-neighbor entry still contains the previous slot's host-veth MAC.
The veth ingress rule in the reverse direction does not need this rewrite:
host neighbor resolution already targets the shared `VM_MAC`.

### Guest external egress

Guest traffic exits through tap, is rewritten to the slot's `VETH_IP`, and
passes to the host via the veth pair. The host forwarding and NAT rules permit
sandbox egress and established replies, then apply MASQUERADE when traffic
leaves the sandbox route range.

## Request routing

The proxy accepts these routing encodings:

| Protocol | Routing data |
| --- | --- |
| HTTP | Exactly one `X-Sandbox-Id` and one `X-Sandbox-Port` header |
| TLS | SNI hostname `<port>-<sandbox-id>` |
| Custom TCP | `<port>-<sandbox-id>\n`, followed by application bytes |

HTTP/TLS bytes are replayed unchanged. The custom TCP routing line is consumed
and removed before relaying. The proxy accepts only records with a non-empty
`sandbox_id` and `status: running`; `ready` is accepted as a compatibility
alias and normalized to `running`. The target port comes from the request
encoding, not the `vm_port` state field.

## State schema and lifecycle

The `sandbox-net-state.json` file is a JSON object with a `slots` array. The
current record shape is:

```go
type SandboxRecord struct {
    Slot          int     `json:"slot"`
    NetNS         string  `json:"netns"`
    VethName      string  `json:"veth_name"`
    VethIP        string  `json:"veth_ip"`
    VMPort        string  `json:"vm_port"`
    SandboxID     *string `json:"sandbox_id"`
    VMIP          *string `json:"vm_ip"`
    MAC           *string `json:"mac"`
    Status        string  `json:"status"`
    CreatedAt     string  `json:"created_at"`
    UpdatedAt     string  `json:"updated_at"`
    LastHeartbeat string  `json:"last_heartbeat"`
}
```

The initial record for a free slot contains its immutable network metadata,
`sandbox_id: null`, `vm_ip: null`, the shared `mac`, `status: "free"`, and empty
business timestamps. The manager preserves `mac` while claiming/releasing a
slot.

```mermaid
stateDiagram-v2
    [*] --> free: Init seeds slot
    free --> creating: AllocateSlot
    creating --> running: VM health check succeeds
    creating --> free: Create rollback
    running --> free: Delete / ReleaseSlot
```

Allocation atomically writes `sandbox_id`, `vm_ip`, `vm_port`, `creating`, and
timestamps. After the health check succeeds, the manager writes `running` and
`last_heartbeat`; its API returns `ready`. Release clears business fields but
keeps `slot`, `netns`, `veth_name`, `veth_ip`, and `mac`.

The manager writes a complete temporary JSON file in the same directory and
renames it into place. The proxy watches the parent directory so it observes
atomic replacement. Mount the shared directory, not only the JSON file, because
the manager replaces the file inode.

## Health checks and security

The manager probes the guest directly at `VETH_IP:49983/health`, before
publishing `running`. This probe bypasses the proxy.

The init container installs these host policies:

| Chain | Policy |
| --- | --- |
| `OUTPUT` to `172.20.0.0/20` | Allow established/related replies; allow UID `10001` TCP to port `49983`; allow UID `10002` TCP; drop other locally generated traffic |
| `FORWARD` | Drop direct slot-to-slot forwarding; allow established/related traffic and sandbox-originated egress; drop direct external forwarding into the sandbox CIDR |
| `POSTROUTING` | MASQUERADE sandbox egress when it leaves the sandbox veth range |

These are host-network namespace rules. The UID checks restrict locally
generated traffic; they do not restrict inbound connections to the proxy
listener. The proxy runs as UID `10002`; the manager deployment must use UID
`10001` for the health-check rule to match.

The init container is privileged because it modifies host networking. The
proxy runs non-root with a read-only state mount and no network-administration
capabilities. The current manifest retains `NET_BIND_SERVICE`, although port
`10443` itself does not require that capability.

## Deployment and configuration

- `sandbox-proxy` uses `hostNetwork: true`, binds `:10443`, and reserves
  host TCP port `10443`.
- The proxy mounts `/var/lib/sandbox-pool` read-only.
- The init container mounts the shared state directory read/write, `/run/netns`
  with bidirectional mount propagation, and `/dev/net/tun`.
- The init container runs privileged as root. The command normalizes CRLF in
  the bundled script and inserts stable TC flower handles before executing it.
- The default pool has 64 slots, `VM_MAC=02:42:ac:14:00:0a`,
  `VM_IP=169.254.0.21`, `VM_GATEWAY_IP=169.254.0.1`, manager UID `10001`, proxy UID
  `10002`, and health port `49983`.

The manager runtime is implemented separately from this proxy DaemonSet. It
needs access to its backend runtime and network-configuration resources,
`/run/netns`, and the same writable state directory. In the current
containerd/Kata implementation, these include the host containerd socket, Kata
runtime configuration, and DAN directory. Keep manager, init, and proxy
network defaults aligned.

## Risks and mitigations

| Risk | Mitigation |
| --- | --- |
| Overlapping sandbox CIDR or slot IP allocation | Keep the manifest ranges aligned with manager state and node routing; validate them before deployment |
| Guest uses the wrong NIC MAC or gateway | Configure the backend from the preseeded `mac`, shared guest IP/gateway, and current host-veth MAC |
| Snapshot retains an old gateway-neighbor MAC | Tap-ingress TC rewrites Ethernet destination to the current slot's `HOST_MAC` |
| Manager publishes a route before the VM is ready | Keep the slot in `creating` until direct health check returns 2xx |
| Atomic state replacement is invisible to a file-only mount | Mount the complete state directory and watch its parent directory |
| Init restart overwrites live claims | Preserve existing records and change only the normalized `mac` field |
| Duplicate VM/tap MACs conflict | Each VM is in an isolated netns; do not bridge these namespaces into one shared L2 domain |
| TC rules or guest setup drift | Keep `VM_IP`, `VM_GATEWAY_IP`, `VM_MAC`, and TC defaults synchronized between Init and manager |

TC filters currently match IPv4 traffic. The guest gateway neighbor must be
configured by the backend because ARP discovery is not carried by these IPv4
TC filters.

## Test plan

- Check the init script with a POSIX shell parser and inspect generated
  `tc`/iptables commands for each slot.
- On a Linux node, verify:
  - all slot routes reach the matching namespace and VM;
  - manager health checks pass before state becomes `running`;
  - only manager/proxy UIDs can initiate allowed traffic to the sandbox CIDR;
  - VM egress and established replies work while slot-to-slot forwarding is
    blocked;
  - restoring a VM with a stale gateway-neighbor MAC still works through the
    tap-ingress Ethernet destination rewrite.
- Import the ARM64 Docker-save archives with containerd and validate on an
  ARM64 node; archive inspection alone does not replace a runtime import test.

## Alternatives

- **Single host bridge:** not selected. Per-slot namespaces avoid address
  conflicts while all guests reuse the same IP and VM/tap MAC.
- **Unique guest IP per VM:** not selected because the guest environment expects
  the shared address; per-slot `veth_ip` provides host-side routing identity.
- **Application-layer proxy:** not selected. TCP streams are relayed without
  TLS termination or application-protocol rewriting.
- **Refresh the guest neighbor on every restore:** supported as a guest-side
  alternative, but the tap-ingress destination-MAC rewrite makes routing
  resilient when the snapshot retains a stale gateway-neighbor entry.
