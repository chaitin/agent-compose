import { createServer } from "node:http";
import { once } from "node:events";
import fs from "node:fs/promises";
import path from "node:path";
import { afterEach, expect, it, vi } from "vitest";
import { CodexRunner } from "../src/runners/codex.js";
import { captureStdio, runnerOptions, withTempSession } from "./helpers.js";

afterEach(() => {
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
});

// Only loopback model traffic and a disposable home are used. This proves
// history continuity, not upstream developer-instruction propagation (#19045).
it.skipIf(!process.env.AGENT_COMPOSE_TEST_CODEX_BINARY)("native Codex retains its thread and model history after a system context edit", async () => {
  await withTempSession(async (root) => {
    const requests: Array<{ input: Array<{ role?: string; content?: Array<{ text?: string }> }> }> = [];
    const server = createServer(async (req, res) => {
      if (!req.url?.endsWith("/responses")) {
        res.writeHead(404).end("{}");
        return;
      }
      const chunks: Buffer[] = [];
      for await (const chunk of req) chunks.push(Buffer.from(chunk));
      requests.push(JSON.parse(Buffer.concat(chunks).toString()));
      const item = {
        id: `msg-${requests.length}`, type: "message", role: "assistant", status: "completed",
        content: [{ type: "output_text", text: "saved assistant reply", annotations: [] }],
      };
      const response = {
        id: `response-${requests.length}`, object: "response", status: "completed", output: [item],
        usage: { input_tokens: 20, output_tokens: 5, total_tokens: 25, input_tokens_details: { cached_tokens: 0 } },
      };
      res.setHeader("Content-Type", "text/event-stream");
      for (const event of [
        { type: "response.created", response: { ...response, status: "in_progress", output: [] } },
        { type: "response.output_item.added", output_index: 0, item: { ...item, status: "in_progress", content: [] } },
        { type: "response.output_text.delta", item_id: item.id, output_index: 0, content_index: 0, delta: "saved assistant reply" },
        { type: "response.output_item.done", output_index: 0, item },
        { type: "response.completed", response },
      ]) res.write(`event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`);
      res.end();
    });
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address() as { port: number };
    const codexHome = path.join(root, "codex-home");
    const abortController = new AbortController();
    const deadline = setTimeout(() => abortController.abort(), 45000);
    const stdio = captureStdio();
    try {
      for (const directory of ["codex-home", "workspace", "home", "runtime", "state"]) {
        await fs.mkdir(path.join(root, directory), { recursive: true });
      }
      await fs.writeFile(path.join(codexHome, "config.toml"), `
model_provider = "fixture"
model = "fixture-model"
check_for_update_on_startup = false
[features]
plugins = false
plugin_hooks = false
remote_plugin = false
plugin_sharing = false
[model_providers.fixture]
name = "fixture"
base_url = "http://127.0.0.1:${address.port}"
env_key = "AC_PROMPT_TEST_API_KEY"
wire_api = "responses"
request_max_retries = 0
`);
      vi.stubEnv("CODEX_BIN", process.env.AGENT_COMPOSE_TEST_CODEX_BINARY);
      vi.stubEnv("CODEX_HOME", codexHome);
      vi.stubEnv("HOME", path.join(root, "home"));
      vi.stubEnv("AC_PROMPT_TEST_API_KEY", "fixture-only");
      const first = await new CodexRunner({ ...runnerOptions(root, "original persona"), abortController }).runPrompt("saved user history");
      const second = await new CodexRunner({ ...runnerOptions(root, "updated persona"), abortController }).runPrompt("continue conversation");
      expect(second.threadId).toBe(first.threadId);
      expect(requests).toHaveLength(2);
      const messages = requests[1].input.map((item) => ({ role: item.role, text: item.content?.map((part) => part.text || "").join("\n") }));
      expect(messages).toEqual(expect.arrayContaining([
        { role: "user", text: "saved user history" },
        { role: "assistant", text: "saved assistant reply" },
        { role: "user", text: "continue conversation" },
      ]));
      expect(stdio.stderr).not.toContain("started a new");
    } finally {
      clearTimeout(deadline);
      stdio.restore();
      server.closeAllConnections();
      await new Promise<void>((resolve, reject) => server.close((error) => error ? reject(error) : resolve()));
    }
  });
}, 60000);
