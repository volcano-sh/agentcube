---
title: E2B API Compatibility Layer for AgentCube
authors:
  - "@acsoto"
reviewers:
  - TBD
approvers:
  - TBD
creation-date: 2026-11-23
last-updated: 2026-12-16
status: draft
tracking-issue: "https://github.com/volcano-sh/agentcube/issues/257"
---

# E2B API Compatibility Layer for AgentCube

## Summary

This proposal adds E2B protocol compatibility to AgentCube so unmodified `e2b` and `e2b-code-interpreter` SDKs can run against Kubernetes-native sandboxes without introducing a new service or re-implementing `envd` in PicoD:

1. **WorkloadManager owns sandbox lifecycle, `envd` init, and Store writes**: Treat `envd` alongside PicoD as an in-sandbox daemon managed by WorkloadManager behind a dedicated `POST /v1/e2b/sandboxes` endpoint (sharing internal `CodeInterpreter` Pod/WarmPool creation and rollback without polluting native `POST /v1/code-interpreter`). WorkloadManager resolves the `CodeInterpreter` CR by `metadata.name`, creates or claims the Pod, runs `POST http://<podIP>:49983/init` (rolling back the Pod and placeholder on failure), and persists the complete `SandboxInfo` to Redis/Valkey.
2. **Thin E2B adapter in `agentcube-router`**: Router stays a thin protocol translator and streaming data-plane proxy with zero new K8s CR permissions or cross-service rollback logic. Read endpoints query Redis/Valkey directly; write endpoints forward to WorkloadManager and translate responses to E2B JSON; `<port>-<sandboxID>.*` hosts proxy directly to `http://<podIP>:<port>`.
3. **Reuse upstream `envd` and `code-interpreter`**: Standard `CodeInterpreter` CRs (`authMode: none`, no custom template labels or CRD schema changes) run Apache-2.0 `envd` (`49983`) and `code-interpreter` (`49999`), keeping PicoD focused on AgentCube's native workflow.

## Motivation

Many AI frameworks integrate with E2B's REST and ConnectRPC protocol. Running a separate `e2b-gateway` service just to translate those requests would duplicate `agentcube-router`'s existing store connections, WorkloadManager mTLS/ServiceAccount client, identity JWT signing, TLS setup, and Helm wiring. Embedding the adapter inside `agentcube-router` behind `Host`-based routing keeps the two-component topology intact.

### Goals

- Support unmodified `e2b` (Python/JS) and `e2b-code-interpreter` SDKs for sandbox lifecycle, commands, files, stateful code execution, and custom ports (`get_host(port)`).
- Support both direct `Sandbox` creation and `SandboxWarmPool` claims.
- Isolate E2B traffic cleanly from native AgentCube paths and disable unauthenticated E2B routes when Router OIDC auth is enabled.

### Non-Goals

- Adding a new standalone gateway component or image.
- Re-implementing `envd` or a Jupyter server inside PicoD.
- Mapping `AgentRuntime` CRDs to E2B sandboxes.
- Template APIs (`/templates`, `POST /v3/templates`), `pause`/`resume`/`autoPause`, snapshots, or egress network policies (`allowInternetAccess: false`, `allowOut`/`denyOut`) — these return `501 Not Implemented`.
- Initial milestone defers API key auth (`e2b-api-keys` Secret), multi-namespace `ownerId -> namespace` mapping, template aliases, and per-sandbox `E2B-Traffic-Access-Token` enforcement to follow-up PRs.

## Proposal

```text
Official E2B SDKs (e2b / e2b-code-interpreter)
  │  (HTTPS via Router --enable-tls or wildcard TLS Ingress preserving Host)
  └──▶ [agentcube-router] (thin E2B protocol translator + data-plane proxy)
         ├── Control Plane Paths (/v2/sandboxes, /sandboxes/*)
         │     ├── direct Store reads (list / get)
         │     └── forward writes to WorkloadManager (create / TTL / delete)
         │           └── [workloadmanager] (single Store writer & K8s lifecycle owner)
         │                 ├── POST /v1/e2b/sandboxes (CodeInterpreter lookup by name)
         │                 ├── Pod/WarmPool claim → Pod :49983/init (in-process rollback on failure)
         │                 └── complete SandboxInfo write to Redis/Valkey
         ├── Data Plane Host (<port>-<sandboxID>.*)
         │     └── E2B Data Plane Proxy (bypasses OIDC, PicoD JWT & concurrency semaphore)
         │           ├── :49983  envd (ConnectRPC, /files; blocks external /init, requires X-Access-Token)
         │           ├── :49999  code-interpreter (/execute, /contexts, /health)
         │           └── :<port> user services (HTTP, SSE, WebSocket)
         └── Native Paths (/v1/namespaces/...)
               └── Existing Router Gin Engine (rejects E2B sessions)
```

### Supported API Surface

#### Control Plane (`Host: api.<E2B_DOMAIN>`)

All sandbox endpoints operate within a single default namespace initially (API key auth and multi-namespace mapping are deferred to a follow-up).

| Endpoint | Status | Backend | Behavior |
| :--- | :--- | :--- | :--- |
| `POST /v2/sandboxes` | `201` | WM `POST /v1/e2b/sandboxes` | WM resolves `CodeInterpreter` by name, creates/claims Pod, runs `:49983/init` (rolls back Pod and placeholder on failure), and persists `SandboxInfo`. |
| `GET /v2/sandboxes` | `200` | Store `ListActiveSandboxes` | List active E2B sandboxes with `metadata`/`state` filters and cursor pagination (`X-Next-Token`). |
| `GET /sandboxes/{id}` | `200` | Store `GetSandboxBySessionID` | Return sandbox details for active E2B sessions (`404` otherwise). |
| `DELETE /sandboxes/{id}` | `204` | WM `DELETE .../sessions/{id}` | Delete the underlying `Sandbox`/`SandboxClaim` and Store entry. |
| `POST /sandboxes/{id}/timeout` | `204` | WM `PATCH .../ttl` (`mode: set`) | Reset `ExpiresAt` to `now + timeout` (capped by `MaxSessionDuration`). |
| `POST /v2/sandboxes/{id}/connect` | `200` | WM `PATCH .../ttl` (`mode: extend`) | Extend `ExpiresAt` to `max(current, now + timeout)` (default `300s`) and return connection info. |
| `GET /health` | `200` | Router | Control-plane liveness check (no auth). |

Unsupported endpoints (Template APIs, `pause`/`resume`/`fork`, snapshots) and unsupported create policies (`autoPause`, egress rules, `volumeMounts`) return `501 Not Implemented`.

#### Data Plane (`Host: <port>-<sandboxID>.<E2B_DOMAIN>`)

Proxies streaming traffic directly to `http://<podIP>:<port>` for active E2B sessions, bypassing native OIDC, PicoD JWT injection, and the native concurrency semaphore, while refreshing `UpdateSessionLastActivity`.

| Port | Target | Guards | Traffic |
| :--- | :--- | :--- | :--- |
| `:49983` | `envd` | `X-Access-Token` verified by `envd`; Router blocks internal control paths (`/init`, `/freeze`, etc.) with `403` | REST (`/files`, `/envs`, `/metrics`, `/health`) & ConnectRPC (`Filesystem`, `Process`) |
| `:49999` | `code-interpreter` | Active E2B session check (optional `E2B-Traffic-Access-Token` deferred to auth follow-up) | `/execute` (NDJSON stream), `/contexts`, `/health` |
| `:<port>` | User services | Active E2B session check (optional `E2B-Traffic-Access-Token` deferred to auth follow-up) | HTTP, SSE, and WebSocket (`sandbox.get_host(port)`) |

## Design Details

### 1. Router Dispatch, TLS, and RBAC

- **Zero-config routing & OIDC guard**: E2B control-plane paths do not overlap with native `/v1/namespaces/...` paths, and data-plane requests are identified directly from the `<port>-<uuid>.*` `Host` prefix (with response `domain` inferred from `api.<domain>` when present). Until E2B API key auth lands, E2B routes are only mounted when Router OIDC auth is disabled (`oidcValidator == nil`), keeping authenticated clusters safe.
- **Two-way isolation**: Data-plane proxy requests bypass native OIDC, PicoD JWT injection, and the native concurrency semaphore (so long-lived streams don't starve native invocations). Native `/v1/namespaces/.../invocations/*` paths reject E2B sessions so callers cannot bypass proxy guards.
- **TLS & RBAC**: E2B SDKs expect HTTPS (`api.<domain>` and `*.<domain>`), either via Router `--enable-tls` or wildcard TLS termination at Ingress. Router needs zero new Kubernetes CRD permissions or informers.

### 2. WorkloadManager and Store Contract

- **Dedicated E2B create endpoint & single Store writer**: WorkloadManager exposes `POST /v1/e2b/sandboxes` (reusing internal `CodeInterpreter` Pod/WarmPool creation and `rollbackSandboxCreation`, while keeping native `POST /v1/code-interpreter` free of E2B-specific fields). WorkloadManager remains the sole writer of `SandboxInfo` (Router only calls `UpdateSessionLastActivity` for idle keep-alive). After the Pod is ready, WorkloadManager generates a random `envdAccessToken`, calls `POST http://<podIP>:49983/init` (redirects disabled) with `envVars` and token, rolls back the Pod and Store placeholder in-process if `/init` fails, and otherwise updates `SandboxInfo` (`templateId`, `envdVersion`, `envdAccessToken`, `metadata`, etc.) atomically.
- **Direct template lookup & `envd` config**: `templateID` maps directly to `CodeInterpreter` `metadata.name` in the default namespace — no custom template labels, aliases, or CRD schema changes are required. E2B `CodeInterpreter` CRs explicitly set `authMode: none` (disabling PicoD key injection) and declare port `49983` so readiness probing targets `envd`. A single canonical `envdVersion` constant is pinned per AgentCube release as the single source of truth.
- **Lifecycle, metadata & idle timeout**: WorkloadManager persists `WorkloadKind`, `MaxExpiresAt`, and `Metadata` on `SandboxInfo`, and enforces namespace and kind checks on `PATCH /ttl` and `DELETE`. `UpdateSandboxExpiry` updates the session record (`SetXX`) and expiry index (`ZAdd`) in both Redis and Valkey. `CreateSandboxRequest` supports an optional `idleTimeout` (seconds, capped by `MaxSessionDuration`) to override `CodeInterpreter.Spec.SessionTimeout` per session; E2B SDK callers can pass it via `metadata["agentcube.io/idle-timeout"]` on `POST /v2/sandboxes`. Idle expiry continues to refresh on E2B data-plane traffic via `UpdateSessionLastActivity`, while direct `CodeInterpreter` `ShutdownTime` is capped at `MaxSessionDuration`.
- **Direct Store reads & Session IDs**: Router reads `ListActiveSandboxes` (reusing the existing `session:expiry` ZSet with zero new Redis indexes and returning all active E2B sandboxes without tenant scoping in the initial milestone) and `GetSandboxBySessionID` directly from Redis/Valkey, reusing AgentCube's 36-char UUID `SessionID` as `sandboxID` (`<port>-<uuid>` stays under the 63-char DNS label limit).

### 3. In-Sandbox Runtime and Network Isolation

- **Pod NetworkPolicy**: Reference E2B `CodeInterpreter` manifests pair with a Pod NetworkPolicy restricting ingress on `49983` to `workloadmanager` (for `/init`) and `agentcube-router` (for data-plane traffic), and restricting `49999` to `agentcube-router` only, preventing peer Pods from pre-initializing warm Pods on `49983` or reaching `49999` directly.
- **Deferred security hardening**: API key auth (`e2b-api-keys` Secret), multi-namespace `ownerId -> namespace` mapping, and `E2B-Traffic-Access-Token` enforcement for non-`49983` ports are deferred to follow-up PRs once the core lifecycle and data plane are working end-to-end.

## Risks and Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| **Unauthenticated E2B exposure on secured clusters** | Bypassing Router auth before API key auth lands | Disable unauthenticated E2B routes whenever Router OIDC auth is enabled. |
| **Direct Pod access to `49983` / `49999`** | Peer Pod hijacks warm Pod or reaches `code-interpreter` directly | Restrict `49983` ingress to WM + Router and `49999` ingress to Router via Pod NetworkPolicy; block external `/init` at proxy. |
| **Cross-path leakage** | Native path reaches E2B Pod | Reject E2B sessions on native paths; require E2B session fields on proxy. |
| **Pod/Claim leak on `/init` failure** | Orphaned cluster resources | WorkloadManager reuses `rollbackSandboxCreation` to delete the Pod/Claim and Store placeholder whenever `/init` fails. |

## Alternatives

1. **Separate `agentcube-e2b-gateway` service**: Duplicates Router's store, mTLS client, identity Secret, TLS, and Helm setup for thin protocol translation.
2. **Router-driven `envd /init` and K8s informer**: Splits `SandboxInfo` writes across two components, adds K8s CRD RBAC to Router, and requires cross-service rollback on `/init` failure.
3. **Overloading `POST /v1/code-interpreter` with E2B fields**: Leaks E2B-specific parameters (`envVars`, `envdAccessToken`, `envdVersion`) into the native API contract.
4. **Implement `envd` inside PicoD**: High ongoing maintenance cost across ConnectRPC, PTY, file watching, and Jupyter kernels when Apache-2.0 `envd` already exists.

## Implementation Plan

- **Phase 1 — Core Lifecycle & Store Primitives**: Add session metadata, per-session `idleTimeout`, `UpdateSandboxExpiry` / `PATCH /ttl`, active listing, and WM `POST /v1/e2b/sandboxes` (`:49983/init`).
- **Phase 2 — Thin Router E2B Layer**: Add E2B control-plane translation routes and streaming data-plane proxy (`<port>-<sandboxID>.*`) in `agentcube-router`.
- **Phase 3 — Reference Manifests & E2E**: Publish reference `envd` + `code-interpreter` `CodeInterpreter` manifests (with Pod NetworkPolicy) and official `e2b` / `e2b-code-interpreter` SDK E2E tests.
- **Phase 4 — Follow-up Auth & Multi-Tenancy**: Add `e2b-api-keys` Secret auth, `E2B-Traffic-Access-Token` enforcement, and optional `ownerId -> namespace` mapping.
