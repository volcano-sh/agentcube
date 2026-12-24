# E2B-Compatible CodeInterpreter Runtime

Reference container image and Kubernetes manifests for running an E2B-compatible
Code Interpreter sandbox on AgentCube.

## What's Included

- **[Dockerfile](Dockerfile)** (`linux/amd64`): layers Apache-2.0 [`envd`](https://github.com/e2b-dev/runtime) (`49983`) onto the upstream [`e2bdev/code-interpreter`](https://github.com/e2b-dev/code-interpreter) (`49999`) image.
- **[code-interpreter.yaml](code-interpreter.yaml)**:
  - `CodeInterpreter` CR (`authMode: none`, port `49983` for `envd` readiness probing, `warmPoolSize: 2`; set `warmPoolSize: 0` or remove it for direct cold-start pods).
  - Companion `NetworkPolicy` restricting ingress on `49983` to `workloadmanager` and `agentcube-router`, and `49999` to `agentcube-router` only.

## Build the Image

```bash
docker build --platform linux/amd64 -t e2b-code-interpreter:latest example/e2b-code-interpreter
```

If using a local `kind` cluster:

```bash
kind load docker-image e2b-code-interpreter:latest --name <cluster-name>
```

> **Note on `arm64`:** Upstream `e2bdev/code-interpreter:latest` is published for `linux/amd64` only.
> For native `linux/arm64` clusters, replace the final `FROM` stage with an `arm64` Python base image
> (e.g. `python:3.12-slim`), install Jupyter and the server files from
> [`e2b-dev/code-interpreter`](https://github.com/e2b-dev/code-interpreter/tree/main/template),
> and build `envd` with `--build-arg TARGETARCH=arm64`.

## Verify Locally

```bash
docker run -d --rm --platform linux/amd64 --name e2b-ci-test \
  -p 49983:49983 -p 49999:49999 e2b-code-interpreter:latest

# 1. Wait for envd and code-interpreter readiness
curl -fsS http://127.0.0.1:49983/health
curl -fsS http://127.0.0.1:49999/health

# 2. Initialize envd and verify the X-Envd-Version response header
curl -i -sS -X POST http://127.0.0.1:49983/init \
  -H "Content-Type: application/json" \
  -d '{"accessToken":"test-token","envVars":{"DEMO_VAR":"hello"}}'

# 3. Execute Python code via code-interpreter
curl -fsS -X POST http://127.0.0.1:49999/execute \
  -H "Content-Type: application/json" \
  -d '{"code":"print(1 + 1)"}'

docker stop e2b-ci-test
```

## Deploy to Kubernetes

```bash
# Update kubernetes.io/metadata.name in code-interpreter.yaml if AgentCube is not in the "agentcube" namespace.
kubectl apply -f example/e2b-code-interpreter/code-interpreter.yaml
```

The `CodeInterpreter` `metadata.name` (`e2b-code-interpreter`) maps directly to the E2B `templateID` in the `default` namespace.
