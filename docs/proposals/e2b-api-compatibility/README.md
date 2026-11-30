---
title: E2B API Compatibility Layer for AgentCube
authors:
  - "@acsoto"
reviewers:
  - TBD
approvers:
  - TBD
creation-date: 2026-11-23
last-updated: 2026-11-30
status: draft
tracking-issue: "https://github.com/volcano-sh/agentcube/issues/257"
---

# E2B API Compatibility Layer for AgentCube

## Summary

This proposal adds E2B protocol compatibility to AgentCube so unmodified `e2b` and `e2b-code-interpreter` SDKs can run against Kubernetes-native sandboxes without introducing a new service or re-implementing `envd` in PicoD:

1. **Built-in E2B module in `agentcube-router`**: Enabled by default (`--enable-e2b=true`) and fail-closed until configured. When `--e2b-domain` is set, `Host` dispatch routes `api.<E2B_DOMAIN>` to the E2B control plane and `<port>-<sandboxID>.<E2B_DOMAIN>` to a streaming data-plane proxy, leaving native AgentCube traffic unchanged.
2. **Protocol-agnostic WorkloadManager and Store**: WorkloadManager and Redis/Valkey only add generic session lifecycle primitives (`TTL`, `Metadata`, `DisableIdleTimeout`, `WorkloadKind`, `MaxExpiresAt`, owner listing, and `PATCH .../ttl`). They have zero awareness of E2B or `envd`, and Router keeps zero Kubernetes write permissions.
3. **Reuse upstream `envd` and `code-interpreter`**: Opt-in `CodeInterpreter` templates (`authMode: none`) run Apache-2.0 `envd` (`49983`) and `code-interpreter` (`49999`), keeping PicoD focused on AgentCube's native workflow.

## Motivation

Many AI frameworks integrate with E2B's REST and ConnectRPC protocol. Running a separate `e2b-gateway` service just to translate those requests would duplicate `agentcube-router`'s existing store connections, WorkloadManager mTLS/ServiceAccount client, identity JWT signing, TLS setup, and Helm wiring. Embedding the adapter inside `agentcube-router` behind `Host`-based routing keeps the two-component topology intact.

### Goals

- Support unmodified `e2b` (Python/JS) and `e2b-code-interpreter` SDKs for sandbox lifecycle, commands, files, stateful code execution, and custom ports (`get_host(port)`).
- Support both direct `Sandbox` creation and `SandboxWarmPool` claims.
- Isolate E2B traffic cleanly from native AgentCube paths and fail closed when unconfigured.

### Non-Goals

- Adding a new standalone gateway component or image.
- Re-implementing `envd` or a Jupyter server inside PicoD.
- Mapping `AgentRuntime` CRDs to E2B sandboxes.
- Template build APIs (`POST /v3/templates`), `pause`/`resume`/`autoPause`, snapshots, or network policies (`allowInternetAccess: false`, `network`) — these return `501 Not Implemented`.

## Proposal

```text
Official E2B SDKs (e2b / e2b-code-interpreter)
  │  (HTTPS via Router --enable-tls or wildcard TLS Ingress preserving Host)
  └──▶ [agentcube-router] (--enable-e2b=true, fail-closed)
         ├── Host: api.<E2B_DOMAIN> (X-API-Key auth)
         │     ├── direct Store reads (list / get) + CodeInterpreter informer (read-only)
         │     ├── WorkloadManager HTTP/2+mTLS + X-AgentCube-User-Identity (create / TTL / delete)
         │     └── Pod :49983/init (rolls back via WM DELETE on failure)
         ├── Host: <port>-<sandboxID>.<E2B_DOMAIN>
         │     └── E2B Data Plane Proxy (bypasses OIDC, PicoD JWT & concurrency semaphore)
         │           ├── :49983  envd (ConnectRPC, /files; blocks external /init)
         │           ├── :49999  code-interpreter (requires X-Access-Token)
         │           └── :<port> user services
         └── Other Hosts / Native Paths (/v1/namespaces/...)
               └── Existing Router Gin Engine (rejects E2B sessions)
```

### Supported API Surface (Phase 1)

| Layer | Endpoints | Notes |
| :--- | :--- | :--- |
| **Sandboxes** | `POST /v2/sandboxes` (and `/sandboxes`), `GET /v2/sandboxes` (and `/sandboxes`), `GET /sandboxes/{id}`, `DELETE /sandboxes/{id}`, `POST /sandboxes/{id}/timeout`, `POST /v2/sandboxes/{id}/connect` (and `/sandboxes/{id}/connect`) | Scoped to `(ownerId, namespace)` from API key. Omitted `timeout` defaults to `300s`. `connect` only extends (`max(current, now + timeout)`); `/timeout` resets to `now + timeout`. Unsupported policies return `501`. |
| **Templates** | `GET /templates`, `GET /templates/{id}` | Read-only view of opt-in `CodeInterpreter` CRDs in caller's namespace. Mutations return `501`. |
| **Data Plane** | `<port>-<sandboxID>.<E2B_DOMAIN>/*` | Proxies HTTP and WebSocket/ConnectRPC streams to `49983`, `49999`, and user ports. |

## Design Details

### 1. Router Dispatch, TLS, and RBAC

- **Fail-closed defaults**: Without `--e2b-domain`, Router intercepts no `Host` and native traffic is untouched. If the `e2b-api-keys` Secret is missing or empty, E2B API calls return `401`.
- **Two-way isolation**: Data-plane proxy requests bypass native OIDC, PicoD JWT injection, and the native concurrency semaphore (so long-lived streams don't starve native invocations). Native `/v1/namespaces/.../invocations/*` paths reject E2B sessions so callers cannot bypass proxy guards.
- **TLS & RBAC**: E2B SDKs expect HTTPS (`api.<domain>` and `*.<domain>`), either via Router `--enable-tls` or wildcard TLS termination at Ingress. Router adds read-only `get/list/watch` on `codeinterpreters` (logging a warning and failing closed if RBAC hasn't been updated yet) and `get` on `e2b-api-keys`, with zero K8s workload write permissions.

### 2. WorkloadManager and Store Contract

- **Ownership & `WorkloadKind`**: API keys in `e2b-api-keys` (SHA-256 hex) map to `(ownerId, namespace)`, which Router forwards via signed `X-AgentCube-User-Identity`. WorkloadManager persists `WorkloadKind` and `MaxExpiresAt` on `SandboxInfo` and enforces owner, namespace, and kind checks on `PATCH /ttl` and `DELETE`.
- **Direct Store reads**: Router reads `ListActiveSandboxes` (`owner:<ownerID>:sessions`) and `GetSandboxBySessionID` directly from Redis/Valkey instead of adding pass-through GET endpoints on WorkloadManager.
- **Cluster-safe TTL updates & idle opt-out**: `UpdateSandboxExpiry` updates the session record (`SetXX`) and expiry index (`ZAdd`) in both Redis and Valkey without multi-key Lua scripts. Sessions with `DisableIdleTimeout: true` are skipped in `UpdateSessionLastActivity` and GC idle checks so they are governed strictly by `ExpiresAt`, while direct CodeInterpreter `ShutdownTime` is capped at `MaxSessionDuration`.
- **Session IDs**: Reuses AgentCube's 36-char UUID `SessionID` as `sandboxID` (`<port>-<uuid>` stays under the 63-char DNS label limit).

### 3. In-Sandbox Runtime, Proxy Guards, and Templates

- **Router-driven `envd /init`**: Once WorkloadManager returns `PodIP`, Router calls `POST http://<podIP>:49983/init` (with redirects disabled) to inject `envVars` and the per-sandbox access token; on failure it calls WorkloadManager `DELETE` to roll back.
- **Pod NetworkPolicy**: E2B-enabled templates must pair with a Pod NetworkPolicy restricting ingress on `49983` and `49999` to `agentcube-router` only, preventing peer Pods from pre-initializing warm Pods or bypassing Router's `/init` block (`403`) and `49999` `X-Access-Token` check (`401`).
- **Opt-in templates**: Only `CodeInterpreter` CRDs labeled `e2b.agentcube.io/enabled: "true"` are exposed, resolved by CRD name or `e2b.agentcube.io/aliases` (`409` on duplicate aliases).

## Risks and Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| **Default-on E2B in unconfigured clusters** | Accidental exposure or startup failure | Fail closed when `--e2b-domain` or `e2b-api-keys` is absent; graceful RBAC fallback; `--enable-e2b=false` opt-out. |
| **Direct Pod access to `49983` / `49999`** | Peer Pod hijacks warm Pod or bypasses token check | Restrict `49983` and `49999` ingress to Router via Pod NetworkPolicy; block `/init` and check `X-Access-Token` at proxy. |
| **Cross-path leakage or idle-GC starvation** | Native path reaches E2B Pod or idle-exempt traffic blocks GC | Reject E2B sessions on native paths; require E2B session marker on proxy; skip `idleExpiryIndexKey` for `DisableIdleTimeout`. |
| **Pod/Claim leak on `/init` failure** | Orphaned cluster resources | Router triggers WorkloadManager `DELETE` rollback whenever `/init` fails. |

## Alternatives

1. **Separate `agentcube-e2b-gateway` service**: Duplicates Router's store, mTLS client, identity Secret, TLS, and Helm setup for thin protocol translation.
2. **Kubernetes writes in Router**: Breaks WorkloadManager's single ownership of K8s lifecycle and GC.
3. **Implement `envd` inside PicoD**: High ongoing maintenance cost across ConnectRPC, PTY, file watching, and Jupyter kernels when Apache-2.0 `envd` already exists.

## Implementation Plan

- **Phase 1 (#521) — Lifecycle & Store Primitives**: `TTL`/`Metadata`/`DisableIdleTimeout`/`WorkloadKind`/`MaxExpiresAt`, Redis/Valkey `UpdateSandboxExpiry` and `ListActiveSandboxes`, `UpdateSessionLastActivity` idle-exempt skip, and WorkloadManager `PATCH /v1/code-interpreter/sessions/:sessionId/ttl`.
- **Phase 2 — Router E2B Module**: `--enable-e2b` / `--e2b-domain` Host dispatch, native E2B-session rejection, Platform API + Router-side `envd /init`, API key Secret auth, read-only `CodeInterpreter` informer, `--enable-auth` Router delegation, data-plane proxy, and Helm RBAC/TLS docs.
- **Phase 3 — Reference Image & E2E**: `envd` + `code-interpreter` Dockerfile/manifests with NetworkPolicy and official `e2b` / `e2b-code-interpreter` SDK Kind E2E tests.
