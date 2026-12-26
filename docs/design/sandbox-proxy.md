# Node-local sandbox TCP proxy

The `sandbox-proxy` binary is the node-local L4 data plane for VM sandboxes. It
accepts one TCP connection per sandbox request, selects a route from the
connection's initial bytes, and then relays the original TCP stream without
terminating HTTP or TLS.

## Route state

The proxy reads `/var/lib/sandbox-pool/sandbox-net-state.json` by default. It
accepts the pool manager's state object with a `slots` array, for example:

```json
{
  "slots": [
    {
      "slot": 1,
      "netns": "netns-1",
      "veth_name": "veth-1",
      "veth_ip": "172.20.0.11",
      "vm_port": "49983",
      "sandbox_id": "sb-api-1",
      "vm_ip": "10.0.0.2",
      "mac": "02:42:ac:14:00:0a",
      "status": "running",
      "created_at": "2026-12-23T16:00:00Z",
      "updated_at": "2026-12-23T16:01:00Z",
      "last_heartbeat": "2026-12-23T16:02:00Z"
    }
  ]
}
```

Only slots with a non-empty `sandbox_id` and `status: "running"` are routable.
`ready` is also accepted as a compatibility alias and normalized to `running`.
`veth_ip` must be an IPv4 address and is the per-slot node-reachable address the
proxy dials. `vm_ip` records the shared guest-side address (default `10.0.0.2`)
and is metadata; the proxy does not use it for routing. `netns` and `veth_name`
are retained as slot network metadata. `vm_port` is retained as state metadata
and is not validated or used to restrict forwarding; the destination port from
the HTTP header, TLS SNI, or custom TCP preface is used for the backend
connection. The proxy watches the state file's parent directory with `fsnotify`,
filters events for `sandbox-net-state.json`, and reloads the route snapshot after
a short debounce. This supports both in-place writes and atomic file
replacement. A failed reload is logged and leaves the last valid snapshot in
service; if the file is absent at startup, the proxy waits for its creation.
After creating the network devices, the DaemonSet init container creates this
file with every slot's network metadata, null `sandbox_id`/`vm_ip`, empty
`vm_port` and timestamps, and `status: "free"`, but only if the file does not
already exist. On restart it preserves slot claims and normalizes only each
slot's `mac` field to the shared VM/tap MAC. The state directory is
group-writable by the configured manager GID (10001 by default);
the pool manager must mount the same host directory and use that GID when it
updates slot claims. It should preserve the prepopulated `mac` value when
writing slot assignments.

## Per-slot TC forwarding

The DaemonSet init container runs `scripts/sandbox-net-init.sh`, which creates
the configured number (64 by default) of `netns-N` namespaces, host-side
`veth-N` interfaces, namespace-side `veth` and
`tap` devices, and ingress TC rules. Host routes send each `172.20.0.(10+N)`
address over its slot veth. TC `pedit` rewrites the host-side source and unique
destination to the shared guest pair `10.0.0.1` / `10.0.0.2`; return rules
rewrite the guest source to that slot's `veth_ip`, rewrite the Ethernet
destination to the current slot's host-veth MAC, and map the guest gateway
destination back to the host-side link address. Rewriting the Ethernet
destination prevents a restored guest's stale gateway-neighbor MAC from
breaking traffic after it moves to another slot. `csum ip4h tcp udp` updates
the IPv4 and transport checksums after the IP edits.

With the script's default arguments, the state producer must assign slot `N`
the address `172.20.0.(10+N)`. If `--veth-ip-prefix` or `--veth-ip-start` is
overridden, the state producer must use the same allocation, and the configured
sandbox CIDR must include those addresses.
The host forwarding chain allows sandbox-initiated external traffic, permits
established replies, and drops forwarding directly between slot veth devices.
The VM launcher must configure each guest with the configured `--vm-ip` and
`--vm-gateway-ip` (defaults `10.0.0.2` and `10.0.0.1`), the shared VM/tap MAC
(default `02:42:ac:14:00:0a`), and a permanent neighbor entry mapping the
configured gateway IP to the slot's host-veth MAC. The VM/tap MAC can be
configured with `--vm-mac` and is identical across slots because each VM is in
an isolated network namespace. These guest-side settings are not applied by
the proxy DaemonSet and must be implemented by the sandbox manager/VM launcher.
The manager also needs the shared `/run/netns` mount to attach the VM tap in
the slot namespace.
The dedicated `sandbox-system` namespace allows privileged Pods because the
network init container modifies host networking.
The script accepts long command-line options for its CIDRs, guest IPs, slot
count, interface names, MAC prefix and suffix, and UIDs/ports. Each option has
the current network-plan value as its default; the DaemonSet lists those
defaults under the init container's `args`, so they can be overridden in the
manifest.

## Initial routing data

The initial routing bytes are consumed only for selection. HTTP and TLS bytes
are then replayed unchanged to the VM; the custom TCP route preface is removed.

| Protocol | Routing data |
| --- | --- |
| HTTP | Exactly one `X-Sandbox-Id` and one `X-Sandbox-Port` header |
| TLS | SNI hostname in the form `<port>-<sandbox-id>` |
| Custom TCP | `<port>-<sandbox-id>\n`, followed by application bytes |

The custom TCP route is a single connection, not a multiplexed stream. The
maximum HTTP header / TLS ClientHello size defaults to 32 KiB.

## Run and deploy

Build with `make build-sandbox-proxy` or use `docker/Dockerfile.sandbox-proxy`.
The container runs as UID/GID 10002. A node deployment must use host networking,
mount the shared state file read-only, and grant `NET_BIND_SERVICE` if binding
to a privileged port below 1024. The current manifest listens on and reserves
host TCP port 10443, so that capability is not required for this port. A
standalone DaemonSet example is provided in
[`manifests/sandbox-proxy.yaml`](../../manifests/sandbox-proxy.yaml).
The manifest runs the image's existing UID/GID 10002 account directly (no
privileged user-creation init container), mounts the node state directory
read-only, and reserves host TCP port 10443. Publish the image under the manifest's
image name or update that field before applying it with
`kubectl apply -f manifests/sandbox-proxy.yaml`. Ensure the node state file
exists and is readable by UID 10002. For troubleshooting, you can temporarily
add `--v=4` to the DaemonSet container arguments to enable route rejection
debug logs; it is not enabled by default.

Build ARM64 Docker archives importable by containerd with
`make containerd-images-arm64`. The outputs are
`bin/agentcube-sandbox-proxy-linux-arm64.tar` and
`bin/agentcube-sandbox-net-init-linux-arm64.tar`; import each on the target node
with `sudo ctr -n k8s.io images import <archive>`. Override
`SANDBOX_PROXY_IMAGE` and `SANDBOX_NET_INIT_IMAGE` on the make command when
using different image names, and update the corresponding image fields in the
DaemonSet. The privileged init container installs host
forwarding, NAT, and UID-based firewall rules. The VM manager must attach each
VM to the tap inside its slot netns and write the corresponding `veth_ip` route
to the state file. Without the host firewall rules, the proxy's process identity
is not a network access-control boundary.
