# AgentCube E2E Tests

End-to-end tests for AgentCube backend services, validating the complete request flow from SDK to execution runtime.

## Test Scope

### Components Tested

| Component | Description |
|-----------|-------------|
| **Python SDK** (`sdk-python`) | `CodeInterpreterClient` - session management, code execution, file operations |
| **WorkloadManager** | Control plane - session creation/deletion, pod scheduling |
| **Router** | Data plane - request signing (JWT) and forwarding |
| **PicoD** | Code execution runtime with authentication verification |
| **agent-sandbox** | Kubernetes sandbox lifecycle management |

### Components NOT Tested

| Component | Description |
|-----------|-------------|
| **CLI** (`cmd/cli`) | `kubectl agentcube` commands (pack, build, publish, invoke, status) |

## Request Flow

1. **Session Creation**: SDK → WorkloadManager → agent-sandbox (creates Pod with PicoD)
2. **Code Execution**: SDK → Router (signs request) → PicoD (verifies signature, executes code)
3. **Session Deletion**: SDK → WorkloadManager → agent-sandbox (deletes Pod)

## What the Script Does

The `run_e2e.sh` script performs the following steps:

1. Creates a Kind cluster
2. Installs CRDs and agent-sandbox
3. **Builds Docker images** (`make docker-build`, `make docker-build-router`, `make docker-build-picod`)
4. Loads images into Kind cluster
5. Deploys Redis, WorkloadManager, and Router
6. Creates test resources (AgentRuntime, CodeInterpreter)
7. Runs Go tests, Python SDK tests, MCP tests (local HTTP, stdio, and in-cluster Deployment when setup is not skipped)
8. Cleans up resources

## Prerequisites

- **Docker** - Container runtime
- **Kind** - Kubernetes in Docker
- **kubectl** - Kubernetes CLI
- **Python 3.8+** - For SDK tests
- **Go** (version specified in `go.mod`) - For Go tests

## Running Tests

```bash
# Run all E2E tests (creates Kind cluster, deploys services, runs tests)
./test/e2e/run_e2e.sh

# Skip cluster recreation (faster for re-runs)
E2E_CLEAN_CLUSTER=false ./test/e2e/run_e2e.sh

# Skip all setup and run tests directly (assumes cluster is already set up)
E2E_SKIP_SETUP=true ./test/e2e/run_e2e.sh
```

### E2B Python SDK (optional)

Run this suite separately against an AgentCube cluster with Router OIDC disabled.
Build and load the [E2B runtime](../../example/e2b-code-interpreter/README.md)
for the node architecture. The local machine must resolve `*.ac.localhost` to loopback.

```bash
kubectl apply -f example/e2b-code-interpreter/code-interpreter.yaml
kubectl -n agentcube port-forward svc/agentcube-router 8081:8080

# In another terminal at the repository root
uv run test/e2e/e2b_sdk.py -v
```

The example uses a warm pool. To test cold starts, apply the manifest with
`warmPoolSize: 0` and rerun the suite. Set `ROUTER_LOCAL_PORT` if using a
different local port. The SDK connects over HTTP through the same port-forward
for both envd and Jupyter, using the sandbox ID and port in the Host header.

## Test Cases

### Go Tests (`e2e_test.go`)

| Test | Description |
|------|-------------|
| `TestAgentRuntimeBasicInvocation` | Basic echo agent invocation (basic, empty, complex input) |
| `TestAgentRuntimeErrorHandling` | Error handling for non-existent runtimes |
| `TestAgentRuntimeSessionTTL` | Session timeout and cleanup verification |

### Python SDK Tests (`test_codeinterpreter.py`)

| Test | Description |
|------|-------------|
| `test_case1_simple_code_execution_auto_session` | Simple code execution with auto-created session |
| `test_case2_code_execution_in_session` | Stateless execution verification (variables not preserved) |
| `test_case3_file_based_workflow_fibonacci_json` | File upload, execution, and download workflow |

### Code Interpreter MCP (`test_mcp_code_interpreter.py`)

| Test | Description |
|------|-------------|
| `test_mcp_protocol_initialize_ping_list_tools` | MCP `initialize`, notification path, `ping`, `tools/list`; asserts tools `run_code`, `execute_command`, `write_file`, `list_files`, `stop_session` |
| `test_mcp_execute_command` | `execute_command`: `echo` output |
| `test_mcp_execute_command_failure` | Nonzero exit preserves stderr and exit code in the MCP tool error |
| `test_mcp_stateless_execution_nameerror` | Two `run_code` on same session (SDK case2); second expects `is_error` + NameError-like text |
| `test_mcp_write_list_run_code_file_workflow` | `write_file` → `list_files` → `run_code` read file; `session_reuse` + `stop_session` (light SDK case3 + reuse) |

Minimal **`run_code`** smoke (SDK case1 style) lives in **`test_mcp_code_interpreter_stdio.py`** and **`test_mcp_code_interpreter_k8s.py`** to avoid duplicating the same check three times.

**`test_mcp_code_interpreter_stdio.py`** — MCP **stdio**: `stdio_client` spawns `python -m agentcube_code_interpreter_mcp --transport stdio`, then `initialize` / `list_tools` / `run_code` against live Router/WM (same env as other Python E2E).

**`test_mcp_code_interpreter_k8s.py`** — MCP **in-cluster**: `run_e2e.sh` builds the MCP image, loads it into Kind, applies `integrations/code-interpreter-mcp/deployment.yaml`, injects `API_TOKEN`, port-forwards `svc/agentcube-code-interpreter-mcp`, sets **`MCP_K8S_MCP_URL`**, then runs streamable-http client tests against the Pod.

When **`E2E_SKIP_SETUP=true`**, the in-cluster MCP build/load/deploy step is **skipped** (image may not exist in Kind).

Local subprocess MCP tests use **Streamable HTTP** at `/mcp` on `127.0.0.1:19245` by default (`MCP_E2E_HOST` / `MCP_E2E_PORT`).

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `E2E_CLUSTER_NAME` | `agentcube-e2e` | Kind cluster name |
| `E2E_CLEAN_CLUSTER` | `true` | Delete and recreate cluster before tests |
| `E2E_SKIP_SETUP` | `false` | Skip all setup steps (cluster creation, image building, deployments) and run tests directly against existing cluster |
| `AGENTCUBE_NAMESPACE` | `agentcube` | Kubernetes namespace for deployments |
| `E2E_VENV_DIR` | `/tmp/agentcube-e2e-venv` | Python virtual environment path |
| `WORKLOAD_MANAGER_LOCAL_PORT` | `8080` | Local port for WorkloadManager |
| `ROUTER_LOCAL_PORT` | `8081` | Local port for Router |
| `MCP_K8S_LOCAL_PORT` | `19446` | Local port for port-forward to in-cluster MCP Service |
| `MCP_K8S_MCP_URL` | *(set by script)* | e.g. `http://127.0.0.1:19446/mcp` — only required for `test_mcp_code_interpreter_k8s.py` when run alone |

## Test Resources

| File | Description |
|------|-------------|
| `echo_agent.yaml` | AgentRuntime CR for echo agent tests |
| `e2e_code_interpreter.yaml` | CodeInterpreter CR for SDK tests |

## Adding New Tests

### Go Tests (`e2e_test.go`)

Add test functions to `e2e_test.go` following the existing patterns.

### Python SDK Tests (`test_codeinterpreter.py`)

Add test methods to `TestCodeInterpreterE2E` class in `test_codeinterpreter.py`.

## Cleanup

The test script automatically cleans up:

- Port-forward processes
- Python virtual environment
- Temporary files

To manually delete the Kind cluster:

```bash
kind delete cluster --name agentcube-e2e
```
