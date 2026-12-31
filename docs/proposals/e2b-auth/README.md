---
title: E2B API Key Authentication and Tenant Isolation
authors:
  - "@rajsingh1301"
reviewers:
  - "@acsoto"
approvers:
  - TBD
creation-date: 2026-12-26
last-updated: 2026-12-31
status: draft
tracking-issue: "https://github.com/volcano-sh/agentcube/issues/648"
---

# E2B API Key Authentication and Tenant Isolation

## Summary

The Router checks the `X-API-Key` header that the official E2B SDKs already send. Keys are stored as SHA-256 hashes in the `e2b-api-keys` Secret. Each key belongs to an owner, and each owner maps to one namespace. An E2B caller can only see and manage its own sessions, and new sandboxes are created in the owner's namespace.

The proposal also adds E2B's traffic access token. New sandboxes are private unless created with `network.allowPublicTraffic: true`. A private sandbox gets a token, and the Router requires the `e2b-traffic-access-token` header on every port except envd (49983).

With API keys configured, E2B routes can run alongside Router OIDC. Without them, the control plane does not change.

## Motivation

The first phases of [#648](https://github.com/volcano-sh/agentcube/issues/648) left caller authentication out of scope. Today:

- E2B routes are disabled when Router OIDC is enabled, so a cluster has to choose between OIDC and E2B.
- With OIDC off, anyone who can reach the Router can create E2B sandboxes, list all of them, extend or kill any of them, and read any sandbox's envd access token through `GET /sandboxes/{id}`. [#662](https://github.com/volcano-sh/agentcube/pull/662) keeps E2B and native sessions apart, but nothing separates one E2B caller from another.
- On the data plane, only envd checks a token. Port 49999 and user services accept any request for an active sandbox ID. The code-interpreter server on 49999 does not authenticate requests. It only forwards `X-Access-Token` to envd to read environment variables, so knowing a sandbox ID is enough to run code.
- All E2B sandboxes are created in the `default` namespace.

The SDK already refuses to run without an API key (the example uses `e2b_local`), so checking the key needs no client changes.

### Goals

- Authenticate E2B control-plane requests with API keys from a Kubernetes Secret that the Router reloads without a restart.
- Limit E2B list, get, connect, timeout, and delete to the key's owner.
- Create E2B sandboxes in the namespace mapped to the key's owner.
- Support `network.allowPublicTraffic` and enforce the traffic access token on non-envd ports.
- Allow E2B routes and Router OIDC to be enabled at the same time.
- Keep the current control-plane behavior when no API key Secret is configured.

### Non-Goals

- An API to create or revoke keys. Operators edit the Secret.
- E2B access tokens (`Authorization: Bearer`) and team authentication.
- Quotas, rate limits, or admin keys that can see every session.
- Other network options such as `allowOut`, `denyOut`, and `allow_internet_access: false`. They keep returning 501.
- Changes to native routes or PicoD authentication.

## Proposal

```text
E2B SDK ──X-API-Key──► Router: hash the key, look up owner and namespace
                         ├── Create ───────────────► WM (owner in X-AgentCube-User-Identity, namespace in body)
                         ├── List / Get / Connect ─► Store, owner must match
                         └── Delete / Timeout ─────► owner check in the Router, then WM

<port>-<sandbox ID>.<domain>
  ├── 49983 ─► envd checks X-Access-Token (unchanged)
  └── other ─► Router checks e2b-traffic-access-token when the sandbox is private
```

### API keys

The operator creates the Secret in the Router namespace and sets `--e2b-api-keys-secret=e2b-api-keys` (Helm: `router.e2b.apiKeysSecret`).

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: e2b-api-keys
  namespace: agentcube-system
stringData:
  api-keys.yaml: |
    - owner: team-a
      namespace: team-a
      keys:
        - name: ci
          sha256: 3b4f...e91c
    - owner: team-b          # namespace defaults to "default"
      keys:
        - name: laptop
          sha256: 9a0d...77b2
```

To create a key:

```sh
key="e2b_$(openssl rand -hex 20)"
printf '%s' "$key" | openssl dgst -sha256 -r
```

The client uses `key` as `E2B_API_KEY`, and the Secret only stores the hash. A key is 160 random bits, so a plain SHA-256 without a salt is enough. The SDK no longer validates the key format, so the `e2b_` prefix is optional. It makes keys easy to spot in logs and secret scanners.

The Router reads the Secret at startup and every 30 seconds with its existing `get` permission. An informer would need `list` and `watch`. Changes take effect within one interval. To rotate a key, add a second key under the same owner, move clients to it, and remove the old one.

At startup, the Router exits with an error if the Secret is missing, cannot be read, or is invalid, as it does when OIDC setup fails. After startup, if a reload fails or the content is invalid, the Router keeps the last valid set, logs an error, and exposes the time of the last successful reload as a metric. If the Secret is deleted after startup, no key is valid. The content is valid when owners are unique and non-empty, namespaces are valid DNS labels, key names are unique within an owner, and every hash is 64 hex characters and unique in the file.

### Request flow

When the Secret is configured, every E2B control-plane route except `GET /health` requires `X-API-Key`. A missing or unknown key returns 401 with the E2B error body, which the SDK raises as `AuthenticationException`. The Router logs the key name and owner, never the key or its hash.

On success the Router adds the owner to the request context. The existing WorkloadManager client signs it into `X-AgentCube-User-Identity`, as it does for OIDC subjects. WM stores the owner and applies its existing owner checks without changes.

Today `setIdentityHeader` logs a signing error and still sends the request without an identity, which WM accepts as an ownerless create. For E2B requests authenticated with an API key, a signing error fails the request with 500 and WM is not called.

| Endpoint | With API key auth |
| --- | --- |
| `POST /v2/sandboxes` | Set `namespace` in the WM request from the owner mapping. WM records the owner from the identity header. |
| `GET /v2/sandboxes` | Use `ListActiveSandboxes(owner, "")` instead of listing every session in `default`. Keep the `IsE2B()` filter, since the owner index also holds native sessions. |
| `GET /sandboxes/{id}`, `POST /v2/sandboxes/{id}/connect`, `POST /sandboxes/{id}/timeout`, `DELETE /sandboxes/{id}` | These routes already load the session through `e2bSandbox`. Add the owner check there: return 404 unless the session's `OwnerID` matches the caller's owner. Connect, timeout, and delete then call WM, where its own owner check remains as a second layer. |

The Router returns 404 instead of 403 for another owner's session, so a caller cannot tell whether an ID exists. This is how #662 already hides native sessions from the E2B API. Sessions with an empty `OwnerID` never match.

The owner is the access boundary. The namespace only decides where new sandboxes are created and which `CodeInterpreter` a `templateID` refers to. Operators create the `CodeInterpreter` and its NetworkPolicy in each mapped namespace.

The namespace mapping is only enforced in the Router. WM accepts any namespace and allows creates without an owner, so on shared clusters only the Router should be able to reach WM, for example through a NetworkPolicy.

### Running with OIDC

The Router registers the E2B routes and data plane when OIDC is disabled or the API key Secret is configured. With both enabled, native routes keep using OIDC and E2B routes use API keys. Neither route accepts the other's credentials.

Since #662, E2B routes only reach E2B sessions and native routes reject them. An API key owner and an OIDC subject with the same name therefore still cannot reach each other's sessions.

### Traffic access token

Create accepts `network.allowPublicTraffic`. Other `network` fields still return 501. When the field is omitted, the Router uses `--e2b-default-allow-public-traffic`, which defaults to `false`, matching E2B's default for new projects.

For a private sandbox, WM generates a random token when it creates the session, stores it as `SandboxInfo.TrafficAccessToken`, and returns it. The Router includes `trafficAccessToken` in create and connect responses. List and get responses never include it.

On the data plane, if the session has a traffic token and the port is not 49983, the Router compares the `e2b-traffic-access-token` header with the stored token in constant time. A missing or wrong header returns 403 with E2B's error messages. The Router removes the header before forwarding the request. Port 49983 is exempt, as in E2B, because envd already checks `X-Access-Token`.

The code-interpreter SDK already sends `E2B-Traffic-Access-Token` to port 49999 when the sandbox has a token, so `run_code` keeps working. Browsers cannot add the header, so preview URLs of private sandboxes return 403, as on E2B. Callers that need browser previews pass `allowPublicTraffic: true`, or operators set the flag to `true`.

The traffic token works with or without API key auth.

## Design Details

### Configuration

| Setting | Default | Effect |
| --- | --- | --- |
| `--e2b-api-keys-secret` (Helm `router.e2b.apiKeysSecret`) | empty | Name of the Secret in the Router namespace. Empty keeps the current behavior. |
| `--e2b-default-allow-public-traffic` (Helm `router.e2b.defaultAllowPublicTraffic`) | `false` | Used when create omits `network.allowPublicTraffic`. |

No RBAC change is needed. The Router's Role already allows `get` on Secrets in its namespace.

### Upgrade

- Without the Secret, control-plane routes and responses do not change.
- New sandboxes are private by default. Clients that open sandbox ports from a browser must pass `allowPublicTraffic: true`, or operators set the flag to `true`.
- Sessions created before keys were enabled have no owner. They no longer appear in the E2B API and expire normally.
- Clients that use a placeholder key such as `e2b_local` must switch to a real key.

## Risks and Mitigations

- **Public sandboxes.** Anyone who knows the ID of a public sandbox can reach it, including running code on port 49999. IDs are random UUIDs and no longer appear in other owners' lists, but they can leak through logs or shared URLs. Sandboxes are private by default, so this only applies to callers that opt in.
- **Direct WM access.** WM trusts the Router for the namespace and allows ownerless creates. A workload that can reach WM directly skips both checks, so WM must stay isolated from tenant workloads.
- **Native routes.** API keys only protect E2B routes. Native routes stay open unless OIDC is enabled.
- **Identity key cache.** API key owners reach WM through the same identity JWT as OIDC subjects. If the Router signing key changes, WM rejects the header until it reloads the public key ([#632](https://github.com/volcano-sh/agentcube/issues/632)). OIDC and API keys are affected the same way.
- **Revocation delay.** A removed key keeps working until the next successful reload, normally within 30 seconds on each Router replica. Failed reloads stretch this, so operators should alert on the last reload metric.
- **Issued tokens.** Removing a key does not revoke the envd or traffic tokens of sandboxes created with it. They keep working until the sandbox expires. To cut off access right away, operators delete the owner's sandboxes.
- **Key exposure.** The Secret holds only hashes, so reading it does not reveal working keys. Keys travel in a header, so the Router should use TLS.

## Test Plan

- Unit: parse and validate the Secret. Startup fails when the Secret is missing or invalid. Cover reloads that add or remove keys, invalid content that keeps the last valid set, and a deleted Secret that revokes every key. Cover a missing, unknown, and valid key, and header case.
- Unit: list, get, connect, timeout, and delete return 404 for another owner's session and for ownerless sessions. Create sends the mapped namespace and the identity header. A signing error returns 500 and does not call WM.
- Unit: on port 49999 and a custom port, cover a missing, wrong, and correct traffic token. Check that the header is removed before forwarding and that port 49983 is unaffected. Cover `allowPublicTraffic` set to true, false, and omitted with both flag values, and check that other `network` fields still return 501.
- E2E with the official SDKs: with two owners, B cannot list, get, connect to, or kill A's sandbox. A wrong key raises `AuthenticationException`. A private sandbox runs code with `run_code`, while a request to 49999 without the header gets 403. E2B and OIDC work together on one Router.

## Alternatives

- **OIDC tokens as API keys.** The SDK expects a long-lived key in its configuration. Short-lived JWTs would need refresh logic in every client. This can be added later without changing the key model.
- **Plain-text keys in the Secret.** Easier to set up, but anyone who can read the Secret or a backup of it gets working keys.
- **Keys in Redis or Valkey.** The store can lose data ([#649](https://github.com/volcano-sh/agentcube/issues/649)), and the keys would be lost with it.
- **An API key CRD.** More Kubernetes-native, and it could report when a key was last used, but it adds an API to maintain. A Secret is enough for a first version.
- **Mounting the Secret as a volume.** This avoids API calls, but the kubelet can take a minute or more to update the file, and the Deployment needs extra volume configuration.
- **`namespace/name` in `templateID`.** This would let one owner use templates from several namespaces, but it needs a per-owner namespace allowlist to block cross-namespace template access. One namespace per owner is enough for v1.

## Implementation Plan

1. Load and reload the Secret, add the API key middleware, and forward the owner to WM, failing closed if it cannot be signed. Limit list, get, connect, timeout, and delete to the owner, and pass the mapped namespace on create. Allow E2B routes with OIDC in the same step, so the two never run together without owner checks.
2. Add `network.allowPublicTraffic`, the stored traffic token, and the data-plane check.
3. Add Helm values, update the example README, and add SDK end-to-end tests.
