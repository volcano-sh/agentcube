# E2B-Compatible CodeInterpreter Runtime

Reference `linux/amd64` image (`envd` on `49983` + `e2bdev/code-interpreter` on `49999`) and Kubernetes manifests (`CodeInterpreter` with `authMode: none` + `NetworkPolicy`).

Use a trusted development cluster with [AgentCube installed](../../docs/getting-started.md#step-3-deploy-agentcube).
The Router disables E2B routes when OIDC is enabled. With OIDC off, the Router
does not validate E2B API keys. Keep the Router private.

## Build

```bash
docker build --platform linux/amd64 -t e2b-code-interpreter:latest example/e2b-code-interpreter
# For kind:
kind load docker-image e2b-code-interpreter:latest --name <cluster-name>
```

For `linux/arm64`, replace `e2bdev/code-interpreter:latest` with a Python base image, install the [`e2b-dev/code-interpreter`](https://github.com/e2b-dev/code-interpreter/tree/main/template) template, and pass `--build-arg TARGETARCH=arm64`.

## Verify Locally

```bash
docker run -d --rm --platform linux/amd64 --name e2b-ci-test \
  -p 127.0.0.1:49983:49983 -p 127.0.0.1:49999:49999 e2b-code-interpreter:latest

curl -fsS http://127.0.0.1:49983/health
curl -fsS http://127.0.0.1:49999/health

curl -i -sS -X POST http://127.0.0.1:49983/init \
  -H "Content-Type: application/json" \
  -d '{"accessToken":"test-token","envVars":{"DEMO_VAR":"hello"}}'

curl -fsS -X POST http://127.0.0.1:49999/execute \
  -H "Content-Type: application/json" \
  -d '{"code":"print(1 + 1)"}'

docker stop e2b-ci-test
```

## Deploy

```bash
# Adjust kubernetes.io/metadata.name in code-interpreter.yaml if AgentCube is not in the "agentcube" namespace.
kubectl apply -f example/e2b-code-interpreter/code-interpreter.yaml
```

## Run the E2B Python SDK locally

Forward the Router service and leave this terminal open. The SDK sends both
sandbox management and execution requests through this port.

```bash
kubectl -n agentcube port-forward svc/agentcube-router 8081:8080
```

In another terminal, use Python 3.10 or later in a virtual environment.
Check that names under `*.ac.localhost` resolve to loopback on your machine.
The Router reads the sandbox ID and destination port from the HTTP Host header.

```bash
python -m pip install e2b==2.68.1 e2b-code-interpreter==2.11.16
python -c 'import socket; print(socket.gethostbyname("49983-test.ac.localhost"))'
curl -fsS http://127.0.0.1:8081/health
```

The DNS check should print `127.0.0.1`. If it fails, configure your local DNS
resolver to map `*.ac.localhost` to `127.0.0.1` (e.g. `address=/ac.localhost/127.0.0.1`
in dnsmasq) and repeat the check.
If you use an HTTP proxy, add `127.0.0.1,.ac.localhost` to `NO_PROXY`.

Save this as `demo.py`. The template ID is the name of the `CodeInterpreter`
in the `default` namespace. The SDK requires an API key, so the example uses a
placeholder. The two connections share one sandbox and its filesystem.

```python
import time

import httpx
from e2b_code_interpreter import Sandbox

options = dict(
    api_url="http://127.0.0.1:8081",
    domain="ac.localhost:8081",
    api_key="e2b_local",
    http_version="1.1",
)

with Sandbox.create(
    template="e2b-code-interpreter", timeout=300, request_timeout=90, **options
) as sandbox:
    envd_url = f"http://{sandbox.get_host(49983)}"
    envd = Sandbox.connect(sandbox.sandbox_id, sandbox_url=envd_url, **options)
    envd.files.write("/tmp/message.txt", "Hello from AgentCube!")

    # On a cold start, envd can be ready before the code interpreter.
    code_url = f"http://{sandbox.get_host(49999)}"
    deadline = time.monotonic() + 60
    with httpx.Client(base_url=code_url) as client:
        while True:
            response = client.get("/health")
            if response.status_code != 502 or time.monotonic() >= deadline:
                response.raise_for_status()
                break
            time.sleep(1)

    interpreter = Sandbox.connect(sandbox.sandbox_id, sandbox_url=code_url, **options)
    result = interpreter.run_code(
        "from pathlib import Path\nprint(Path('/tmp/message.txt').read_text())"
    )
    if result.error:
        raise RuntimeError(result.error)
    print("".join(result.logs.stdout).strip())
```

Run `python demo.py`. It should print `Hello from AgentCube!`. The context
manager deletes the sandbox on exit, including when the example raises an error.

Stop the port-forward with Ctrl+C when you finish. The example keeps two
warm sandboxes available. To remove the pool and its NetworkPolicy, run
`kubectl delete -f example/e2b-code-interpreter/code-interpreter.yaml`.

## Use a private HTTPS domain

For a domain such as `ac.example.org`, route `api.ac.example.org` and
`*.ac.example.org` to the Router with a trusted TLS certificate. Preserve the
original Host header. Set `E2B_DOMAIN=ac.example.org` and `E2B_API_KEY=e2b_local`
and leave `E2B_API_URL` and `E2B_SANDBOX_URL` unset. The SDK then selects the
correct host for each port. You can call `sandbox.files.write()` and
`sandbox.run_code()` directly on the object returned by
`Sandbox.create(template="e2b-code-interpreter")` without the local URL overrides.

## Runtime limits

- The template sets CPU and memory. The Router ignores per-request `cpuCount` and `memoryMB` overrides.
- The example caps sandbox lifetime at one hour and reclaims idle sandboxes after 15 minutes.
  To override the idle timeout in seconds, pass `metadata={"agentcube.io/idle-timeout": "120"}` to `Sandbox.create()`.
- The example NetworkPolicy allows Router traffic only to ports 49983 and 49999.
  To reach a custom service with `sandbox.get_host(port)`, allow that port from the Router in the policy.
