# Project Structure

This page provides an overview of the AgentCube repository layout to help you find your way around the codebase.

## Directory Layout

| Directory | Description |
| :--- | :--- |
| `cmd/` | Main entry points for AgentCube binaries (`workload-manager`, `router`, `picod`). |
| `pkg/` | Core logic and libraries used across the project. |
| `pkg/apis/` | Kubernetes Custom Resource Definitions (CRDs) and API types. |
| `pkg/workloadmanager/` | Implementation of the Control Plane (Workload Manager). |
| `pkg/router/` | Implementation of the Data Plane (AgentCube Router). |
| `pkg/picod/` | Implementation of the code execution daemon that runs inside CodeInterpreter sandboxes. |
| `manifests/` | Helm charts and base Kubernetes manifests for deployment. |
| `sdk-python/` | The official Python SDK for interacting with AgentCube. |
| `client-go/` | Generated Go client for AgentCube CRDs. |
| `docs/` | Project documentation, design proposals, and the Docusaurus website source. |
| `example/` | Real-world usage examples such as the Browser Agent, CodeInterpreter, and AgentRuntime manifests. |
| `test/` | End-to-end and integration tests. |
| `hack/` | Scripts for code generation, copyright headers, and boilerplate. |

## Key Components

### Control Plane

Located in `pkg/workloadmanager/`, this component manages the lifecycle of sessions and sandboxes. It interacts with the Kubernetes API to provision pods.

### Data Plane

Located in `pkg/router/`, the router is a high-performance proxy that handles request routing and authentication for agent sessions.

### Runtime

Located in `pkg/picod/`, PicoD is the client-facing daemon used by CodeInterpreter sandboxes. It provides the execution environment for user scripts and file operations.
