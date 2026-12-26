// Copyright The Volcano Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import test from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import { Sandbox } from "@e2b/code-interpreter";

const port = process.env.ROUTER_LOCAL_PORT || "8081";
const options = {
  apiKey: "e2b_local",
  apiUrl: `http://127.0.0.1:${port}`,
  domain: `ac.localhost:${port}`,
  requestTimeoutMs: 90_000,
};

test("E2B JavaScript SDK lifecycle and runtime", async (t) => {
  const run = randomUUID();
  const sandbox = await Sandbox.create("e2b-code-interpreter", {
    ...options,
    metadata: { run },
    envs: { RUN_ID: run },
  });
  t.after(() => sandbox.kill());

  const id = sandbox.sandboxId;
  assert.equal((await sandbox.getInfo()).metadata.run, run);
  const page = Sandbox.list({ ...options, query: { metadata: { run } } });
  assert.deepEqual((await page.nextItems()).map((s) => s.sandboxId), [id]);
  await sandbox.setTimeout(180_000);

  const envd = await Sandbox.connect(id, {
    ...options,
    sandboxUrl: `http://${sandbox.getHost(49983)}`,
  });
  const command = await envd.commands.run('printf "%s" "$RUN_ID"');
  assert.equal(command.stdout, run);
  const path = "/tmp/e2b-js.txt";
  await envd.files.write(path, "hello");
  assert.equal(await envd.files.read(path), "hello");

  // Wait for Jupyter on cold starts without retrying user code.
  const sandboxUrl = `http://${sandbox.getHost(49999)}`;
  const signal = AbortSignal.timeout(60_000);
  while (true) {
    const response = await fetch(`${sandboxUrl}/health`, { signal });
    await response.body?.cancel();
    if (![502, 503, 504].includes(response.status)) {
      assert.ok(response.ok, `Interpreter health returned ${response.status}`);
      break;
    }
    await sleep(500);
  }
  const interpreter = await Sandbox.connect(id, { ...options, sandboxUrl });
  const init = await interpreter.runCode(`message = open("${path}").read()`);
  assert.ok(!init.error, init.error?.traceback);
  const result = await interpreter.runCode("print(message.upper())");
  assert.ok(!result.error, result.error?.traceback);
  assert.equal(result.logs.stdout.join("").trim(), "HELLO");
});
