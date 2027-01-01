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
Unit tests for CodeInterpreterClient session management.

Tests cover:
- Session creation
- Session reuse
- Context manager behavior
- Error handling / resource cleanup
"""

import json
import os
import tempfile
import unittest
from unittest.mock import Mock, patch

import requests

# Set required env var before import
os.environ.setdefault("ROUTER_URL", "http://mock-router:8080")

from agentcube.code_interpreter import CodeInterpreterClient
from agentcube.clients.control_plane import ControlPlaneClient
from agentcube.exceptions import CommandExecutionError, SessionError, SessionNotFoundError


class TestCodeInterpreterClientInit(unittest.TestCase):
    """Test client initialization."""

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_init_creates_session(self, mock_cp_class, mock_dp_class):
        """Session should be created on init."""
        mock_cp = Mock()
        mock_cp.create_session.return_value = "new-session-123"
        mock_cp_class.return_value = mock_cp

        client = CodeInterpreterClient(router_url="http://test:8080")

        # Session should be created
        self.assertEqual(client.session_id, "new-session-123")
        mock_cp.create_session.assert_called_once_with(
            name="my-interpreter",
            namespace="default",
            ttl=None,
            idle_timeout=None,
        )
        mock_dp_class.assert_called_once()

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_init_forwards_session_timeouts(self, mock_cp_class, mock_dp_class):
        mock_cp = Mock()
        mock_cp.create_session.return_value = "new-session-123"
        mock_cp_class.return_value = mock_cp

        CodeInterpreterClient(router_url="http://test:8080", ttl=600, idle_timeout=120)

        mock_cp.create_session.assert_called_once_with(
            name="my-interpreter",
            namespace="default",
            ttl=600,
            idle_timeout=120,
        )

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_init_with_session_id_reuses_session(self, mock_cp_class, mock_dp_class):
        """Providing session_id should reuse existing session."""
        mock_cp = Mock()
        mock_cp_class.return_value = mock_cp

        client = CodeInterpreterClient(
            router_url="http://test:8080",
            session_id="existing-session-123"
        )

        # Should reuse session, not create new
        self.assertEqual(client.session_id, "existing-session-123")
        mock_cp.create_session.assert_not_called()
        mock_dp_class.assert_called_once()


class TestControlPlaneClientTimeouts(unittest.TestCase):
    @patch('agentcube.clients.control_plane.create_session')
    def test_omits_timeouts_by_default(self, mock_create_session):
        session = Mock()
        response = Mock()
        response.json.return_value = {"sessionId": "new-session-123"}
        session.post.return_value = response
        session.headers = {}
        mock_create_session.return_value = session

        client = ControlPlaneClient(workload_manager_url="http://test:8080")
        client.create_session()

        payload = session.post.call_args.kwargs["json"]
        self.assertNotIn("ttl", payload)
        self.assertNotIn("idleTimeout", payload)

    @patch('agentcube.clients.control_plane.create_session')
    def test_includes_explicit_timeouts(self, mock_create_session):
        session = Mock()
        response = Mock()
        response.json.return_value = {"sessionId": "new-session-123"}
        session.post.return_value = response
        session.headers = {}
        mock_create_session.return_value = session

        client = ControlPlaneClient(workload_manager_url="http://test:8080")
        client.create_session(ttl=600, idle_timeout=120)

        payload = session.post.call_args.kwargs["json"]
        self.assertEqual(payload["ttl"], 600)
        self.assertEqual(payload["idleTimeout"], 120)


class TestSessionIdProperty(unittest.TestCase):
    """Test session_id property."""

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_session_id_available_after_init(self, mock_cp_class, mock_dp_class):
        """session_id should be available after init."""
        mock_cp = Mock()
        mock_cp.create_session.return_value = "new-session-456"
        mock_cp_class.return_value = mock_cp

        client = CodeInterpreterClient(router_url="http://test:8080")

        # session_id should be available
        self.assertEqual(client.session_id, "new-session-456")


class TestSessionReuse(unittest.TestCase):
    """Test session reuse across multiple client instances."""

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_reuse_session_no_new_creation(self, mock_cp_class, mock_dp_class):
        """Reusing session_id should not create new session."""
        mock_cp = Mock()
        mock_cp_class.return_value = mock_cp

        # Create client with existing session_id
        _client = CodeInterpreterClient(
            router_url="http://test:8080",
            session_id="reused-session-789"
        )

        # Should NOT create new session
        mock_cp.create_session.assert_not_called()
        # CodeInterpreterDataPlaneClient should use the provided session_id
        mock_dp_class.assert_called_once()
        call_kwargs = mock_dp_class.call_args[1]
        self.assertEqual(call_kwargs['session_id'], "reused-session-789")

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_missing_session_is_invalidated(self, mock_cp_class, mock_dp_class):
        mock_cp_class.return_value = Mock()
        mock_dp = Mock()
        mock_dp_class.return_value = mock_dp

        client = CodeInterpreterClient(
            router_url="http://test:8080",
            session_id="expired-session",
        )
        callback = mock_dp_class.call_args.kwargs["on_session_not_found"]
        callback()

        self.assertIsNone(client.session_id)
        with self.assertRaises(SessionError):
            client.list_files()
        mock_dp.list_files.assert_not_called()


class TestContextManager(unittest.TestCase):
    """Test context manager behavior."""

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_context_manager_calls_stop(self, mock_cp_class, mock_dp_class):
        """Context manager should call stop() on exit."""
        mock_cp = Mock()
        mock_cp.create_session.return_value = "ctx-session-123"
        mock_cp_class.return_value = mock_cp

        mock_dp = Mock()
        mock_dp_class.return_value = mock_dp

        with CodeInterpreterClient(router_url="http://test:8080") as _client:
            pass  # Session already created in __init__

        # stop() should delete session
        mock_cp.delete_session.assert_called_once_with("ctx-session-123")
        mock_dp.close.assert_called_once()
        mock_cp.close.assert_called_once()


class TestResourceLeakPrevention(unittest.TestCase):
    """Test that resources are cleaned up on failure."""

    @patch('agentcube.code_interpreter.CodeInterpreterDataPlaneClient')
    @patch('agentcube.code_interpreter.ControlPlaneClient')
    def test_cleanup_on_dp_init_failure(self, mock_cp_class, mock_dp_class):
        """Session should be deleted if CodeInterpreterDataPlaneClient init fails."""
        mock_cp = Mock()
        mock_cp.create_session.return_value = "leaked-session-999"
        mock_cp_class.return_value = mock_cp

        # Make CodeInterpreterDataPlaneClient init fail
        mock_dp_class.side_effect = Exception("Connection failed")

        with self.assertRaises(Exception) as ctx:
            CodeInterpreterClient(router_url="http://test:8080")

        self.assertIn("Connection failed", str(ctx.exception))

        # Session should be cleaned up
        mock_cp.delete_session.assert_called_once_with("leaked-session-999")


class TestCodeInterpreterDataPlaneSessionErrors(unittest.TestCase):
    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_session_not_found_raises_typed_error_and_invalidates(self, mock_create_session):
        session = Mock()
        response = requests.Response()
        response.status_code = 404
        response._content = b'{"code":"SESSION_NOT_FOUND","error":"session expired"}'
        session.request.return_value = response
        session.headers = requests.structures.CaseInsensitiveDict({
            "x-agentcube-session-id": "expired-session",
        })
        mock_create_session.return_value = session
        callback = Mock()

        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        client = CodeInterpreterDataPlaneClient(
            session_id="expired-session",
            base_url="http://router/invocations/",
            on_session_not_found=callback,
        )

        with self.assertRaises(SessionNotFoundError) as ctx:
            client.list_files()

        self.assertEqual(ctx.exception.session_id, "expired-session")
        self.assertIsNone(client.session_id)
        self.assertNotIn("x-agentcube-session-id", session.headers)
        callback.assert_called_once_with()
        with self.assertRaises(SessionError):
            client.list_files()
        session.request.assert_called_once()

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_application_404_remains_http_error(self, mock_create_session):
        session = Mock()
        response = requests.Response()
        response.status_code = 404
        response._content = b'{"error":"application route not found"}'
        session.request.return_value = response
        session.headers = requests.structures.CaseInsensitiveDict({
            "x-agentcube-session-id": "active-session",
        })
        mock_create_session.return_value = session

        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        client = CodeInterpreterDataPlaneClient(
            session_id="active-session",
            base_url="http://router/invocations/",
        )

        with self.assertRaises(requests.exceptions.HTTPError):
            client.list_files()

        self.assertEqual(client.session_id, "active-session")


class TestCodeInterpreterDataPlaneDownloadPath(unittest.TestCase):
    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_download_file_encodes_remote_path(self, mock_create_session):
        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        cases = {
            "plain.txt": "api/files/plain.txt",
            "/dir/plain.txt": "api/files/dir/plain.txt",
            "data#v2.csv": "api/files/data%23v2.csv",
            "notes?.txt": "api/files/notes%3F.txt",
            "%41.txt": "api/files/%2541.txt",
            "sub dir/100%.txt": "api/files/sub%20dir/100%25.txt",
            "./plain.txt": "api/files/plain.txt",
            "a/../b.txt": "api/files/b.txt",
            "..hidden": "api/files/..hidden",
        }
        for remote_path, expected_suffix in cases.items():
            with self.subTest(remote_path=remote_path):
                session = Mock()
                response = requests.Response()
                response.status_code = 200
                response._content = b"file contents"
                response._content_consumed = True
                session.request.return_value = response
                session.headers = requests.structures.CaseInsensitiveDict()
                mock_create_session.return_value = session

                client = CodeInterpreterDataPlaneClient(
                    session_id="active-session",
                    base_url="http://router/invocations/",
                )
                with tempfile.TemporaryDirectory() as tmp:
                    local_path = os.path.join(tmp, "out")
                    client.download_file(remote_path, local_path)
                    with open(local_path, "rb") as f:
                        self.assertEqual(f.read(), b"file contents")

                url = session.request.call_args.kwargs["url"]
                self.assertEqual(url, "http://router/invocations/" + expected_suffix)

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_download_file_closes_response_when_destination_cannot_be_opened(self, mock_create_session):
        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        session = mock_create_session.return_value
        response = requests.Response()
        response.status_code = 200
        response.raw = Mock()
        session.request.return_value = response

        client = CodeInterpreterDataPlaneClient(
            session_id="active-session",
            base_url="http://router/invocations/",
        )
        with tempfile.TemporaryDirectory() as destination:
            with self.assertRaises(OSError):
                client.download_file("remote.txt", destination)

        response.raw.close.assert_called_once_with()
        response.raw.release_conn.assert_called_once_with()

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_download_file_closes_response_on_http_error(self, mock_create_session):
        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        session = mock_create_session.return_value
        response = requests.Response()
        response.status_code = 500
        response.url = "http://router/invocations/api/files/remote.txt"
        response.raw = Mock()
        session.request.return_value = response

        client = CodeInterpreterDataPlaneClient(
            session_id="active-session",
            base_url="http://router/invocations/",
        )
        with tempfile.TemporaryDirectory() as directory:
            destination = os.path.join(directory, "out.txt")
            with self.assertRaises(requests.HTTPError) as error:
                client.download_file("remote.txt", destination)
            self.assertFalse(os.path.exists(destination))

        self.assertIs(error.exception.response, response)
        response.raw.close.assert_called_once_with()
        response.raw.release_conn.assert_called_once_with()

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_download_file_rejects_paths_outside_files_endpoint(self, mock_create_session):
        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        session = Mock()
        session.headers = requests.structures.CaseInsensitiveDict()
        mock_create_session.return_value = session
        client = CodeInterpreterDataPlaneClient(
            session_id="active-session",
            base_url="http://router/invocations/",
        )

        for remote_path in ["", "/", ".", "./", "..", "../../health", "a/../../x", "/../../../v1"]:
            with self.subTest(remote_path=remote_path):
                with tempfile.TemporaryDirectory() as tmp:
                    with self.assertRaises(ValueError):
                        client.download_file(remote_path, os.path.join(tmp, "out"))
        session.request.assert_not_called()


class TestCodeInterpreterDataPlaneExecute(unittest.TestCase):
    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_execute_command_sends_shell_for_strings_only(self, mock_create_session):
        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        cases = [
            ("whoami && pwd", ["/bin/sh", "-c", "whoami && pwd"]),
            (["echo", "a && b"], ["echo", "a && b"]),
        ]
        for command, expected in cases:
            with self.subTest(command=command):
                session = Mock()
                response = requests.Response()
                response.status_code = 200
                response._content = b'{"stdout": "ok", "stderr": "", "exit_code": 0}'
                session.request.return_value = response
                session.headers = requests.structures.CaseInsensitiveDict()
                mock_create_session.return_value = session

                client = CodeInterpreterDataPlaneClient(
                    session_id="active-session",
                    base_url="http://router/invocations/",
                )
                self.assertEqual(client.execute_command(command), "ok")

                body = json.loads(session.request.call_args.kwargs["data"])
                self.assertEqual(body["command"], expected)


class TestCodeInterpreterDataPlaneRunCodeScripts(unittest.TestCase):
    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_run_code_uses_a_new_script_per_call_with_the_same_clock(self, mock_create_session):
        """Two run_code calls in one millisecond write different scripts; catches calls running each other's code."""
        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        session = Mock()
        session.headers = requests.structures.CaseInsensitiveDict()
        mock_create_session.return_value = session
        client = CodeInterpreterDataPlaneClient(
            session_id="active-session",
            base_url="http://router/invocations/",
        )

        for language in ("python", "bash"):
            with self.subTest(language=language):
                written_paths = []
                executed_commands = []
                client.write_file = Mock(side_effect=lambda content, path: written_paths.append(path))
                client.execute_command = Mock(
                    side_effect=lambda command, timeout=None: executed_commands.append(command) or ""
                )

                with patch('time.time', return_value=1796710591.419):
                    client.run_code(language, "echo first")
                    client.run_code(language, "echo second")

                self.assertEqual(len(written_paths), 2)
                self.assertNotEqual(written_paths[0], written_paths[1])
                for written_path in written_paths:
                    self.assertTrue(
                        any(written_path in " ".join(command) for command in executed_commands),
                        "script %s is never run" % written_path,
                    )

    def _client_with_recorded_commands(self, mock_create_session, run_outcome, cleanup_outcome=None):
        """Builds a client whose execute_command records each command and returns or raises the given outcomes."""
        from agentcube.clients.code_interpreter_data_plane import CodeInterpreterDataPlaneClient

        session = Mock()
        session.headers = requests.structures.CaseInsensitiveDict()
        mock_create_session.return_value = session
        client = CodeInterpreterDataPlaneClient(
            session_id="active-session",
            base_url="http://router/invocations/",
        )
        written_paths = []
        executed_commands = []

        def fake_execute(command, timeout=None):
            """Records the command, then returns or raises the outcome for a run or a cleanup."""
            executed_commands.append(command)
            outcome = cleanup_outcome if command[0] == "rm" else run_outcome
            if isinstance(outcome, Exception):
                raise outcome
            return outcome

        client.write_file = Mock(side_effect=lambda content, path: written_paths.append(path))
        client.execute_command = Mock(side_effect=fake_execute)
        return client, written_paths, executed_commands

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_run_code_removes_the_script_after_it_runs(self, mock_create_session):
        """run_code deletes its script after running it; catches scripts piling up in the workspace."""
        client, written_paths, executed_commands = self._client_with_recorded_commands(mock_create_session, "ok\n", "")

        output = client.run_code("python", "print('ok')")

        self.assertEqual(output, "ok\n")
        self.assertEqual(executed_commands[-1], ["rm", "-f", written_paths[0]])

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_run_code_removes_the_script_when_it_fails(self, mock_create_session):
        """A failing script still raises its own error and is still removed; catches cleanup skipped on errors."""
        script_error = CommandExecutionError(exit_code=1, stderr="boom", command=["python3", "x.py"])
        client, written_paths, executed_commands = self._client_with_recorded_commands(
            mock_create_session, script_error, ""
        )

        with self.assertRaises(CommandExecutionError) as raised:
            client.run_code("python", "raise SystemExit(1)")

        self.assertIs(raised.exception, script_error)
        self.assertEqual(executed_commands[-1], ["rm", "-f", written_paths[0]])

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_run_code_keeps_the_result_when_cleanup_fails(self, mock_create_session):
        """A failed cleanup does not replace the script's output; catches cleanup errors masking results."""
        cleanup_error = requests.ConnectionError("router went away")
        client, _, _ = self._client_with_recorded_commands(mock_create_session, "ok\n", cleanup_error)

        self.assertEqual(client.run_code("bash", "echo ok"), "ok\n")

    @patch('agentcube.clients.code_interpreter_data_plane.create_session')
    def test_run_code_cleanup_uses_a_short_timeout(self, mock_create_session):
        """Cleanup gets its own short timeout; catches a short run_code waiting on the 120s client default."""
        client, _, _ = self._client_with_recorded_commands(mock_create_session, "ok\n", "")
        cleanup_timeouts = []
        run_or_cleanup = client.execute_command.side_effect

        def record_cleanup_timeout(command, timeout=None):
            """Records the timeout passed to the cleanup command, then runs the usual fake."""
            if command[0] == "rm":
                cleanup_timeouts.append(timeout)
            return run_or_cleanup(command, timeout)

        client.execute_command.side_effect = record_cleanup_timeout

        client.run_code("python", "print('ok')", timeout=1)

        self.assertEqual(len(cleanup_timeouts), 1)
        self.assertIsNotNone(cleanup_timeouts[0])
        self.assertLess(cleanup_timeouts[0], client.timeout)


if __name__ == "__main__":
    unittest.main()
