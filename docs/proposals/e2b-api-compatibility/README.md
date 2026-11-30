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

This proposal defines a minimal, layered architecture for making AgentCube compatible with the official E2B protocol and SDKs (`e2b` Python/JS SDKs and `e2b-code-interpreter`) **without adding a new runtime component** or re-implementing `envd` inside PicoD:

1. **Default-Enabled, Fail-Closed E2B Module inside `agentcube-router`**: E2B support is enabled by default (`--enable-e2b=true`, with `--enable-e2b=false` to disable completely) and fails closed until configured. Top-level HTTP `Host` dispatch activates when `--e2b-domain` is set: `api.<E2B_DOMAIN>` serves the E2B Platform API (including `envd /init` after sandbox creation), `<port>-<sandboxID>.<E2B_DOMAIN>` serves a dedicated streaming data-plane proxy, and native AgentCube paths continue through the existing Router Gin engine (with E2B sessions rejected on native invoke paths)—reusing Router's Redis/Valkey store, TLS/Ingress entrypoint, `JWTManager` identity Secret, and WorkloadManager HTTP/2+mTLS client.
2. **Protocol-Agnostic Lifecycle Primitives in WorkloadManager & Store**: Extend WorkloadManager and the Redis/Valkey stores with generic session lifecycle primitives (`TTL`, `Metadata`, `DisableIdleTimeout`, `WorkloadKind`, `MaxExpiresAt`, `UpdateSandboxExpiry`, `ListActiveSandboxes`, `PATCH /v1/code-interpreter/sessions/:sessionId/ttl`, and owner/kind enforcement) with **zero E2B or `envd` awareness** in WorkloadManager or Store. Router keeps **zero Kubernetes workload/sandbox write permissions**.
3. **Reuse Open-Source `envd` + `code-interpreter` Inside Opt-In Templates**: Run Apache-2.0 `envd` (port `49983`) and compatible `code-interpreter` (port `49999`) in opt-in `CodeInterpreter` templates (`authMode: none`), keeping PicoD focused on AgentCube's native lightweight workflow.

## Motivation

E2B is a widely adopted sandbox protocol across AI frameworks (LangChain, AutoGen, Vercel AI SDK, etc.). Supporting unmodified official E2B SDKs out of the box lets users adopt self-hosted, Kubernetes-native AgentCube as an E2B-compatible runtime simply by configuring `E2B_DOMAIN` (or `--e2b-domain`), TLS ingress, API keys, and opt-in templates.

Deploying a separate stateless `e2b-gateway` service would duplicate `agentcube-router`'s core plumbing (Redis/Valkey store connection, WorkloadManager HTTP/2 + mTLS + ServiceAccount client, `picod-router-identity` JWT signing/Secret management, TLS serving, Deployment/Service/Helm packaging) only to translate REST requests. Making E2B a built-in, default-enabled capability of `agentcube-router`—with strict `Host`-level isolation and fail-closed defaults so native non-E2B traffic sees zero impact—minimizes operational overhead while preserving the control-plane/lifecycle boundary in #467 and #430.

### Goals

- Run unmodified official `e2b` (Python/JS) and `e2b-code-interpreter` SDKs against AgentCube for sandbox lifecycle, command execution, file operations, stateful code execution, and custom port exposure (`get_host(port)`).
- Keep the existing two-component topology (`workloadmanager` + `router`) with E2B enabled by default (`--enable-e2b=true`) and strictly fail-closed when `--e2b-domain` or API keys are absent.
- Keep Router free of Kubernetes workload/CRD write permissions; delegate all Kubernetes sandbox mutations and GC to WorkloadManager, while keeping `envd`/E2B protocol handling strictly inside Router's E2B module.
- Strengthen shared WorkloadManager and Redis/Valkey lifecycle primitives rather than building E2B-only sidecars or bypassing GC.
- Support both direct `Sandbox` creation and `SandboxWarmPool` claims, including per-sandbox `envVars` and `envdAccessToken` initialization.

### Non-Goals

- Adding a new standalone gateway microservice/container image alongside `router` and `workloadmanager`.
- Re-implementing `envd` ConnectRPC/PTY/WatchDir or a Jupyter server inside PicoD.
- Mapping `AgentRuntime` CRDs to E2B sandboxes (only opt-in `CodeInterpreter` CRDs are mapped).
- E2B Template Build APIs (`POST /v3/templates`, cloud image builds — deferred until #434 matures; return `501 Not Implemented`).
- Sandbox `pause` / `resume` / `autoPause` / snapshots and requested network isolation policies (`allowInternetAccess: false`, `network`) — return `501 Not Implemented` rather than silently accepting unenforced policies.

## Proposal

```text
Official E2B SDKs (e2b / e2b-code-interpreter)
  │  (HTTPS via Router --enable-tls or wildcard TLS Ingress preserving Host)
  └──▶ [agentcube-router] (--enable-e2b=true by default, fail-closed)
         │
         ├── Host: api.<E2B_DOMAIN>  (X-API-Key auth)
         │     └── E2B Control Plane Handler (read-only CodeInterpreter lookup,
         │           │  direct Store reads, Pod /init with DELETE rollback on failure)
         │           │  reused HTTP/2+mTLS + signed X-AgentCube-User-Identity
         │           ▼
         │     [WorkloadManager] (K8s lifecycle, TTL PATCH, GC — zero E2B/envd awareness)
         │       ├──▶ Session Store (Redis & Valkey: Cluster-safe TTL update, owner index)
         │       └──▶ Kubernetes (Sandbox / SandboxClaim / WarmPool)
         │
         ├── Host: <port>-<sandboxID>.<E2B_DOMAIN>
         │     └── E2B Data Plane Proxy (bypasses OIDC, PicoD JWT rewrite & semaphore)
         │           │  strict port routing, requires E2B session marker, blocks /init, validates 49999 X-Access-Token
         │           ▼
         │     [Sandbox Pod (CodeInterpreter, authMode: none)]
         │       ├── :49983  envd (--isnotfc --no-cgroups: ConnectRPC, /files, /init)
         │       ├── :49999  code-interpreter (Jupyter/FastAPI: /execute, /contexts)
         │       └── :<port> user services exposed via sandbox.get_host(port)
         │
         └── Other Hosts / Native Paths (/v1/namespaces/...)
               └── Existing Router Gin Engine (OIDC + PicoD JWT; rejects E2B sessions)
```

### Supported API Surface (Phase 1)

| Layer | Endpoints | Notes |
| :--- | :--- | :--- |
| **Sandboxes** | `POST /v2/sandboxes` (and `POST /sandboxes`), `GET /v2/sandboxes` & `GET /sandboxes`, `GET /sandboxes/{id}`, `DELETE /sandboxes/{id}`, `POST /sandboxes/{id}/timeout`, `POST /v2/sandboxes/{id}/connect` (and `POST /sandboxes/{id}/connect`) | Scoped to caller API key (`ownerId` + `namespace`). Returns `templateID`, `sandboxID`, `clientID`, `envdVersion`, `envdAccessToken`, and `domain`. Omitted `timeout` defaults to `300s`. `connect` returns `201` with sandbox payload and only extends deadline (`max(currentEndAt, now + timeout)`); `/timeout` resets deadline to `now + timeout`. `GET /v2/sandboxes` supports `limit` and `X-Next-Token` cursor pagination. `autoPause` and network restriction options return `501`. |
| **Templates** | `GET /templates`, `GET /templates/{id}` | Read-only view over opt-in `CodeInterpreter` CRDs in caller's authorized namespace. Build/update/delete endpoints return `501`. |
| **Data Plane** | `<port>-<sandboxID>.<E2B_DOMAIN>/*` | Exact port forwarding for `49983`, `49999`, and user ports across all HTTP methods (`GET/POST/PUT/PATCH/DELETE/OPTIONS`) and WebSocket/ConnectRPC streams. |

## Design Details

### 1. Router Dispatch, Default-On Safety, TLS, and RBAC

Top-level `http.Handler` in `agentcube-router` keeps E2B enabled by default (`--enable-e2b=true`, with `--enable-e2b=false` to disable completely) and enforces strict isolation boundaries:

- **Fail-closed out of the box**:
  - If `--e2b-domain` is unset, Router starts normally and intercepts no HTTP `Host` (native AgentCube traffic sees zero change).
  - If the E2B API key Secret (`e2b-api-keys`) is missing or empty, Router starts normally and rejects all E2B Platform API calls with `401 Unauthorized`.
  - E2B template lookup only exposes `CodeInterpreter` CRDs carrying `e2b.agentcube.io/enabled: "true"`, and E2B proxy routing rejects non-E2B sessions.
- **Two-way path isolation**:
  - `Host == <port>-<sandboxID>.<E2B_DOMAIN>` routes directly to the E2B data-plane reverse proxy—completely bypassing native OIDC middleware, PicoD RS256 JWT injection, and Router's `concurrencyLimitMiddleware` semaphore (so long-lived PTY / HTTP streams never exhaust native invoke slots).
  - `Host == api.<E2B_DOMAIN>` routes to the E2B Platform API router with `X-API-Key` authentication—preventing Platform API headers (e.g., `E2b-Sandbox-Id` sent on `Sandbox.connect`) from ever matching data-plane proxy rules.
  - **Native path guard**: Native Router invocation (`/v1/namespaces/.../invocations/*`) validates that a session resolved via `x-agentcube-session-id` matches the requested namespace/name/kind and is **not** an E2B session, preventing native paths (especially when OIDC is disabled) from bypassing E2B proxy `/init` blocks or `49999` token enforcement.
- **Reused infrastructure & TLS**:
  - E2B handlers reuse Router's existing `store.Store` (`storeClient`), `JWTManager` (`picod-router-identity`), and `WorkloadManager` HTTP/2 + mTLS client.
  - Because official E2B SDKs default to `https://api.<domain>` and `https://<port>-<id>.<domain>` while Helm Router TLS defaults off, Helm/deployment docs must specify either enabling Router `--enable-tls` with a wildcard certificate for `api.<domain>` + `*.<domain>` or terminating wildcard TLS at Ingress/Gateway while preserving the original `Host`, HTTP/2 streams, and WebSocket upgrades.
- **RBAC & safe upgrades**:
  - Preserve Router's existing release-namespace `secrets` `["get", "create"]` permission required by `JWTManager` (`picod-router-identity` bootstrap) alongside `e2b-api-keys` `get`.
  - Grant read-only `get/list/watch` on `codeinterpreters` (release-namespace `Role` by default, or `ClusterRole` when templates span caller namespaces) with zero workload/sandbox/CRD write permissions. If Router is upgraded ahead of RBAC updates and lacks `CodeInterpreter` watch permission, log a warning and fail closed on E2B endpoints rather than failing native Router startup.

### 2. Identity, Ownership, and WorkloadManager Contract

`agentcube-router` owns E2B API key verification and protocol translation, while `WorkloadManager` owns generic K8s sandbox lifecycle and TTL enforcement:

- **API Key mapping**: `X-API-Key` hashes (SHA-256 hex stored in `e2b-api-keys` Secret) map deterministically to `(ownerId, namespace)` without keeping plaintext secrets in memory.
- **Identity & workload lifecycle enforcement**:
  - `router` signs short-lived `X-AgentCube-User-Identity` tokens using `JWTManager` (`sub = ownerId`) on every WorkloadManager call.
  - When WorkloadManager `--enable-auth` is active, Router-delegated E2B calls will be authorized cleanly via Router principal + target scope in Phase 2 rather than bypassing caller RBAC for arbitrary clients.
  - `POST /v1/code-interpreter`: accepts optional `TTL` (Router passes `300s` default when E2B client omits `timeout`), `Metadata` (`map[string]any`), and `DisableIdleTimeout`, returning `PodIP`, `OwnerID`, `CreatedAt`, and `ExpiresAt`. WorkloadManager records `WorkloadKind` (`CodeInterpreter`) and `MaxExpiresAt` (creation-time cap from `CodeInterpreter.Spec.MaxSessionDuration`) on `SandboxInfo`.
  - Read-only session queries (`GET /sandboxes`, `GET /sandboxes/{id}`) are served directly by Router via `storeClient.ListActiveSandboxes` and `storeClient.GetSandboxBySessionID`, avoiding an extra HTTP hop through WorkloadManager.
  - `PATCH /v1/code-interpreter/sessions/:sessionId/ttl`: requires verified `ownerId` (`401` if missing), checks `WorkloadKind`, owner, and optional `namespace`, rejects non-ready sessions (`409 Conflict` while still `creating`), caps expiry at the stored `MaxExpiresAt` (or current `ExpiresAt` for pre-upgrade sessions), and delegates `set` / `extend` updates to Store.
  - `DELETE /v1/code-interpreter/sessions/:sessionId`: enforces symmetric `WorkloadKind`, owner, and namespace verification across both `/v1/agent-runtime` and `/v1/code-interpreter` delete routes before deleting Kubernetes resources and Store state.
- **Session ID reuse**: Reuse AgentCube's existing 36-character UUID `SessionID` directly as `sandboxID` (`<5-digit-port>-<uuid>` is 42 characters, within DNS's 63-character label limit). `POST /v2/sandboxes` returns `domain: <E2B_DOMAIN>`, matching `sdk.get_host(port)`.

### 3. Store Contract, TTL Authority, and GC

- Apply all store changes consistently to both **Redis** (`pkg/store/store_redis.go`) and **Valkey** (`pkg/store/store_valkey.go`).
- Store `ExpiresAt`, `MaxExpiresAt`, `WorkloadKind`, `TemplateName`, `Metadata` (`map[string]any`), `PodIP`, and `DisableIdleTimeout` on `SandboxInfo`, separate from Kubernetes `ShutdownTime` and GC cleanup target `(Kind, Name)`.
- Add `UpdateSandboxExpiry` (Cluster-safe `Get` + `SetXX` + `ZAdd`, supporting `set` and `extend` modes) and per-owner `owner:<ownerID>:sessions` sets for `ListActiveSandboxes(ctx, ownerID, namespace)` (with `DeleteSandboxBySessionID` preserving non-`ErrNotFound` lookup errors so stale owner-set entries are not leaked).
- **Explicit idle-GC opt-out & index isolation**: Exclude `DisableIdleTimeout` sessions from `idleExpiryIndexKey` both in `StoreSandbox` and in `UpdateSessionLastActivity`, and skip them in `GC` idle checks so long-lived idle E2B sessions cannot starve the bounded `ListInactiveSandboxes` scan of native AgentCube sessions.
- **Single deadline authority**: Set direct `CodeInterpreter` `Sandbox.Spec.Lifecycle.ShutdownTime` to `MaxSessionDuration` as a hard cluster safety cap, and use Store `ExpiresAt` + WorkloadManager GC as the sole TTL authority (both direct `Sandbox` and WarmPool `SandboxClaim`).

### 4. In-Sandbox Runtime & `envd /init`

- E2B-compatible `CodeInterpreter` templates set `spec.authMode: none` and run official Apache-2.0 `envd` (`--isnotfc --no-cgroups --port 49983`) alongside `e2b-dev/code-interpreter` (`49999`). Note: inside BestEffort/Burstable Kubernetes Pods without `CAP_SYS_RESOURCE`, unprivileged `envd` child shells cannot lower `/proc/$$/oom_score_adj` from `1000`, so process spawning degrades `oom_score_adj` adjustment to best-effort rather than failing commands.
- **Initialization from Router**: Once `WorkloadManager` returns `PodIP` and `SessionID`, Router's E2B handler calls `POST http://<podIP>:49983/init` with redirects disabled (`http.ErrUseLastResponse`) to inject per-sandbox `envVars` and `accessToken`, calling WorkloadManager `DELETE` to roll back the Pod/Claim if `/init` fails. E2B-specific state (`envdVersion`, `envdAccessToken`) is tracked inside Router's E2B module (e.g., via namespaced E2B metadata keys) rather than adding E2B fields to core `SandboxInfo`.
- **Network isolation prerequisite**: E2B-enabled `CodeInterpreter` templates must pair with Pod-level NetworkPolicy restricting ingress on **both `49983` and `49999`** to `agentcube-router` only (preventing unauthenticated peer pods from pre-initializing warm Pods on `49983` or bypassing Router's `X-Access-Token` validation on `49999`).

### 5. E2B Data Plane Proxy & Security Boundaries

- **Host-only routing & session boundary**: Extract `(port, sandboxID)` strictly from `<port>-<sandboxID>.<E2B_DOMAIN>`. Require `Status == "ready"`, unexpired `ExpiresAt`, and E2B session initialization (`404` otherwise) so native non-E2B sessions cannot be reached.
- **Port & endpoint protections**:
  - Reject external `/init` requests targeting `49983` (`403 Forbidden`).
  - Enforce `X-Access-Token` on `49999` (`code-interpreter`) using constant-time comparison (`401 Unauthorized` when missing/invalid), while preserving `X-Access-Token` and `Authorization: Basic` upstream on both `49983` and `49999` (never inject PicoD JWTs).
  - Support configurable blocked-port rules.
- **Streaming**: Set `ReverseProxy.FlushInterval = -1`, enable HTTP/2 (`h2c`/TLS) and WebSocket upgrades, and rely on `ReadHeaderTimeout` without short `ReadTimeout` so interactive shells and code executions do not time out.

### 6. Opt-In Template Mapping

- Only `CodeInterpreter` CRDs labeled `e2b.agentcube.io/enabled: "true"` in the caller's authorized namespace are exposed through `/templates`.
- Lookup resolves `templateID` deterministically by CRD name first, then by `e2b.agentcube.io/aliases` (rejecting duplicate aliases in the same namespace with `409 Conflict`), supporting `code-interpreter-v1`.

## Risks and Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| **Default-on E2B exposed before cluster configuration** | Accidental exposure or startup failure on non-E2B clusters | Fail closed by default (`--e2b-domain` required for Host dispatch, missing Secret returns `401`, opt-in template label required, graceful informer RBAC fallback, `--enable-e2b=false` opt-out). |
| **Direct Pod access to `49983 /init` or unauthenticated `49999`** | Peer Pod pre-initializes warm Pod or runs code without token | Require Pod-level NetworkPolicy restricting ingress on `49983` and `49999` to Router only; block `/init` at proxy and disable redirects on Router `/init`. |
| **Native vs E2B cross-path leakage & idle GC starvation** | Native path bypasses E2B auth or idle-exempt sessions starve GC | Reject E2B sessions on native invoke paths; require E2B session marker on E2B proxy; exclude `DisableIdleTimeout` from `idleExpiryIndexKey` on both create and activity updates. |
| **Native Router interference with E2B streams** | PTY / ConnectRPC stalled or auth headers corrupted | Bypass OIDC middleware, PicoD JWT injection, and `concurrencyLimitMiddleware` for `<port>-<sandboxID>.<E2B_DOMAIN>`. |
| **Unenforced security parameters accepted silently** | Caller expects disabled internet (`allowInternetAccess: false`) | Return `501 Not Implemented` explicitly for unsupported `autoPause`, `allowInternetAccess: false`, and `network` policies. |
| **Pod/Claim leak on delete or `/init` failure** | Cluster resource exhaustion | Keep K8s creation/deletion strictly inside WorkloadManager; Router invokes WM `DELETE` to roll back on `/init` failure and never mutates K8s directly. |

## Test Plan

- **Unit tests**: Host dispatch separation (`api.<domain>` vs `<port>-<id>.<domain>` vs native paths), native rejection of E2B sessions, API key Secret hashing, proxy protections (`/init` 403, `49999` `X-Access-Token` 401, non-E2B/expired session 404), Redis & Valkey `UpdateSandboxExpiry` / `ListActiveSandboxes` / `DisableIdleTimeout` index isolation, WorkloadManager `ownerId`/`WorkloadKind`/`MaxExpiresAt`/namespace checks (`401`/`403`/`404`/`409`), and redirect-disabled `initEnvd` in Router.
- **End-to-End tests (Kind + Docker)**: Run unmodified official `e2b` and `e2b-code-interpreter` SDKs against Router (`--e2b-domain` + TLS), WorkloadManager, Redis, and `envd` + `code-interpreter` template Pods covering:
  1. WarmPool (`code-interpreter-v1`) and cold-start (`warmPoolSize: 0`) `Sandbox.create` with omitted timeout (`300s` default) and `envs`.
  2. `commands.run` with streaming stdout callbacks and exit codes.
  3. `files.write/read/list/remove` and file visibility inside Python `run_code`.
  4. Multi-turn stateful `run_code`, env var access on `49999`, and `create_code_context`/`remove_code_context`.
  5. Custom port HTTP access via `sandbox.get_host(8000)`.
  6. `Sandbox.list`, `get_info`, `set_timeout`, and extend-only `Sandbox.connect`.
  7. Proxy `/init` block (`403`), cross-tenant isolation (`404`), and `kill()` K8s/Redis leak verification.

## Alternatives

1. **Separate `agentcube-e2b-gateway` Component**: Rejected during design refinement because it duplicates Redis/Valkey wiring, WorkloadManager mTLS/SA HTTP client, `JWTManager` Secret coordination (`picod-router-identity`), TLS configuration, and deployment manifests purely to host thin protocol adapters. Keeping E2B built into `agentcube-router` (`--enable-e2b=true` by default, fail-closed) aligns with the project's evolution toward native E2B support while preserving host-level isolation.
2. **Bundle Kubernetes Writes into Router (PR #260 / PR #275)**: Rejected because Router must remain free of Kubernetes workload/CRD write permissions; WorkloadManager remains the single owner of K8s lifecycle and GC.
3. **Implement `envd` Protocol inside PicoD**: Rejected due to ongoing maintenance drift across ConnectRPC, PTY, filesystem watching, and Jupyter kernels when Apache-2.0 `envd` already exists.
4. **Python SDK-Only Wrapper**: Rejected because third-party integrations and JS/TS callers import unmodified official `e2b` packages directly.

## Implementation Plan

- **Phase 1 — Core Lifecycle & Store Primitives**: Cluster-safe Redis/Valkey `UpdateSandboxExpiry` and owner-indexed `ListActiveSandboxes`, `DisableIdleTimeout` idle-index exclusion across create/activity/GC, `WorkloadKind` & `MaxExpiresAt` persistence, and WorkloadManager `PATCH /v1/code-interpreter/sessions/:sessionId/ttl` + ownership/kind checks.
- **Phase 2 — Built-in Router E2B Support**: Integrate `--enable-e2b` (default `true`, fail-closed) / `--e2b-domain` Host-based dispatch, native E2B-session rejection, Platform API handlers, direct Store reads, Router-side `envd /init` + rollback, API Key Secret auth, read-only `CodeInterpreter` informer with graceful RBAC fallback, `--enable-auth` Router delegation, and E2B streaming data-plane proxy into `agentcube-router` alongside default Helm RBAC & TLS ingress docs.
- **Phase 3 — Reference Images & Official SDK E2E**: Publish reference `envd` + `code-interpreter` template Dockerfile/manifests (with NetworkPolicy covering `49983` and `49999`) and wire official `e2b` + `e2b-code-interpreter` SDK E2E tests into local/CI verification.
