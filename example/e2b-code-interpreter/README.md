# E2B-Compatible CodeInterpreter Runtime

Reference `linux/amd64` image (`envd` on `49983` + `e2bdev/code-interpreter` on `49999`) and Kubernetes manifests (`CodeInterpreter` with `authMode: none` + `NetworkPolicy`).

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
