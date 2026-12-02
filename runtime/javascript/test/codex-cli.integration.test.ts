import fs from "node:fs/promises";
import path from "node:path";
import { Readable, Writable } from "node:stream";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createProgram } from "../src/cli.js";
import { AGENT_OUTPUT_ENV, RESULT_PREFIX } from "../src/constants.js";
import { CodexRunner } from "../src/runners/codex.js";
import { runStreamCommand } from "../src/stream.js";
import { encodeFrame } from "../src/frame.js";
import { captureStdio, runnerOptions, withTempSession } from "./helpers.js";

afterEach(() => {
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
});

describe("Codex CLI integration", () => {
  it.each([
    { format: "legacy", window: "128000" },
    { format: "legacy", window: "0" },
    { format: "frames", window: "128000" },
  ])("surfaces MCP tool calls through the real Codex SDK using $format output and context window $window", async ({ format, window }) => {
    await withTempSession(async (root) => {
      const binDir = path.join(root, "bin");
      const fakeCodex = path.join(binDir, "codex");
      const messageFile = path.join(root, "message.txt");
      const argsFile = path.join(root, "argv.json");
      await fs.mkdir(binDir, { recursive: true });
      await fs.mkdir(path.join(root, "workspace"), { recursive: true });
      await fs.writeFile(messageFile, "run lookup", "utf8");
      await fs.writeFile(fakeCodex, `#!/usr/bin/env node
require("node:fs").writeFileSync(${JSON.stringify(argsFile)}, JSON.stringify(process.argv.slice(2)));
process.stdin.resume();
if (process.env.AGENT_COMPOSE_RUNTIME_OUTPUT) {
  process.stderr.write("runtime protocol selection leaked into provider");
  process.exit(1);
}
process.stdout.write(JSON.stringify({ type: "thread.started", thread_id: "codex-cli-thread" }) + "\\n");
process.stdout.write(JSON.stringify({
  type: "item.completed",
  item: {
    id: "tool-1",
    type: "mcp_tool_call",
    server: "srv",
    tool: "lookup",
    arguments: { query: "docs" },
    status: "completed",
    result: {
      content: [{ type: "text", text: "lookup result" }],
      structured_content: { ok: true }
    }
  }
}) + "\\n");
process.stdout.write(JSON.stringify({
  type: "item.completed",
  item: { id: "answer", type: "agent_message", text: "done" }
}) + "\\n");
`, "utf8");
      await fs.chmod(fakeCodex, 0o755);
      vi.stubEnv("CODEX_BIN", fakeCodex);
      vi.stubEnv("AGENT_COMPOSE_CODEX_CONTEXT_WINDOW", window);
      vi.stubEnv(AGENT_OUTPUT_ENV, format === "frames" ? "frames" : "");

      const stdio = captureStdio();
      try {
        await createProgram({ exitOverride: true }).parseAsync([
          "node",
          "cli",
          "prompt",
          "--provider",
          "codex",
          "--message-file",
          messageFile,
          "--state-root",
          path.join(root, "state"),
          "--workspace",
          path.join(root, "workspace"),
          "--home",
          path.join(root, "home"),
        ]);
      } finally {
        stdio.restore();
      }

      const args = JSON.parse(await fs.readFile(argsFile, "utf8"));
      expect(args.includes("model_context_window=128000")).toBe(window !== "0");
      expect(args.includes("model_auto_compact_token_limit=96000")).toBe(window !== "0");
      if (window === "0") {
        expect(args.some((arg: string) => /^model_(context_window|auto_compact_token_limit)=/.test(arg))).toBe(false);
      }
      if (format === "frames") {
        const frames = stdio.stdout.trim().split("\n").map((line) => JSON.parse(line));
        expect(frames.every((frame, seq) => frame.v === 1 && frame.seq === seq)).toBe(true);
        expect(frames[0]).toMatchObject({ type: "started" });
        expect(frames.filter((frame) => frame.type === "agent_event").map((frame) => frame.event.kind))
          .toEqual(expect.arrayContaining(["tool_call", "tool_result", "text_delta"]));
        expect(frames.at(-1)).toMatchObject({ type: "result", threadId: "codex-cli-thread", finalText: "done" });
        expect(stdio.stdout).not.toContain(RESULT_PREFIX);
        expect(stdio.stderr).not.toContain("lookup result");
      } else {
        expect(stdio.stderr).toContain("[mcp:srv/lookup]");
        expect(stdio.stderr).toContain('"query": "docs"');
        expect(stdio.stderr).toContain("lookup result");
        expect(stdio.stderr).toContain("done");
        expect(stdio.stderr).not.toContain("[tool:srv/lookup]");
        expect(stdio.stdout).toContain(`${RESULT_PREFIX}{`);
        expect(stdio.stdout).toContain('"threadId":"codex-cli-thread"');
        expect(stdio.stdout).toContain('"finalText":"done"');
      }
    });
  });

  it.each([
    { mode: "prompt", context: "updated persona" },
    { mode: "prompt", context: "" },
    { mode: "stream", context: "updated persona" },
    { mode: "stream", context: "" },
  ])("keeps the thread and forwards the current context through the real SDK for $mode ($context)", async ({ mode, context }) => {
    await withTempSession(async (root) => {
      const executable = path.join(root, "codex");
      const argsFile = path.join(root, "argv.json");
      const threadID = "01900000-0000-7000-8000-000000000001";
      const providerDir = path.join(root, "state", "agents", "providers");
      await fs.mkdir(providerDir, { recursive: true });
      await fs.mkdir(path.join(root, "workspace"));
      await fs.writeFile(path.join(providerDir, "codex.json"), JSON.stringify({
        provider: "codex", threadId: threadID, systemContextHash: "old-context", systemContextHashVersion: 1,
      }));
      await fs.writeFile(executable, `#!/usr/bin/env node
const fs = require("node:fs");
let prompt = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", chunk => { prompt += chunk; });
process.stdin.on("end", () => {
  fs.writeFileSync(${JSON.stringify(argsFile)}, JSON.stringify({ args: process.argv.slice(2), prompt }));
  for (const event of [
    { type: "thread.started", thread_id: ${JSON.stringify(threadID)} },
    { type: "item.completed", item: { id: "answer", type: "agent_message", text: "continued" } },
    { type: "turn.completed", usage: { input_tokens: 1, output_tokens: 1 } }
  ]) process.stdout.write(JSON.stringify(event) + "\\n");
});
`, { mode: 0o755 });
      vi.stubEnv("CODEX_BIN", executable);
      const stdio = captureStdio();
      try {
        if (mode === "prompt") {
          const result = await new CodexRunner(runnerOptions(root, context)).runPrompt("continue history");
          expect(result.threadId).toBe(threadID);
        } else {
          const promptDir = path.join(root, "state", "agents", "system-prompts");
          await fs.mkdir(promptDir, { recursive: true });
          await fs.writeFile(path.join(promptDir, "system-prompt.txt"), context);
          await runStreamCommand({
            stdin: Readable.from([
              encodeFrame({ v: 1, seq: 0, type: "start", provider: "codex", stateRoot: path.join(root, "state"), workspace: path.join(root, "workspace"), home: path.join(root, "home") }),
              encodeFrame({ v: 1, seq: 1, type: "human_message", message: "continue history" }),
              encodeFrame({ v: 1, seq: 2, type: "eof" }),
            ]),
            stdout: new Writable({ write(_chunk, _encoding, callback) { callback(); } }),
          });
        }
      } finally {
        stdio.restore();
      }
      const invocation = JSON.parse(await fs.readFile(argsFile, "utf8"));
      expect(invocation.args).toEqual(expect.arrayContaining(["resume", threadID]));
      const configured = mode === "stream" && context ? `## Agent Identity\n\n${context}` : context;
      expect(invocation.args).toContain(`developer_instructions=${JSON.stringify(configured)}`);
      expect(invocation.prompt).toBe("continue history");
      expect(JSON.parse(await fs.readFile(path.join(providerDir, "codex.json"), "utf8")).threadId).toBe(threadID);
    });
  });
});
