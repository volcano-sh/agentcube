# Copyright The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""
Tests for session handling in `agentcube invoke`.

A session saved in agent_metadata.yaml that the router no longer knows
(404 with code SESSION_NOT_FOUND) must be cleared instead of being resent
forever, while a session header passed explicitly by the user must never
change the saved metadata.
"""

from pathlib import Path

import httpx
import pytest
import yaml

from agentcube.runtime.invoke_runtime import InvokeRuntime

ENDPOINT = "http://router.test"
SAVED_SESSION = "saved-session"
NEW_SESSION = "new-session"


class FakeRouter:
    """Records requests and answers like the AgentCube router."""

    def __init__(self, live_sessions=(), not_found_body=None, not_found_headers=None, on_request=None):
        self.live_sessions = set(live_sessions)
        self.not_found_body = not_found_body
        self.not_found_headers = not_found_headers
        self.on_request = on_request
        self.requests = []

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if self.on_request:
            self.on_request()
        session_id = request.headers.get("x-agentcube-session-id")
        if self.not_found_body is not None:
            return httpx.Response(404, json=self.not_found_body, headers=self.not_found_headers)
        # Router-level SESSION_NOT_FOUND: no session header on the response.
        if session_id and session_id not in self.live_sessions:
            return httpx.Response(404, json={
                "error": f'sessions.agentcube.volcano.sh "{session_id}" not found',
                "code": "SESSION_NOT_FOUND",
            })
        session_id = session_id or NEW_SESSION
        return httpx.Response(200, json={"ok": True}, headers={"x-agentcube-session-id": session_id})

    def sent_session_headers(self, index=-1):
        return self.requests[index].headers.get_list("x-agentcube-session-id")


@pytest.fixture
def router(monkeypatch):
    real_client = httpx.AsyncClient

    def install(**kwargs):
        fake = FakeRouter(**kwargs)

        def client_factory(*args, **client_kwargs):
            client_kwargs["transport"] = httpx.MockTransport(fake)
            return real_client(*args, **client_kwargs)

        monkeypatch.setattr(httpx, "AsyncClient", client_factory)
        return fake

    return install


def make_workspace(tmp_path: Path, session_id=None) -> Path:
    metadata = {
        "agent_name": "hello-agent",
        "entrypoint": "python main.py",
        "agent_id": "hello-agent",
        "agent_endpoint": ENDPOINT,
    }
    if session_id:
        metadata["session_id"] = session_id
    (tmp_path / "agent_metadata.yaml").write_text(yaml.safe_dump(metadata), encoding="utf-8")
    return tmp_path


def saved_session(workspace: Path):
    return yaml.safe_load((workspace / "agent_metadata.yaml").read_text(encoding="utf-8")).get("session_id")


def invoke(workspace: Path, headers=None):
    # provider="none" skips Kubernetes client setup, which invoke does not need.
    return InvokeRuntime(provider="none").invoke(workspace, {"q": "hi"}, headers)


def test_saved_session_is_sent_and_kept_while_live(tmp_path, router):
    fake = router(live_sessions={SAVED_SESSION})
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    assert invoke(workspace) == {"ok": True}

    assert fake.sent_session_headers() == [SAVED_SESSION]
    assert saved_session(workspace) == SAVED_SESSION


def test_expired_saved_session_is_cleared_with_clear_error(tmp_path, router):
    fake = router()
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    with pytest.raises(RuntimeError, match="cleared from agent_metadata.yaml; re-run the command"):
        invoke(workspace)

    assert len(fake.requests) == 1, "must not retry silently"
    assert saved_session(workspace) is None


def test_invoke_after_clearing_starts_a_new_session(tmp_path, router):
    fake = router()
    workspace = make_workspace(tmp_path, SAVED_SESSION)
    with pytest.raises(RuntimeError):
        invoke(workspace)

    assert invoke(workspace) == {"ok": True}

    assert fake.sent_session_headers() == []
    assert saved_session(workspace) == NEW_SESSION


@pytest.mark.parametrize("header_name", ["X-Agentcube-Session-Id", "x-agentcube-session-id", "X-AGENTCUBE-SESSION-ID"])
def test_user_session_header_wins_and_metadata_is_not_overwritten(tmp_path, router, header_name):
    fake = router(live_sessions={"user-session"})
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    invoke(workspace, {header_name: "user-session"})

    assert fake.sent_session_headers() == ["user-session"]
    assert saved_session(workspace) == SAVED_SESSION


def test_user_session_header_not_found_leaves_metadata_untouched(tmp_path, router):
    router()
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    with pytest.raises(RuntimeError, match="Remove or update the X-Agentcube-Session-Id header"):
        invoke(workspace, {"x-agentcube-session-id": "user-session"})

    assert saved_session(workspace) == SAVED_SESSION


def test_user_session_header_does_not_save_new_session(tmp_path, router):
    router(live_sessions={"user-session"})
    workspace = make_workspace(tmp_path)

    invoke(workspace, {"X-Agentcube-Session-Id": "user-session"})

    assert saved_session(workspace) is None


@pytest.mark.parametrize("body", [
    {"error": 'agentruntimes.agentcube.volcano.sh "hello-agent" not found'},
    {"error": "not found", "code": "SOMETHING_ELSE"},
])
def test_other_404s_keep_saved_session(tmp_path, router, body):
    router(not_found_body=body)
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    with pytest.raises(RuntimeError, match="Agent returned error 404"):
        invoke(workspace)

    assert saved_session(workspace) == SAVED_SESSION


def test_app_level_404_with_session_header_keeps_saved_session(tmp_path, router):
    # A 404 forwarded from the sandbox carries the session header, even if its
    # body happens to use the same error code.
    router(
        not_found_body={"error": "not found", "code": "SESSION_NOT_FOUND"},
        not_found_headers={"x-agentcube-session-id": SAVED_SESSION},
    )
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    with pytest.raises(RuntimeError, match="Agent returned error 404"):
        invoke(workspace)

    assert saved_session(workspace) == SAVED_SESSION


def test_late_404_does_not_clear_a_newer_saved_session(tmp_path, router):
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    def newer_invoke_saves_session():
        metadata = yaml.safe_load((workspace / "agent_metadata.yaml").read_text(encoding="utf-8"))
        metadata["session_id"] = "newer-session"
        (workspace / "agent_metadata.yaml").write_text(yaml.safe_dump(metadata), encoding="utf-8")

    router(on_request=newer_invoke_saves_session)

    with pytest.raises(RuntimeError, match="already holds a different session"):
        invoke(workspace)

    assert saved_session(workspace) == "newer-session"


def test_late_404_after_session_was_already_cleared(tmp_path, router):
    workspace = make_workspace(tmp_path, SAVED_SESSION)

    def other_invoke_clears_session():
        (workspace / "agent_metadata.yaml").write_text(yaml.safe_dump({
            "agent_name": "hello-agent",
            "entrypoint": "python main.py",
            "agent_id": "hello-agent",
            "agent_endpoint": ENDPOINT,
        }), encoding="utf-8")

    router(on_request=other_invoke_clears_session)

    with pytest.raises(RuntimeError, match="cleared from agent_metadata.yaml; re-run the command"):
        invoke(workspace)

    assert saved_session(workspace) is None


def test_session_not_found_without_a_sent_session_is_a_plain_404(tmp_path, router):
    router(not_found_body={"error": "not found", "code": "SESSION_NOT_FOUND"})
    workspace = make_workspace(tmp_path)

    with pytest.raises(RuntimeError, match="Agent returned error 404"):
        invoke(workspace)

    assert saved_session(workspace) is None


def test_caller_headers_dict_is_not_mutated(tmp_path, router):
    router(live_sessions={SAVED_SESSION})
    workspace = make_workspace(tmp_path, SAVED_SESSION)
    headers = {"Authorization": "Bearer token"}

    invoke(workspace, headers)

    assert headers == {"Authorization": "Bearer token"}
