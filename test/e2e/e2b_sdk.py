#!/usr/bin/env python3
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

# /// script
# requires-python = ">=3.10"
# dependencies = ["e2b==2.68.1", "e2b-code-interpreter==2.11.16", "httpx>=0.27"]
# ///

"""Run against a local AgentCube Router with uv run test/e2e/e2b_sdk.py."""

import os
import time
import unittest
from uuid import uuid4

import httpx
from e2b import SandboxNotFoundException, SandboxQuery
from e2b_code_interpreter import Sandbox

# Use only the local port-forward. The SDK normally uses HTTPS for wildcard hosts.
PORT = int(os.getenv("ROUTER_LOCAL_PORT", "8081"))
API = f"http://127.0.0.1:{PORT}"
TEMPLATE = "e2b-code-interpreter"
OPTIONS = dict(api_url=API, domain=f"ac.localhost:{PORT}", api_key="e2b_local", http_version="1.1")


def connect(sandbox, port):
    return Sandbox.connect(sandbox.sandbox_id, sandbox_url=f"http://{sandbox.get_host(port)}", **OPTIONS)


class TestE2B(unittest.TestCase):
    def setUp(self):
        self.metadata = {"run": uuid4().hex, "agentcube.io/idle-timeout": "120"}

    def create(self):
        return Sandbox.create(
            template=TEMPLATE,
            timeout=300,
            envs={"RUN_ID": self.metadata["run"]},
            metadata=self.metadata,
            request_timeout=90,
            **OPTIONS,
        )

    def test_lifecycle(self):
        with self.create() as sandbox:
            info = sandbox.get_info()
            self.assertEqual(info.sandbox_id, sandbox.sandbox_id)
            self.assertEqual(info.template_id, TEMPLATE)
            self.assertEqual(info.metadata, self.metadata)
            self.assertAlmostEqual((info.end_at - info.started_at).total_seconds(), 300, delta=5)

            sandbox.set_timeout(180)
            remaining = sandbox.get_info().end_at.timestamp() - time.time()
            self.assertAlmostEqual(remaining, 180, delta=5)
        with self.assertRaises(SandboxNotFoundException):
            sandbox.get_info()

    def test_reconnect(self):
        self.metadata["agentcube.io/idle-timeout"] = "20"
        # Create the control last. Its removal proves GC ran past both original idle deadlines.
        with self.create() as active, self.create() as idle:
            expiry = active.get_info().end_at
            deadline = time.monotonic() + 60
            while time.monotonic() < deadline:
                time.sleep(4)
                Sandbox.connect(active.sandbox_id, timeout=30, **OPTIONS)
                try:
                    idle.get_info()
                except SandboxNotFoundException:
                    break
            else:
                self.fail("Idle sandbox was not collected")
            self.assertEqual(active.get_info().end_at, expiry)

    def test_list(self):
        with self.create() as first, self.create() as second:
            pages = Sandbox.list(query=SandboxQuery(metadata=self.metadata), limit=1, **OPTIONS)
            page = pages.next_items()
            self.assertEqual(len(page), 1)
            self.assertTrue(pages.has_next)
            items = page + pages.next_items()
            self.assertCountEqual([s.sandbox_id for s in items], [first.sandbox_id, second.sandbox_id])
            self.assertFalse(pages.has_next)
            empty = Sandbox.list(query=SandboxQuery(metadata={"run": uuid4().hex}), **OPTIONS)
            self.assertEqual(empty.next_items(), [])

    def test_runtime(self):
        with self.create() as sandbox:
            envd = connect(sandbox, 49983)
            output = []
            envd.commands.run('printf "%s" "$RUN_ID"', on_stdout=output.append)
            self.assertEqual("".join(output), self.metadata["run"])
            path = "/tmp/e2b-test.txt"
            envd.files.write(path, "hello")
            self.assertEqual(envd.files.read(path), "hello")

            # envd /init can finish while Jupyter is still starting. Never retry user code.
            url = f"http://{sandbox.get_host(49999)}"
            deadline = time.monotonic() + 60
            with httpx.Client(base_url=url) as client:
                while True:
                    response = client.get("/health")
                    if response.status_code not in (502, 503, 504) or time.monotonic() >= deadline:
                        response.raise_for_status()
                        break
                    time.sleep(0.5)

            interpreter = connect(sandbox, 49999)
            result = interpreter.run_code(f"message = open('{path}').read()")
            self.assertIsNone(result.error)
            result = interpreter.run_code("print(message.upper())")
            self.assertIsNone(result.error)
            self.assertEqual("".join(result.logs.stdout).strip(), "HELLO")

    def test_create_rejections(self):
        for fields, status in [
            ({"metadata": {"agentcube.io/idle-timeout": "invalid"}}, 400),
            ({"allow_internet_access": False}, 501),
            ({"autoPause": True}, 501),
            ({"volumeMounts": [{"name": "data", "path": "/data"}]}, 501),
        ]:
            with self.subTest(fields=fields):
                response = httpx.post(f"{API}/v2/sandboxes", json={"templateID": TEMPLATE, **fields}, timeout=90)
                if response.is_success:
                    self.addCleanup(Sandbox.kill, response.json()["sandboxID"], **OPTIONS)
                self.assertEqual(response.status_code, status)


if __name__ == "__main__":
    unittest.main()
