---
title: E2B API Compatibility Layer for AgentCube
authors:
  - "@acsoto"
reviewers:
  - "@zhzhuang-zju"
approvers:
  - TBD
creation-date: 2026-11-23
last-updated: 2026-12-24
status: draft
tracking-issue: "https://github.com/volcano-sh/agentcube/issues/648"
---

# E2B API Compatibility Layer for AgentCube

## Summary

AgentCube exposes its sandbox lifecycle through the E2B API. The Router translates control-plane requests and proxies sandbox traffic. WorkloadManager resolves a `CodeInterpreter` template, provisions the sandbox, initializes upstream `envd`, and records the session in the existing Store.

Both APIs use the same AgentCube session ID. A client can manage a session through either API where the operation is permitted. Commands, files, and stateful code execution depend on the services running inside the sandbox.

## Motivation

Frameworks that already use the E2B SDKs should be able to target AgentCube without changing their application code. The Router already has TLS, Store access, and an authenticated client for WorkloadManager. Reusing these components keeps Kubernetes provisioning and rollback in one place.

### Goals

- Support the official Python and JavaScript E2B SDKs for sandbox lifecycle, commands, files, stateful code execution, and custom HTTP services.
- Support direct `Sandbox` creation and `SandboxWarmPool` claims.
- Preserve native invocation paths and disable E2B routes when Router OIDC is enabled.

### Non-Goals

- Replacing PicoD, implementing the E2B runtime in PicoD, or changing the native SDK protocol.
- Creating E2B sandboxes from `AgentRuntime` resources or adding template aliases.
- Implementing template management, pause, resume, fork, snapshots, volume mounts, or per-request network policies.
- Adding API key authentication or tenant isolation in the initial milestone.

## Proposal

```text
Official E2B SDKs
  │ HTTPS
  ▼
agentcube-router
  ├── Control plane (path)
  │   ├── List / Get ────────────────────────► Store (Redis or Valkey)
  │   └── Create / Delete / TTL ─────────────► WorkloadManager
  │                                             ├── Sandbox or SandboxClaim
  │                                             ├── POST :49983/init
  │                                             └── Session persistence and rollback
  ├── Data plane (<port>-<session UUID>.<domain>)
  │   └── Pod IP ──► envd :49983 / code-interpreter :49999 / user service
  └── Native invocations (/v1/namespaces/...) ──► Existing Router handlers
```

### Control plane

Configure the SDK domain (for example, `E2B_DOMAIN=sandbox.example.com`) and route both `api.<domain>` and `*.<domain>` to the Router. Use Router TLS or a TLS ingress that preserves the Host header. The Router matches control-plane paths without requiring an `api.` prefix. Clients use their configured domain to construct sandbox hosts.

| Endpoint | Success | Behavior |
| --- | --- | --- |
| `POST /v2/sandboxes` | 201 | Forward to WM `POST /v1/e2b/sandboxes` and return the session ID, template ID, client ID, envd version, and access token. |
| `GET /v2/sandboxes` | 200 | List active sessions in `default` across owners. Filter by metadata, state, template, or start time. Pass `X-Next-Token` as `nextToken` for the next page. |
| `GET /sandboxes/{id}` | 200 | Return active session details, including the envd token when present. Inactive or missing sessions return 404. |
| `DELETE /sandboxes/{id}` | 204 | Forward to WM `DELETE /v1/sandboxes/{id}` to remove the Sandbox or SandboxClaim and Store entry. |
| `POST /sandboxes/{id}/timeout` | 204 | Call WM `PATCH /v1/sandboxes/{id}/ttl` in `set` mode to set expiry to now plus the requested timeout. |
| `POST /v2/sandboxes/{id}/connect` | 200 | Require an active session with an envd version. Extend expiry to at least now plus the requested timeout (default 300 seconds), refresh activity, and return connection details. |
| `GET /health` | 200 | Check Router liveness without authentication. |

Create returns 501 for `autoPause: true`, nonempty `volumeMounts`, network restrictions, and `Idempotency-Key`. The template determines CPU and memory. The Router ignores per-request resource overrides and currently reports zero for CPU, memory, and disk size in session details.

Known unsupported operations such as template management, pause, resume, fork, and snapshots should return 501. Until those routes are registered, they return 404 like unknown paths.

### Data plane

The Router recognizes the `<port>-<session UUID>` host label before native routing. It requires an active session with a stored envd access token and a Pod endpoint. It streams requests directly to `http://<podIP>:<port>`, bypassing native JWT injection and the native invocation concurrency limit. Without such a session, it returns 502 with the message `The sandbox was not found`, like E2B's own proxy. The SDKs use this response to report that a sandbox is not running.

| Port | Service | Behavior |
| --- | --- | --- |
| 49983 | envd | Forward files and ConnectRPC process and filesystem calls. envd verifies `X-Access-Token`. The E2B proxy rejects internal paths such as `/init` and `/freeze` with 403. |
| 49999 | code-interpreter | Stream execution results from `/execute` and expose `/contexts` and `/health`. |
| Other | User service | Route HTTP, SSE, or WebSocket traffic to a port exposed through `get_host(port)`, subject to network policy. |

A stored token indicates that WM initialized envd. The Router does not authenticate callers on other ports with that token.

## Design Details

### Shared sessions

A session is active when it is ready and its hard expiry is in the future. The Store uses one Redis-compatible implementation for Redis and Valkey. The Router reads sessions by ID and uses `ListAllActiveSandboxes` over the existing expiry index for listing. List responses omit access tokens.

Create and List use the `default` namespace. Operations by ID do not enforce that namespace as an access boundary. A native session can appear in List and Get even if it cannot serve E2B commands. WM applies its existing owner checks to TTL updates and deletion. An ownerless native session can therefore be modified or deleted through the E2B API.

Native invocations retain their existing session lookup. The API used to create a session does not determine which protocols the sandbox implements.

### Provisioning and expiry

WM resolves `templateID` by `CodeInterpreter` name. The Router needs no new Kubernetes permissions. WM reuses the native provisioning and rollback flow with an E2B post-ready hook. The hook generates a random token and sends it with `envVars` to `POST http://<podIP>:49983/init` with redirects disabled. A missing or invalid `X-Envd-Version` fails initialization without retry. On failure WM attempts to delete the Sandbox or SandboxClaim and the Store placeholder.

WM persists the template ID, envd version, token, and metadata before returning success. Both TTL modes respect `MaxExpiresAt`. The SDK can override the template idle timeout in seconds through `metadata["agentcube.io/idle-timeout"]`, capped by the configured maximum session duration. The proxy refreshes activity at the start and end of each request. A single long-running stream can exceed the idle timeout between refreshes.

### Reference runtime

The [reference deployment](../../../example/e2b-code-interpreter/code-interpreter.yaml) uses `authMode: none` to skip PicoD key injection and declares port 49983 for envd readiness. Its Pod label selects the NetworkPolicy. Template lookup only needs the resource name.

With NetworkPolicy enforcement, WM and the Router can reach 49983 and only the Router can reach 49999. To expose a custom service, explicitly allow ingress from the Router on its port.

## Risks and Mitigations

- **Unauthenticated access.** Both E2B planes are disabled when Router OIDC is enabled. Until caller authentication is available, restrict access to trusted clients. Anyone with control-plane access can list sessions and retrieve connection details.
- **Internal runtime endpoints.** The E2B proxy's path checks apply only to that proxy. Verify equivalent protection on native forwarding paths before exposing both entry points to untrusted callers. Pod NetworkPolicy alone cannot distinguish requests from the same Router.
- **Runtime readiness.** A successful envd initialization can precede Jupyter readiness. Check the interpreter's health before executing code. Retrying user code can duplicate side effects.

## Test Plan

- Exercise create, filtered pagination, get, connect, timeout, and delete with the official SDKs for both cold starts and warm pools. Verify rollback on initialization failure.
- Verify command streaming, file transfers, state across code executions, and custom ports through wildcard HTTPS using the SDK's configured domain.
- Cover mixed native and envd sessions, token omission from lists, internal path protection, OIDC gating, and the distinction between unsupported and unknown routes.

## Alternatives

A separate E2B gateway would duplicate Router configuration and Store access. Moving initialization into the Router would split rollback across services. Implementing the E2B protocol in PicoD would require maintaining another implementation of envd and the code execution service.

## Implementation Plan

Track progress in [#648](https://github.com/volcano-sh/agentcube/issues/648), following the original request in [#257](https://github.com/volcano-sh/agentcube/issues/257).

1. Add Store support for metadata, expiry updates, idle timeouts, and active listing. Implement WM creation and envd initialization.
2. Expose the control plane and streaming proxy in the Router. Return 501 for known unsupported operations.
3. Publish the reference runtime, deployment instructions, and official SDK end-to-end tests.
4. Add API key authentication via the `e2b-api-keys` Secret, enforce `E2B-Traffic-Access-Token` on non-envd ports, and support owner-to-namespace mapping.
