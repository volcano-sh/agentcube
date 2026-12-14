---
title: E2B API Compatibility Layer for AgentCube
authors:
  - "@acsoto"
reviewers:
  - TBD
approvers:
  - TBD
creation-date: 2026-11-23
last-updated: 2026-12-14
status: draft
tracking-issue: "https://github.com/volcano-sh/agentcube/issues/257"
---

# E2B API Compatibility Layer for AgentCube

## Summary

This proposal adds E2B protocol compatibility to AgentCube so unmodified `e2b` and `e2b-code-interpreter` SDKs can run against Kubernetes-native sandboxes without introducing a new service or re-implementing `envd` in PicoD:

1. **Built-in E2B module in `agentcube-router`**: Enabled out of the box with no extra flags or domain configuration, and fail-closed until `e2b-api-keys` is configured. E2B control-plane routes (`/v2/sandboxes`, `/sandboxes/*`, etc.) coexist directly on the Router without conflicting with native `/v1/namespaces/...` paths, while `<port>-<sandboxID>.*` hosts dispatch to a streaming data-plane proxy.
2. **Protocol-agnostic WorkloadManager and Store**: WorkloadManager and Redis/Valkey only add generic session lifecycle primitives (`TTL`, `Metadata`, `WorkloadKind`, `MaxExpiresAt`, owner listing, and `PATCH .../ttl`). They have zero awareness of E2B or `envd`, and Router keeps zero Kubernetes write permissions.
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
- Template APIs (`/templates`, `POST /v3/templates`), `pause`/`resume`/`autoPause`, snapshots, or egress network policies (`allowInternetAccess: false`, `allowOut`/`denyOut`) — these return `501 Not Implemented`.

## Proposal

```text
Official E2B SDKs (e2b / e2b-code-interpreter)
  │  (HTTPS via Router --enable-tls or wildcard TLS Ingress preserving Host)
  └──▶ [agentcube-router] (E2B built-in, fail-closed without e2b-api-keys)
         ├── Control Plane Paths (/v2/sandboxes, /sandboxes/*, X-API-Key auth)
         │     ├── direct Store reads (list / get) + CodeInterpreter informer (read-only)
         │     ├── WorkloadManager HTTP/2+mTLS + X-AgentCube-User-Identity (create / TTL / delete)
         │     └── Pod :49983/init (rolls back via WM DELETE on failure)
         ├── Data Plane Host (<port>-<sandboxID>.*)
         │     └── E2B Data Plane Proxy (bypasses OIDC, PicoD JWT & concurrency semaphore)
         │           ├── :49983  envd (ConnectRPC, /files; blocks external /init, requires X-Access-Token)
         │           ├── :49999  code-interpreter (Router verifies E2B-Traffic-Access-Token when public traffic is disabled)
         │           └── :<port> user services (Router verifies E2B-Traffic-Access-Token when public traffic is disabled)
         └── Native Paths (/v1/namespaces/...)
               └── Existing Router Gin Engine (rejects E2B sessions)
```

### Supported API Surface

#### Control Plane (`Host: api.<E2B_DOMAIN>`)

All sandbox endpoints require `X-API-Key` (scoped to `(ownerId, namespace)` via `e2b-api-keys`).

| Endpoint | Status | Backend | Behavior |
| :--- | :--- | :--- | :--- |
| `POST /v2/sandboxes` (and `/sandboxes`) | `201` | WM `POST /v1/code-interpreter` + Pod `:49983/init` | Create sandbox (default `300s` TTL) and initialize `envVars`/token; roll back via WM `DELETE` on `/init` failure. |
| `GET /v2/sandboxes` (and `/sandboxes`) | `200` | Store `ListActiveSandboxes` | List active E2B sandboxes with `metadata`/`state` filters and cursor pagination (`X-Next-Token`). |
| `GET /sandboxes/{id}` | `200` | Store `GetSandboxBySessionID` | Return sandbox details for the owner (`404` otherwise). |
| `DELETE /sandboxes/{id}` | `204` | WM `DELETE .../sessions/{id}` | Delete the underlying `Sandbox`/`SandboxClaim` and Store entry. |
| `POST /sandboxes/{id}/timeout` | `204` | WM `PATCH .../ttl` (`mode: set`) | Reset `ExpiresAt` to `now + timeout` (capped by `MaxSessionDuration`). |
| `POST /v2/sandboxes/{id}/connect` (and `/sandboxes/{id}/connect`) | `200` | WM `PATCH .../ttl` (`mode: extend`) | Extend `ExpiresAt` to `max(current, now + timeout)` (default `300s`) and return connection info. |
| `GET /health` | `200` | Router | Control-plane liveness check (no auth). |

Unsupported endpoints (Template APIs, `pause`/`resume`/`fork`, snapshots) and unsupported create policies (`autoPause`, egress rules, `volumeMounts`) return `501 Not Implemented`.

#### Data Plane (`Host: <port>-<sandboxID>.<E2B_DOMAIN>`)

Proxies streaming traffic directly to `http://<podIP>:<port>` for active E2B sessions, bypassing native OIDC, PicoD JWT injection, and the native concurrency semaphore, while refreshing `UpdateSessionLastActivity`.

| Port | Target | Auth & Guards | Traffic |
| :--- | :--- | :--- | :--- |
| `:49983` | `envd` | `X-Access-Token` verified by `envd`; Router blocks internal control paths (`/init`, `/freeze`, etc.) with `403` | REST (`/files`, `/envs`, `/metrics`, `/health`) & ConnectRPC (`Filesystem`, `Process`) |
| `:49999` | `code-interpreter` | `E2B-Traffic-Access-Token` verified by Router when public traffic is disabled | `/execute` (NDJSON stream), `/contexts`, `/health` |
| `:<port>` | User services | `E2B-Traffic-Access-Token` verified by Router when public traffic is disabled | HTTP, SSE, and WebSocket (`sandbox.get_host(port)`) |

## Design Details

### 1. Router Dispatch, TLS, and RBAC

- **Zero-config, fail-closed defaults**: E2B control-plane paths do not overlap with native `/v1/namespaces/...` paths, and data-plane requests are identified directly from the `<port>-<uuid>.*` `Host` prefix (with response `domain` inferred from `api.<domain>` when present). If the `e2b-api-keys` Secret is missing or empty, E2B API calls return `401` and native traffic is untouched.
- **Two-way isolation**: Data-plane proxy requests bypass native OIDC, PicoD JWT injection, and the native concurrency semaphore (so long-lived streams don't starve native invocations). Native `/v1/namespaces/.../invocations/*` paths reject E2B sessions so callers cannot bypass proxy guards.
- **TLS & RBAC**: E2B SDKs expect HTTPS (`api.<domain>` and `*.<domain>`), either via Router `--enable-tls` or wildcard TLS termination at Ingress. Router adds read-only `get/list/watch` on `codeinterpreters` (logging a warning and failing closed if RBAC hasn't been updated yet) and `get` on `e2b-api-keys`, with zero K8s workload write permissions.

### 2. WorkloadManager and Store Contract

- **Ownership & `WorkloadKind`**: API keys in `e2b-api-keys` (SHA-256 hex) map to `(ownerId, namespace)`, which Router forwards via signed `X-AgentCube-User-Identity`. WorkloadManager persists `WorkloadKind` and `MaxExpiresAt` on `SandboxInfo` and enforces owner, namespace, and kind checks on `PATCH /ttl` and `DELETE`.
- **Direct Store reads**: Router reads `ListActiveSandboxes` (`owner:<ownerID>:sessions`) and `GetSandboxBySessionID` directly from Redis/Valkey.
- **Cluster-safe TTL updates & idle timeout**: `UpdateSandboxExpiry` updates the session record (`SetXX`) and expiry index (`ZAdd`) in both Redis and Valkey. AgentCube's existing idle timeout (`CodeInterpreter.Spec.SessionTimeout`) continues to work alongside `ExpiresAt` (refreshed on E2B data-plane traffic via `UpdateSessionLastActivity`), while direct CodeInterpreter `ShutdownTime` is capped at `MaxSessionDuration`.
- **Session IDs**: Reuses AgentCube's 36-char UUID `SessionID` as `sandboxID` (`<port>-<uuid>` stays under the 63-char DNS label limit).

### 3. In-Sandbox Runtime, Proxy Guards, and Templates

- **Router-driven `envd /init`**: Once WorkloadManager returns `PodIP`, Router calls `POST http://<podIP>:49983/init` (with redirects disabled) to inject `envVars` and the per-sandbox access token; on failure it calls WorkloadManager `DELETE` to roll back.
- **Pod NetworkPolicy & inbound traffic auth**: E2B-enabled templates must pair with a Pod NetworkPolicy restricting ingress on `49983` and `49999` to `agentcube-router` only, preventing peer Pods from pre-initializing warm Pods on `49983` or reaching `49999` directly. Because upstream `code-interpreter` (`49999`) has no built-in auth, Router enforces `E2B-Traffic-Access-Token` (issued via `trafficAccessToken` on `POST /v2/sandboxes` when public traffic is disabled) for `49999` and other non-`49983` ports across both Python and JS SDKs, while `envd` (`49983`) continues to verify `X-Access-Token`.
- **Opt-in templates**: Only `CodeInterpreter` CRDs labeled `e2b.agentcube.io/enabled: "true"` can be used to create sandboxes (`POST /v2/sandboxes`), resolved by CRD name or `e2b.agentcube.io/aliases` (`409` on duplicate aliases).

## Risks and Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| **Default-on E2B in unconfigured clusters** | Accidental exposure or startup failure | Fail closed (`401`) when `e2b-api-keys` is absent; graceful RBAC fallback when `codeinterpreters` cannot be listed. |
| **Direct Pod access to `49983` / `49999`** | Peer Pod hijacks warm Pod or bypasses token check | Restrict `49983` and `49999` ingress to Router via Pod NetworkPolicy; block `/init` and verify `E2B-Traffic-Access-Token` at proxy. |
| **Cross-path leakage** | Native path reaches E2B Pod | Reject E2B sessions on native paths; require E2B session marker on proxy. |
| **Pod/Claim leak on `/init` failure** | Orphaned cluster resources | Router triggers WorkloadManager `DELETE` rollback whenever `/init` fails. |

## Alternatives

1. **Separate `agentcube-e2b-gateway` service**: Duplicates Router's store, mTLS client, identity Secret, TLS, and Helm setup for thin protocol translation.
2. **Kubernetes writes in Router**: Breaks WorkloadManager's single ownership of K8s lifecycle and GC.
3. **Implement `envd` inside PicoD**: High ongoing maintenance cost across ConnectRPC, PTY, file watching, and Jupyter kernels when Apache-2.0 `envd` already exists.

## Implementation Plan

- **Phase 1 — Core Lifecycle & Store Primitives**: Add generic session TTL updates, owner-indexed active listing, and ownership/kind enforcement in Store and WorkloadManager.
- **Phase 2 — Built-in Router E2B Support**: Add Host-based dispatch, E2B control-plane APIs with `envd /init`, API key Secret auth, streaming data-plane proxy, and Helm RBAC/TLS configuration in `agentcube-router`.
- **Phase 3 — Reference Image & E2E**: Publish reference `envd` + `code-interpreter` template manifests (with Pod NetworkPolicy) and official `e2b` / `e2b-code-interpreter` SDK E2E tests.
