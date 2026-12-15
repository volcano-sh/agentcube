---
title: E2B API Compatibility Layer for AgentCube
authors:
  - "@acsoto"
reviewers:
  - TBD
approvers:
  - TBD
creation-date: 2026-11-23
last-updated: 2026-12-15
status: draft
tracking-issue: "https://github.com/volcano-sh/agentcube/issues/257"
---

# E2B API Compatibility Layer for AgentCube

## Summary

This proposal adds E2B protocol compatibility to AgentCube so unmodified `e2b` and `e2b-code-interpreter` SDKs can run against Kubernetes-native sandboxes without introducing a new service or re-implementing `envd` in PicoD:

1. **WorkloadManager owns sandbox lifecycle, in-sandbox daemon init, and Store writes**: Treat `envd` alongside PicoD as an in-sandbox daemon managed by WorkloadManager. WorkloadManager reuses its existing `CodeInterpreter` informer and RBAC for template discovery, creates or claims the Pod, runs `POST http://<podIP>:49983/init` (deleting the Pod in-process without writing to Store if `/init` fails), and writes the complete `SandboxInfo` to Redis/Valkey in a single place.
2. **Thin E2B adapter in `agentcube-router`**: Router stays a thin protocol translator and streaming data-plane proxy with zero new K8s CR permissions or cross-service rollback logic. Read endpoints query Redis/Valkey directly; write endpoints forward to WorkloadManager and translate responses to E2B JSON; `<port>-<sandboxID>.*` hosts proxy directly to `http://<podIP>:<port>`.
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
  └──▶ [agentcube-router] (thin E2B protocol translator + data-plane proxy)
         ├── Control Plane Paths (/v2/sandboxes, /sandboxes/*)
         │     ├── direct Store reads (list / get)
         │     └── forward writes to WorkloadManager (create / TTL / delete)
         │           └── [workloadmanager] (single Store writer & K8s lifecycle owner)
         │                 ├── CodeInterpreter template resolution (existing informer/RBAC)
         │                 ├── Pod/WarmPool claim → Pod :49983/init (in-process Pod cleanup on failure)
         │                 └── atomic SandboxInfo write to Redis/Valkey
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

All sandbox endpoints operate within a single default namespace (multi-namespace / API key mapping is deferred to a follow-up).

| Endpoint | Status | Backend | Behavior |
| :--- | :--- | :--- | :--- |
| `POST /v2/sandboxes` | `201` | WM `POST /v1/code-interpreter` | WM resolves template, creates/claims Pod, runs `:49983/init` (deletes Pod in-process on failure), and persists `SandboxInfo`. |
| `GET /v2/sandboxes` | `200` | Store `ListActiveSandboxes` | List active E2B sandboxes with `metadata`/`state` filters and cursor pagination (`X-Next-Token`). |
| `GET /sandboxes/{id}` | `200` | Store `GetSandboxBySessionID` | Return sandbox details for the owner (`404` otherwise). |
| `DELETE /sandboxes/{id}` | `204` | WM `DELETE .../sessions/{id}` | Delete the underlying `Sandbox`/`SandboxClaim` and Store entry. |
| `POST /sandboxes/{id}/timeout` | `204` | WM `PATCH .../ttl` (`mode: set`) | Reset `ExpiresAt` to `now + timeout` (capped by `MaxSessionDuration`). |
| `POST /v2/sandboxes/{id}/connect` | `200` | WM `PATCH .../ttl` (`mode: extend`) | Extend `ExpiresAt` to `max(current, now + timeout)` (default `300s`) and return connection info. |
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
- **TLS & RBAC**: E2B SDKs expect HTTPS (`api.<domain>` and `*.<domain>`), either via Router `--enable-tls` or wildcard TLS termination at Ingress. Router needs zero new Kubernetes CRD permissions or informers (only `get` on `e2b-api-keys` when API key auth is configured).

### 2. WorkloadManager and Store Contract

- **Single writer & daemon initialization**: WorkloadManager is the sole writer of `SandboxInfo` (Router only calls `UpdateSessionLastActivity` for idle keep-alive). For `envd`-enabled `CodeInterpreter` templates, WorkloadManager resolves the CR via its existing informer, claims/creates the Pod, generates a random `envdAccessToken`, calls `POST http://<podIP>:49983/init` (redirects disabled) with `envVars` and token, deletes the Pod in-process without writing to Store if `/init` fails, and otherwise persists the complete `SandboxInfo` (`templateId`, `envdVersion`, `envdAccessToken`, etc.) atomically.
- **Ownership & `WorkloadKind`**: E2B sandboxes run in a single default namespace initially (per-key `ownerId`/namespace mapping is deferred). WorkloadManager persists `WorkloadKind` and `MaxExpiresAt` on `SandboxInfo` and enforces namespace and kind checks on `PATCH /ttl` and `DELETE`.
- **Direct Store reads**: Router reads `ListActiveSandboxes` (`owner:<ownerID>:sessions`) and `GetSandboxBySessionID` directly from Redis/Valkey.
- **Cluster-safe TTL updates & idle timeout**: `UpdateSandboxExpiry` updates the session record (`SetXX`) and expiry index (`ZAdd`) in both Redis and Valkey. `CreateSandboxRequest` adds an optional `idleTimeout` (seconds, capped by `MaxSessionDuration`) to override `CodeInterpreter.Spec.SessionTimeout` per session; E2B SDK callers can pass it via `metadata["agentcube.io/idle-timeout"]` on `POST /v2/sandboxes`. Idle expiry continues to refresh on E2B data-plane traffic via `UpdateSessionLastActivity`, while direct CodeInterpreter `ShutdownTime` is capped at `MaxSessionDuration`.
- **Session IDs**: Reuses AgentCube's 36-char UUID `SessionID` as `sandboxID` (`<port>-<uuid>` stays under the 63-char DNS label limit).

### 3. In-Sandbox Runtime, Proxy Guards, and Templates

- **Pod NetworkPolicy & inbound traffic auth**: E2B-enabled templates must pair with a Pod NetworkPolicy restricting ingress on `49983` to `workloadmanager` (for `/init`) and `agentcube-router` (for data-plane traffic), and restricting `49999` to `agentcube-router` only, preventing peer Pods from pre-initializing warm Pods on `49983` or reaching `49999` directly. Because upstream `code-interpreter` (`49999`) has no built-in auth, Router enforces `E2B-Traffic-Access-Token` (issued via `trafficAccessToken` on `POST /v2/sandboxes` when public traffic is disabled) for `49999` and other non-`49983` ports across both Python and JS SDKs, while `envd` (`49983`) continues to verify `X-Access-Token`.
- **Opt-in templates**: Only `CodeInterpreter` CRDs labeled `e2b.agentcube.io/enabled: "true"` can be used to create sandboxes (`POST /v2/sandboxes`), resolved in WorkloadManager by CRD name or `e2b.agentcube.io/aliases` (`409` on duplicate aliases).

## Risks and Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| **Default-on E2B in unconfigured clusters** | Accidental exposure when Router auth is enabled | Fail closed (`401`) when `e2b-api-keys` is absent; disable unauthenticated E2B routes when OIDC is enabled. |
| **Direct Pod access to `49983` / `49999`** | Peer Pod hijacks warm Pod or bypasses token check | Restrict `49983` ingress to WM + Router and `49999` ingress to Router via Pod NetworkPolicy; block external `/init` and verify `E2B-Traffic-Access-Token` at proxy. |
| **Cross-path leakage** | Native path reaches E2B Pod | Reject E2B sessions on native paths; require E2B session fields on proxy. |
| **Pod/Claim leak on `/init` failure** | Orphaned cluster resources | WorkloadManager deletes the Pod in-process and skips writing to Store whenever `/init` fails. |

## Alternatives

1. **Separate `agentcube-e2b-gateway` service**: Duplicates Router's store, mTLS client, identity Secret, TLS, and Helm setup for thin protocol translation.
2. **Router-driven `envd /init` and K8s informer**: Splits `SandboxInfo` writes across two components, adds K8s CRD RBAC to Router, and requires cross-service rollback on `/init` failure.
3. **Implement `envd` inside PicoD**: High ongoing maintenance cost across ConnectRPC, PTY, file watching, and Jupyter kernels when Apache-2.0 `envd` already exists.

## Implementation Plan

- **Phase 1 — Core Lifecycle & Store Primitives**: Add generic session TTL updates, owner-indexed active listing, ownership/kind enforcement, and `envd` template initialization in Store and WorkloadManager.
- **Phase 2 — Thin Router E2B Layer**: Add E2B control-plane translation routes, streaming data-plane proxy (`<port>-<sandboxID>.*`), and API key Secret auth in `agentcube-router`.
- **Phase 3 — Reference Image & E2E**: Publish reference `envd` + `code-interpreter` template manifests (with Pod NetworkPolicy) and official `e2b` / `e2b-code-interpreter` SDK E2E tests.
