# Multi-stage build for an E2B-compatible Code Interpreter sandbox image (linux/amd64)
# combining Apache-2.0 envd (49983) with e2bdev/code-interpreter (49999).

FROM --platform=$BUILDPLATFORM golang:1.26.8-alpine AS envd-builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG ENVD_REPO=https://github.com/e2b-dev/runtime.git
ARG ENVD_COMMIT=eee3ca0809921a7a34b4d032e3601e92ca1304ef

ENV GOTOOLCHAIN=auto
RUN apk add --no-cache git

WORKDIR /src
RUN git init . && \
    git remote add origin "${ENVD_REPO}" && \
    git fetch --depth 1 origin "${ENVD_COMMIT}" && \
    git checkout FETCH_HEAD

# Make oom_score_adj best-effort in Kubernetes Pods without CAP_SYS_RESOURCE.
RUN grep -Fq 'echo %d > /proc/$$/oom_score_adj && exec' /src/packages/envd/internal/services/process/handler/spawn_unix.go && \
    sed -i 's#echo %d > /proc/\$\$/oom_score_adj && exec#{ echo %d > /proc/$$/oom_score_adj; } 2>/dev/null || true; exec#' \
    /src/packages/envd/internal/services/process/handler/spawn_unix.go

WORKDIR /src/packages/envd
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/envd .

FROM e2bdev/code-interpreter:latest

USER root
COPY --from=envd-builder /out/envd /usr/bin/envd

EXPOSE 49983 49999
ENTRYPOINT ["/bin/bash", "-c", "/root/.jupyter/start-up.sh >/var/log/code-interpreter.log 2>&1 & exec /usr/bin/envd --isnotfc --no-cgroups --port 49983 --verbose"]
