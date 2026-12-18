---
title: Sandbox Pool implement Placeholder Pods for VM-based sandboxes
authors:
  - "@pierre-gong"
reviewers:
  - TBD
approvers:
  - TBD
creation-date: 2026-11-30
last-updated: 2026-11-30
status: draft
tracking-issue: https://github.com/volcano-sh/agentcube/issues/430
---
# Sandbox Pool implement Placeholder Pods for VM-based sandboxes
## Summary

AgentCube currently has no VM-based fast path sandbox resource pool. In practice, this causes three problems:

1. **Sandbox availability is coupled to node-local manifests.** Sandboxes are materialized from files on the node, so the local manifest directory becomes a second source of truth and can drift from the Kubernetes API.
2. **API server jitter directly impacts sandbox availability.** Any control-plane hiccup or resync storm can cause sandbox state flapping on the node.
3. **No declarative, scalable pool abstraction.** There is no standard way to pre-allocate sandbox resources per node, or vertically resize a node's pool. Teams end up with bespoke scripts that are hard to operate and observe.

We need a Kubernetes-native layer that decouples sandbox readiness from API server churn, keeps sandboxes millisecond-ready on each node, and exposes pool management through declarative CRDs.

## Describe the solution you'd like

Introduce a `sandbox-pool` subsystem with **control plane** and **data plane** layers:

**Control plane**
- `sandbox-pool-controller` (cluster level, newly introduced): reconciles CRDs, aggregates phase, creates Placeholder Pods, and serves admission webhooks.
- `workload-manager` (already implemented): owns the sandbox inventory, stores sandbox information in **redis** (as it did before), and drives the node-level `sandbox-management` components.
- `router` (already implemented): an external ingress that routes requests to `agent-sandbox` for Pod-based sandboxes; `sandbox-proxy` per node cooperates with the router to proxy requests to VM-based sandboxes on nodes.
- `redis` (already implemented): the persistent store for sandbox information maintained by `workload-manager`.

**Data plane (two sandbox forms)**
- **Pod-based sandbox** (already implemented): `agent-sandbox` manages the sandbox that runs in a Pod.
- **VM-based sandbox**: a `Placeholder Pod` hosts the sandbox instances. On the node, `placeholder-agent` keeps the Placeholder Pod spec in sync and serves the containerd Task API; `sandbox-management` enforces cgroup limits and admits/destroys sandboxes; `sandbox-proxy` proxies data-plane traffic to the sandboxes.

The core idea is a **Placeholder Pod per node**. Every sandbox created through the API server is bound to a node-level Placeholder Pod, and the node agent keeps that Pod's spec consistent with the pool's effective resource policy. This makes the API server the single source of truth and removes the local manifest directory from the availability path, while `workload-manager` + `redis` keep the runtime inventory authoritative.

## Goals
- Expose pool management as declarative CRDs (`SandboxPoolSet`, `SandboxPool`, `SandboxGroup` and introduce Placeholder Pods managed by `sandbox-pool-controller` and `placeholder-agent`).
- Maintain an authoritative sandbox inventory in `workload-manager` + `redis` + `sandbox-management`, and route VM-based traffic through `router` and `sandbox-proxy`.
- Support Kata Containers and Kuasar with containerd as the runtime.
- Provide E2B compatibility.
- Provide clear phase/conditions, metrics, alerts, and documented failover behavior.
- Support vertical resizing of a Placeholder Pod in a later milestone (scale-up, scale-down).

## Non-goals
- Replacing the underlying MicroVM runtime (Kuasar) or containerd itself.
- Defining the sandbox image/template format; templates are referenced or built through the existing Build API.
- Checkpoint/restore and snapshot management are out of scope for the current milestone.
- Multi-cluster federation.

## Architecture

### System Overview
```mermaid
flowchart TB
    subgraph ControlPlane [Control Plane]
        direction TB
        router[router]
        wm[workload-manager]
        spc[sandbox-pool-controller]
        redis[(redis)]
    end

    subgraph DataPlane [Data Plane]
        direction TB
        subgraph Pod [Pod]
            agent_sb[agent-sandbox]
            sb1[sandbox]
            agent_sb --> sb1
        end

        subgraph VM ["VM (node)"]
            pa[placeholder-agent]
            sm[sandbox-management]
            sp[sandbox-proxy]

            subgraph PlaceholderPod [Placeholder Pod]
                sb2[sandbox]
                sb3[sandbox]
                sb4[sandbox]
            end

            pa --> PlaceholderPod
            sm --> sb3
            sp --> sb4
        end
    end

    %% Control plane internal connections
    router --> redis
    wm --> redis

    %% Cross-plane connections
    router --> agent_sb
    router --> sp
    wm --> agent_sb
    wm --> sm
    spc --> pa
```

### Compact ASCII Diagram

```text
          +--------+      +------------------+      +-------------------------+
          | router |      | workload-manager |      | sandbox-pool-controller |
          +--------+      +------------------+      +-------------------------+
           |  |  |              |  |  |                          |
     +-----+  |  |              |  |  +------------------------+ |
     |        |  +--------------+--+-------------------------+ | |
     v        |                 |  |                         | | |
  (redis) <---+-----------------+  |                         | | |
              |   +----------------+                         | | |
  ============|===|==========================================|=|=|============
  Control     |   |                                          | | |
  - - - - - - | - | - - - - - - - - - - - - - - - - - - - - -|-|-|- - - - - -
  Data        v   v                                          v v v
       +-----------------+  +-------------------------------------------------+
       | Pod             |  | VM (node)                                       |
       |                 |  |                                                 |
       | +-------------+ |  | +-------------------+ +------------+ +--------+ |
       | |agent-sandbox| |  | | placeholder-agent | |sandbox-mgmt| |sb-proxy| |
       | +-------------+ |  | +-------------------+ +------------+ +--------+ |
       |        |        |  |          |                  |             |     |
       |        v        |  |          v                  |             |     |
       | +-------------+ |  | +---------------------------------------------+ |
       | |   sandbox   | |  | | Placeholder Pod           v             v   | |
       | +-------------+ |  | |  +---------+   +---------+   +---------+    | |
       |                 |  | |  | sandbox |   | sandbox |   | sandbox |    | |
       +-----------------+  | |  +---------+   +---------+   +---------+    | |
                            | +---------------------------------------------+ |
                            +-------------------------------------------------+
```
*(Note: In the compact ASCII diagram above, `sandbox-mgmt` = `sandbox-management` and `sb-proxy` = `sandbox-proxy` to keep line width within 80 columns without horizontal truncation.)*

## Vertical resize (later milestone)

Stage ordering:
- **Scale-up**: raise Pod spec -> kubelet recreates containers -> shim `Create` -> agent `handleScaleUp` -> reload `sandbox-management` quota
- **Scale-down**: do not touch the Pod spec; mark `ResizeDeferred` and poll until allocated memory fits (`30s` ticker, `10m` timeout warning `ResizeDeferredStuck`)

## Deployment

The manifests under `deploy/yaml` include:
- Control plane: `sandbox-pool-controller` (Deployment/Service, or existing platform components)
- `crd-sandboxpool*.yaml`
- `placeholder-agent-daemonset.yaml` (+ systemd config), `sandbox-management-daemonset.yaml`, `sandbox-proxy-daemonset.yaml`
- `containerd-config.toml`
- `network-policy.yaml`, `alerting-rules.yaml`, etc.

## Describe alternatives you've considered

1. **Plain Pods without a pool.** Simpler, but gives up pre-warming and millisecond readiness, and reintroduces per-request scheduling latency.
2. **Keep node-local manifest directories as the source of truth.** Avoids API server dependency but reintroduces drift and flapping; rejected because the API server should be the single source of truth.
3. **Horizontal-only scaling.** Simpler than vertical resize, but wastes node capacity because a pool cannot shrink its per-node footprint without deleting instances.

## Acceptance criteria

- [ ] `SandboxPoolSet`, `SandboxPool`, and `SandboxGroup` CRDs install cleanly on a supported cluster.
- [ ] Creating a `SandboxPoolSet` results in N `SandboxPool` instances, each with a Ready Placeholder Pod.
- [ ] `workload-manager` persists sandbox information in `redis`, and `router` routes to `sandbox-proxy` which proxies requests to VM-based sandboxes.
- [ ] Unit, integration, and e2e coverage for the controller, agent, resize, and webhook paths.
- [ ] Deployment manifests, metrics, alert rules, and design docs are updated.