# Copyright The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest
from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient
from deepagents.middleware.memory import MemoryMiddleware

from langchain_agentcube import AgentcubeSandbox

RESPONSES = {
    "/api/files/present.md": (200, b"hello"),
    "/api/files/missing.md": (404, {"error": "File not found", "code": 404}),
    "/api/files/expired.md": (404, {"error": "session gone", "code": "SESSION_NOT_FOUND"}),
    "/api/files/unrouted.md": (404, {"error": "no matching entrypoint"}),
    "/api/files/plain.md": (404, b"404 page not found"),
    "/api/files/broken.md": (500, {"error": "File not found", "code": 500}),
}


class _Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        status, body = RESPONSES[self.path]
        if isinstance(body, dict):
            body = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


@pytest.fixture
def backend():
    server = HTTPServer(("127.0.0.1", 0), _Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    client = CodeInterpreterDataPlaneClient(
        session_id="test-session", base_url=f"http://127.0.0.1:{server.server_port}/"
    )
    yield AgentcubeSandbox(client=client)
    client.close()
    server.shutdown()
    server.server_close()
    thread.join()


def test_download_keeps_order_and_reports_missing_file(backend):
    missing, present = backend.download_files(["/missing.md", "/present.md"])

    assert (missing.path, missing.content, missing.error) == ("/missing.md", None, "file_not_found")
    assert (present.path, present.content, present.error) == ("/present.md", b"hello", None)


@pytest.mark.parametrize(
    ("path", "message"),
    [
        ("/expired.md", "session gone"),
        ("/unrouted.md", "404 Client Error"),
        ("/plain.md", "404 Client Error"),
        ("/broken.md", "500 Server Error"),
    ],
)
def test_download_keeps_other_errors(backend, path, message):
    (response,) = backend.download_files([path])

    assert response.content is None
    assert message in response.error


def test_missing_memory_file_is_skipped(backend):
    middleware = MemoryMiddleware(backend=backend, sources=["/missing.md", "/present.md"])

    update = middleware.before_agent({}, None, {})

    assert update["memory_contents"] == {"/present.md": "hello"}
