# Copyright The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.

"""A failed call must not leave a sandbox whose session_id the caller never received."""

import asyncio
import os
import unittest
from unittest.mock import patch

from agentcube.exceptions import CommandExecutionError, SessionNotFoundError
from mcp import Client

from agentcube_code_interpreter_mcp import server


class _FakeClient:
    live: set[str] = set()
    created = 0
    error: Exception | None = None
    stop_error: Exception | None = None

    def __init__(self, session_id=None, **_kwargs):
        if session_id is None:
            _FakeClient.created += 1
            session_id = f"new-{_FakeClient.created}"
            self.live.add(session_id)
        self.session_id = session_id

    def execute_command(self, _command, timeout=None):
        del timeout
        if self.session_id not in self.live or isinstance(self.error, SessionNotFoundError):
            # The SDK client forgets a session that Router reports as missing.
            missing, self.session_id = self.session_id, None
            raise SessionNotFoundError(missing)
        if self.error:
            raise self.error
        return "ok"

    def stop(self):
        if self.stop_error:
            raise self.stop_error
        self.live.discard(self.session_id)
        self.session_id = None


class TestSessionCleanup(unittest.TestCase):
    def setUp(self):
        self._reset()
        self.addCleanup(self._reset)

    def _reset(self):
        _FakeClient.live = set()
        _FakeClient.created = 0
        _FakeClient.error = None
        _FakeClient.stop_error = None
        server._SESSIONS.clear()

    def _call(self, error=None, **arguments):
        _FakeClient.error = error

        async def call():
            env = {"ROUTER_URL": "http://router.test", "WORKLOAD_MANAGER_URL": "http://manager.test"}
            with patch.dict(os.environ, env), patch.object(server, "_import_client", return_value=_FakeClient):
                async with Client(server.create_mcp_server()) as client:
                    return await client.call_tool("execute_command", {"command": "true", **arguments})

        return asyncio.run(call())

    def test_failed_first_call_stops_new_sandbox(self):
        for error in (CommandExecutionError(7, "failed"), RuntimeError("router unavailable")):
            for session_reuse in (True, False):
                with self.subTest(error=error, session_reuse=session_reuse):
                    self._reset()
                    self.assertTrue(self._call(error, session_reuse=session_reuse).is_error)
                    self.assertEqual(_FakeClient.live, set())
                    self.assertEqual(server._SESSIONS, {})

    def test_failed_cleanup_is_logged_and_keeps_tool_error(self):
        _FakeClient.stop_error = RuntimeError("stop failed")
        with self.assertLogs(server.logger, "WARNING") as logs:
            result = self._call(CommandExecutionError(7, "tool failed"), session_reuse=True)
        self.assertTrue(result.is_error)
        self.assertIn("tool failed", result.content[0].text)
        self.assertNotIn("stop failed", result.content[0].text)
        self.assertIn("new-1", logs.output[0])
        self.assertIn("stop failed", logs.output[0])

    def test_failed_first_call_drops_session_lost_by_router(self):
        self.assertTrue(self._call(SessionNotFoundError("gone"), session_reuse=True).is_error)
        self.assertEqual(server._SESSIONS, {})

    def test_failed_retry_after_recovery_stops_new_sandbox(self):
        result = self._call(CommandExecutionError(7, "failed"), session_id="expired", session_reuse=True)
        self.assertTrue(result.is_error)
        self.assertEqual(_FakeClient.created, 1)
        self.assertEqual(_FakeClient.live, set())
        self.assertEqual(server._SESSIONS, {})

    def test_successful_first_call_keeps_sandbox(self):
        self.assertFalse(self._call(session_reuse=True).is_error)
        self.assertEqual(_FakeClient.live, {"new-1"})
        self.assertEqual(set(server._SESSIONS), {"new-1"})

    def test_failed_later_call_keeps_sandbox_known_to_caller(self):
        self._call(session_reuse=True)
        result = self._call(CommandExecutionError(7, "failed"), session_id="new-1", session_reuse=True)
        self.assertTrue(result.is_error)
        self.assertEqual(_FakeClient.live, {"new-1"})
        self.assertEqual(set(server._SESSIONS), {"new-1"})


if __name__ == "__main__":
    unittest.main()
