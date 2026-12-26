---
title: Control Plane and Data Path for SandboxPool VM Sandboxes
authors:
  - "@acsoto"
reviewers:
  - "@zhzhuang-zju"
approvers:
  - TBD
creation-date: 2026-12-26
last-updated: 2026-12-26
status: draft
tracking-issue: "https://github.com/volcano-sh/agentcube/issues/430"
---

# Control Plane and Data Path for SandboxPool VM Sandboxes

## Summary

This proposal defines the control-plane and data-path contract across `router`, `workload-manager`, the Redis/Valkey store, `sandbox-manager`, and `sandbox-proxy` for VM-pool sandboxes in AgentCube.

## Motivation

VM-pool sandboxes run directly on nodes via `sandbox-manager` and `sandbox-proxy`. `router`, `workload-manager`, and the session store need an explicit contract for lifecycle APIs, session state, garbage collection, and data-plane routing.

### Goals

- Integrate VM-pool sandboxes with the existing E2B control-plane and data-plane entrypoints.
- Define the HTTP contract between `workload-manager` and `sandbox-manager`, including failover and rollback behavior.
- Extend `SandboxInfo` with `NodeIP` for routing, `SandboxNodeUID` for session cleanup, and `deleting` for explicit deletion and GC.
- Define `envd /init` and data-plane forwarding through `sandbox-proxy`.

### Non-Goals

- Multi-tenancy, API key authentication, and transport encryption to node agents (deferred beyond v1).
- Mixing Pod-backed and VM-pool-backed sessions in the same Redis instance in v1 (single backend per deployment).
- Node discovery/scheduling internals, runtime internals, warm pools, snapshots, or pause/resume.

## Proposal

```mermaid
flowchart LR
    SDK(["E2B SDK"]) --> Router
    subgraph Control["Control Plane"]
        Router["router"] -->|"Create / TTL / Delete"| WM["workload-manager"]
        Router <-->|"Lookup / Refresh idle"| Store[("Redis / Valkey")]
        WM <-->|"Read / Write session"| Store
    end
    subgraph Node["Node"]
        SM["sandbox-manager"]
        SP["sandbox-proxy"]
    end
    WM -->|"HTTP :30090"| SM
    WM -->|"POST /init"| SP
    Router -->|"Data plane :10443"| SP
```

### Component Boundaries

- `router`: Serves E2B control-plane APIs (`GET` reads Store directly; mutations call `workload-manager`), routes data-plane traffic by `Host: <port>-<sandboxID>.<domain>`, refreshes idle expiry, and blocks external access to internal `envd` paths on `:49983`.
- `workload-manager`: Sole writer of `SandboxInfo`; manages sandbox lifecycle, `envd /init`, and GC using the target node's `NodeIP`.
- `sandbox-manager`: Node-local runtime (VM start/stop and `:49983/health` readiness); unaware of E2B sessions or `/init`.
- `sandbox-proxy`: Node-local L4 proxy (default `:10443`, configurable); routes HTTP traffic to the target VM via `X-Sandbox-Id` and `X-Sandbox-Port`.

## Design Details

### 1. E2B Control Plane (`SDK -> router -> workload-manager`)

Reuses existing `router -> workload-manager` endpoints:

| E2B API | `router` action | `sandbox-manager` call | Behavior |
| --- | --- | --- | --- |
| `POST /v2/sandboxes` | `POST /v1/e2b/sandboxes` | `POST /v1/sandboxes` | Returns `201` with sandbox connection info (`sandboxID`, `templateID`, `clientID`, `envdVersion`, `envdAccessToken`) |
| `GET /sandboxes/{id}` | Direct Redis read | None | Active (`ready`) and unexpired only; `deleting` returns `404` |
| `GET /v2/sandboxes` | Direct Redis read | None | Filters `state`/`metadata` with cursor pagination (`limit`/`nextToken`/`X-Next-Token`) |
| `POST /sandboxes/{id}/timeout` | `PATCH /v1/sandboxes/{id}/ttl` (`mode=set`) | None | Atomically sets `ExpiresAt = min(now + timeout, MaxExpiresAt)`, returns `204` |
| `POST /v2/sandboxes/{id}/connect` | `PATCH /v1/sandboxes/{id}/ttl` (`mode=extend`) | None | Extends `ExpiresAt = min(max(ExpiresAt, now + timeout), MaxExpiresAt)` (default `300s`), returns `200` + `SandboxDetail` |
| `DELETE /sandboxes/{id}` | `DELETE /v1/sandboxes/{id}` | `DELETE /v1/sandboxes/{id}` | Marks `deleting` -> deletes VM -> removes Redis entry, returns `204` |

Explicit deletion and GC operate directly from `NodeIP` in Redis without re-fetching `CodeInterpreter` CRs.

### 2. `workload-manager` <-> `sandbox-manager` (HTTP JSON, default `:30090`)

**Create: `POST http://<nodeIP>:30090/v1/sandboxes`**

```json
// Request (sandboxId is always sessionID)
{
  "sandboxId": "<sessionID>",
  "image": "<resolved-image>",
  "cpus": 1,
  "memory": "512Mi"
}

// Response (200 OK)
{
  "sandboxId": "<sessionID>",
  "status": "ready"
}
```

| Outcome | `workload-manager` behavior |
| --- | --- |
| `200 OK` (`sandboxId` matches, `status` is `"ready"`) | Call `envd /init` via `<nodeIP>:<proxyPort>`, then write Redis `status=ready` |
| `400` (invalid request) | Return `400` immediately |
| `409` (duplicate `sandboxId`) | Fail without switching nodes or deleting the existing sandbox |
| `503` (rejected before VM launch because the node is not ready, resources are insufficient, or no network slots are free) | Try the next candidate node. Return `503` if all candidates are exhausted |
| Unknown outcome (`500` / timeout / disconnect) | Never switch nodes. Send a best-effort `DELETE` to the original `NodeIP` |

**Delete: `DELETE http://<nodeIP>:30090/v1/sandboxes/{sandboxId}`**

| Outcome | `workload-manager` behavior |
| --- | --- |
| `200 OK` / `404 Not Found` | Idempotent success; delete Redis entry |
| `500` / timeout / disconnect | Keep `deleting` entry (with backoff) for next GC retry on `NodeIP` |

### 3. Data-Plane Routing and `envd /init`

- `router` terminates external HTTPS, cleans paths, and keeps the existing full internal `envd` path blocklist on `:49983` (`403`).
- In `proxySandbox`, `router` checks `NodeIP != ""` before Pod `EntryPoints`. For VM-pool sessions, `router` forwards HTTP to `<NodeIP>:<proxyPort>` (default `:10443`, configurable), overwrites `X-Sandbox-Id` and `X-Sandbox-Port`, and sets `DisableKeepAlives: true` so an L4 first-packet proxy never reuses a TCP stream across sandboxes.

**`envd` init (`workload-manager` -> `sandbox-proxy` -> `envd`)**:

```http
POST http://<nodeIP>:<proxyPort>/init
X-Sandbox-Id: <sessionID>
X-Sandbox-Port: 49983
Content-Type: application/json

{"accessToken": "<token>", "envVars": {"KEY": "VALUE"}}

# Response: 204 No Content (or 200 OK)
# Header: X-Envd-Version: <semver>
```

- Preserves existing `200`/`204` status handling, `X-Envd-Version` validation, `DisableKeepAlives: true`, and retries on transport errors, `429`, and `5xx`.
- If `/init` or the subsequent Redis write fails (no session persisted yet), `workload-manager` issues a best-effort `DELETE` rollback to the original `NodeIP`.

### 4. Session Data Model (`SandboxInfo`)

VM-pool sessions reuse the existing Redis keys, GC indexes, and `ready` status (mapped to `running` in E2B responses).

```go
const (
    SandboxStatusReady    = "ready"    // existing active state
    SandboxStatusDeleting = "deleting" // new: in-flight deletion / GC retry
)

type SandboxInfo struct {
    // ... existing fields unchanged ...
    EntryPoints    []SandboxEntryPoint `json:"entryPoints,omitempty"`    // empty for VM-pool sessions
    Status         string              `json:"status"`                   // ready | deleting
    NodeIP         string              `json:"nodeIP,omitempty"`         // manager and proxy address
    SandboxNodeUID string              `json:"sandboxNodeUID,omitempty"` // SandboxNode.metadata.uid
}
```

- Written once with `status=ready` after VM creation and `/init` succeed.
- Before calling node `DELETE`, explicit deletion and GC atomically mark `status=deleting`, remove the session from `session:idle_expiry`, and advance `session:expiry` to a retry backoff time (GC also re-verifies expiry).

#### SandboxNode removal

`workload-manager` watches `SandboxNode` resources. When a `SandboxNode` is marked for deletion, it invalidates sessions associated with its UID in the store. `sandbox-manager` handles VM teardown on the node.

### 5. Sequence Diagrams

#### Create and `envd /init`

```mermaid
sequenceDiagram
    autonumber
    participant SDK as E2B SDK
    participant Router as router
    participant Redis
    participant WM as workload-manager
    participant SM as sandbox-manager
    participant SP as sandbox-proxy

    SDK->>Router: POST /v2/sandboxes
    Router->>WM: POST /v1/e2b/sandboxes
    WM->>WM: Resolve CodeInterpreter and select SandboxNode (NodeIP, UID)
    WM->>SM: POST http://<nodeIP>:30090/v1/sandboxes
    SM-->>WM: 200 OK (status=ready)
    WM->>SP: POST http://<nodeIP>:<proxyPort>/init (X-Sandbox-Id, X-Sandbox-Port: 49983)
    SP-->>WM: 204 No Content (X-Envd-Version)
    WM->>Redis: Store SandboxInfo (status=ready, NodeIP, SandboxNodeUID)
    WM-->>Router: 200 OK (CreateE2BSandboxResponse)
    Router-->>SDK: 201 Created (sandbox connection info)
```

#### Delete and GC

```mermaid
sequenceDiagram
    autonumber
    participant Trigger as DELETE API / GC
    participant WM as workload-manager
    participant Redis
    participant SM as sandbox-manager

    Trigger->>WM: Delete (explicit or TTL / idle expiry)
    WM->>Redis: Atomically set status=deleting, ZREM idle index, advance expiry backoff
    WM->>SM: DELETE http://<nodeIP>:30090/v1/sandboxes/{sandboxId}
    alt 200 OK or 404 Not Found
        SM-->>WM: 200 / 404 (idempotent success)
        WM->>Redis: Delete SandboxInfo
    else Unreachable / timeout / 500
        Note over WM,Redis: Keep deleting entry with backoff for next GC retry on NodeIP
    end
```

## Risks and Mitigations

- **IP reuse** can send requests to a replacement node before session cleanup completes. The UID scopes cleanup but does not authenticate the destination. v1 assumes a trusted node network and globally unique sandbox IDs.
- **L4 proxy keep-alive cross-sandbox stream reuse**: Disable HTTP Keep-Alive on `router` (when `NodeIP != ""`) and `workload-manager` `/init` calls to `sandbox-proxy`.
- **Orphan VM when best-effort rollback fails**: If `/init` or Redis write fails before session persistence and rollback `DELETE` also fails, no Redis entry exists for GC; accepted for v1 simplicity and can be covered by periodic node-vs-store reconciliation later.
- **Unreachable node starving GC**: Advance `session:expiry` to a retry backoff when marking `deleting` and remove from `session:idle_expiry`.

## Test Plan

- Unit tests for atomic `BeginSandboxDeletion` (marks `deleting`, removes idle entry, advances expiry backoff, rejects non-expired sessions in GC mode).
- Unit tests for failover on pre-launch `503`, no retry or rollback on duplicate `409`, same-node rollback on unknown outcomes or `/init` failure, and delete/GC retry.
- Verify that deleting a `SandboxNode` invalidates only its sessions, even if a replacement reuses its name and IP.
- Unit tests for `router` forwarding to `<NodeIP>:<proxyPort>` with `X-Sandbox-Id`/`X-Sandbox-Port`, `DisableKeepAlives`, empty `EntryPoints` handling, `deleting -> 404`, and `:49983` internal path blocking.
- Existing E2B Python/JS SDK E2E suite against a VM-pool deployment.

## Alternatives

- **Pre-write `creating` placeholder before node `POST`**: Closes the rollback-failure orphan window but adds extra Redis Lua transitions; deferred to follow-up reconciliation if needed.
- **Store `<nodeIP>:<proxyPort>` in `EntryPoints`**: Bakes proxy port into Redis records and mixes native multi-port routing with node addressing; standalone `NodeIP` is cleaner.
