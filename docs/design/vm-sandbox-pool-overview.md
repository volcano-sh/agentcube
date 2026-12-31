---
title: Overview: VM-Based Sandbox Pool Using Placeholder Pods
authors:
  - @pierre-gong
reviewers:
  - @zhzhuang-zju
approvers:
  - @acsoto
creation-date: 2026-12-31
last-updated: 2026-12-31
status: draft
tracking-issue: https://github.com/volcano-sh/agentcube/issues/430
---

# Overview: VM-Based Sandbox Pool Using Placeholder Pods

## Summary

This proposal brings together three related design areas for running VM-based
AgentCube sandboxes outside the per-session Kubernetes Pod lifecycle:

1. A cluster-wide `SandboxPool` budget and per-node `SandboxNode` reservations,
   represented to Kubernetes by placeholder Pods.
2. A control-plane contract in which Workload Manager owns sandbox/session
   lifecycle and session state, while `sandbox-manager` owns node-local VM
   lifecycle.
3. A node-local L4 data path in which Router traffic reaches `sandbox-proxy`,
   which selects a sandbox and forwards TCP to its isolated VM network slot.

Kubernetes continues to schedule nodes and account for reserved CPU and memory.
AgentCube assigns individual sessions to already-reserved node capacity and
starts sandboxes through the node-local runtime, without creating one
Kubernetes Pod per VM-based session. The existing Pod-based backend remains
available; configuration selects which backend handles new sessions.

## Motivation

Creating a Kubernetes object for every short-lived sandbox adds API-server,
scheduler, kubelet, and runtime work to the session startup path. It also
couples reserved capacity to the number of active sessions and creates a high
volume of short-lived cluster objects.

A node-local VM pool separates those concerns:

- Kubernetes reserves coarse-grained capacity on eligible nodes.
- AgentCube allocates sessions from that reserved capacity.
- A node-local manager starts and deletes VMs using the local runtime.
- Router sends sandbox traffic to the selected node and its L4 proxy.
- Session state remains in the AgentCube store rather than requiring a
  Kubernetes object per session.

### Goals

- Reserve bounded CPU and memory capacity on eligible worker nodes.
- Keep Kubernetes scheduler accounting aligned with capacity available to
  sandbox workloads.
- Allocate, start, initialize, route, delete, and garbage-collect VM sandboxes
  without creating one Pod per session.
- Preserve the existing Pod-based sandbox backend and allow operators to
  select the backend through configuration.
- Make the node manager the authority for per-node admission and actual
  committed-resource accounting.
- Route TCP traffic to the correct sandbox without terminating TLS in the
  node-local proxy.
- Make failure, retry, cleanup, and stale-node behavior explicit.

### Non-goals

- GPU or other extended-resource pooling in the initial version.
- Cross-node VM migration.
- Selecting different backends per session in the initial version; backend
  selection is deployment-wide.
- Multi-tenant isolation, authentication, and transport encryption for
  node-agent APIs; these require a separate security design before
  production exposure.
- Vertical scaling in the initial implementation; it is planned for a later
  phase.

## Architecture

```mermaid
flowchart LR
    Client["SDK / client"]

    subgraph ControlPlane["Control Plane"]
        Router["Router"]
        WorkloadManager["Workload Manager"]
        Store[("Redis / Valkey")]
        PoolController["sandbox-pool-controller"]
        CapacityAPI["SandboxPool / SandboxNode"]
    end

    subgraph WorkerNode["Worker Node (per sandbox host)"]
        SandboxManager["sandbox-manager"]
        SandboxProxy["sandbox-proxy"]
        VM["VM sandbox"]
    end

    Client --> Router
    Router --> WorkloadManager
    Router <--> Store
    WorkloadManager <--> Store
    PoolController --> CapacityAPI
    CapacityAPI <--> SandboxManager
    WorkloadManager --> SandboxManager
    Router --> SandboxProxy
    SandboxManager --> VM
    SandboxProxy --> VM
```

### Ownership boundaries

| Component | Owns |
| --- | --- |
| `SandboxPool` / `sandbox-pool-controller` | Cluster-wide CPU/memory budget, eligible nodes, per-node reservation records, and reservation reconciliation |
| `SandboxNode` | Desired reservation for one physical Node identity and node-reported accounting/readiness |
| `sandbox-manager` | Local admission, VM start/stop, guest network attachment, health checks, slot accounting, and placeholder Pod lifecycle |
| Workload Manager | Session-to-node choice, calls to `sandbox-manager`, envd initialization, session persistence, TTL/idle deletion, and GC retries |
| Redis / Valkey | Session-facing `SandboxInfo`, including status, expiry, and target `NodeIP` |
| Router | Existing external control/data APIs, session lookup/refresh, and forwarding to the node proxy |
| `sandbox-proxy` | Node-local L4 selection by sandbox ID and destination port, then TCP relay to the slot route |

The placeholder Pod is an accounting object, not the VM runtime or a sandbox
session. The VM lifecycle is managed out of band by `sandbox-manager`.

## Design Details

The design is composed of the following functional modules:

1. **Capacity management:** Defines the cluster sandbox budget, selects
   eligible nodes, and maintains per-node reservations.
2. **Kubernetes resource accounting:** Represents reserved capacity to the
   Kubernetes scheduler and reports whether a node is ready to accept sandboxes.
3. **Session and lifecycle management:** Selects a node for each session,
   coordinates sandbox creation and initialization, persists session routing
   information, and handles deletion and garbage collection.
4. **Node-local sandbox runtime:** Admits requests within the node's reserved
   capacity and manages VM startup, shutdown, and resource usage.
5. **Proxy and network forwarding:** Routes client traffic through the
   node-local L4 proxy to the selected sandbox while keeping sandbox network
   slots isolated.
6. **State and recovery:** Keeps capacity, runtime, and session state owned by
   their respective controllers and defines how each module retries or recovers
   from failures.

### Backend selection and compatibility

The existing Pod-based backend remains supported without changing its current
lifecycle. Deployment configuration selects either the Pod-based backend or
the VM sandbox pool for new sessions; if unset, the existing Pod-based behavior
remains the default. Changing the selection affects new sessions only and does
not migrate active sandboxes. Session state must retain the selected backend so
that routing, deletion, and garbage collection continue through the correct
backend.

### Future Work

The initial implementation focuses on pool capacity, sandbox lifecycle, and
network forwarding. These capabilities are planned for later phases:

- **Vertical scaling:** Adjust CPU and memory for existing sandboxes while
  keeping node reservations and scheduler accounting consistent.
- **Storage management:** Define sandbox storage allocation, attachment,
  persistence, and cleanup.
- **Snapshot and suspend/resume management:** Support creating, storing,
  restoring, and deleting VM snapshots, plus pausing, resuming, or hibernating
  sandboxes.

## Risks and Mitigations

| Risk | Mitigation / required decision |
| --- | --- |
| Scheduler accounting is missing or stale | Block new admissions until reservation accounting is confirmed; do not release capacity until sandboxes are cleaned up |
| Controller or node failures leave capacity leaked or double-booked | Use idempotent reconciliation and preserve reservations while cleanup is incomplete |
| Partial create or initialization failures leave orphan VMs or duplicate sessions | Roll back on the original node and retry cleanup; only fail over on an explicit pre-launch rejection |
| Node APIs or sandbox traffic are exposed or misrouted | Restrict node API access and enforce per-sandbox network isolation; add authentication and transport security before multi-tenant production use |

Scheduler accounting and safe cleanup remain correctness gates, not solved
details. Reservation resizing is deferred until accounting can remain intact.

## Test Plan

- **API and validation:** Verify `SandboxPool`/`SandboxNode` names, scope,
  positive CPU/memory requirements, selector validation, immutability, and
  Node UID binding.
- **Controller recovery:** Test serialized allocation, pending-allocation
  crash recovery, idempotent budget recomputation, node replacement, selector
  changes, and finalizer-held capacity.
- **Scheduler accounting:** In multi-node Kind, race regular Pod scheduling
  with placeholder creation; prove no new sandbox admission is reported until
  the placeholder Pod is accounted and its resource requests match.
- **Node manager:** Test local capacity admission under concurrent requests,
  VM startup/health failure rollback, heartbeat staleness, deletion idempotency,
  and cleanup before reservation release.
- **Control plane:** Test node selection, explicit rejection failover,
  ambiguous-result rollback to the original node, `/init` retry behavior,
  `ready`/`deleting` transitions, and TTL/idle GC retries.
- **Proxy/network:** Test routing headers and target port, connection
  keep-alive isolation, `VETH_IP` forwarding, envd socat access to loopback
  listeners, external egress, slot isolation, and network-state restore with
  stale-neighbor cleanup.
- **Failure injection:** Remove or mismatch a placeholder Pod, make a node API
  unreachable, crash controllers between journal steps, and verify that
  admissions stop while reservations and cleanup state remain recoverable.

## Alternatives

- **One Kubernetes Pod per sandbox:** Preserves native per-session lifecycle
  but keeps API-server/scheduler/kubelet work on the hot path.
- **Reserve resources only in AgentCube state:** Simpler, but Kubernetes
  scheduler remains unaware of capacity consumed by out-of-band VMs.
- **Store node address in `EntryPoints`:** Couples node selection with
  application entry-point data; a separate `NodeIP` is clearer for VM-pool
  sessions.
- **Use an application-layer proxy:** Would terminate or understand protocols;
  the proposed node proxy remains L4 and relays the original stream.
- **Enable connection pooling to the node proxy:** Deferred. Safe reuse would
  need pools partitioned by sandbox ID and port, so initial routing disables
  keep-alive.

## Implementation Plan

1. Resolve the scheduler-accounting and reservation-cleanup invariants,
   including placeholder Pod loss and node unreachability.
2. Finalize and implement the pool APIs, controller allocation journal, and
   node placeholder accounting.
3. Implement node-manager admission, VM lifecycle, local resource ledger, and
   cleanup/finalizer integration.
4. Implement Workload Manager selection, create/init rollback, `SandboxInfo`
   lifecycle, and deletion/GC retry behavior.
5. Integrate Router forwarding with the node proxy and envd socat endpoint.
6. Run multi-node lifecycle, scheduler-race, network, and failure-injection E2E
   suites before enabling the backend for production traffic.

## Source Proposals

- [PR #615: Placeholder Pod Resource Pool for VM-Based Sandboxes](https://github.com/volcano-sh/agentcube/pull/615) — cluster budget, `SandboxPool`/`SandboxNode`, placeholder Pod accounting and controller behavior.
- [PR #664: Control Plane and Data Path for SandboxPool VM Sandboxes](https://github.com/volcano-sh/agentcube/pull/664) — E2B lifecycle, Workload Manager/node-manager API, `NodeIP`, envd `/init`, session state, and GC.
- [PR #672: Node-local Sandbox Proxy for VM-Based Sandboxes](https://github.com/volcano-sh/agentcube/pull/672) — per-slot network, TC forwarding, L4 proxy, state file, and envd/socat-compatible guest addressing.
