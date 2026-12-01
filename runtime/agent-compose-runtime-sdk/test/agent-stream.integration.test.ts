import fs from "node:fs/promises";
import path from "node:path";
import { describe, expect, it, vi } from "vitest";
import { runtime } from "../src/index.js";
import { captureStdio, withTempDir } from "./helpers.js";

const prefix = "\x1e__AC_AGENT_FRAME__";

async function withRuntime(body: string, run: (root: string) => Promise<void>) {
  await withTempDir(async (root) => {
    const bin = path.join(root, "bin");
    await fs.mkdir(bin);
    await fs.writeFile(path.join(bin, "agent-compose-runtime"), "#!/usr/bin/env node\n" + body, { mode: 0o755 });
    vi.stubEnv("PATH", `${bin}${path.delimiter}${process.env.PATH}`);
    vi.stubEnv("AGENT_COMPOSE_COMMAND_AGENT_EVENTS", "1");
    try { await run(root); } finally { vi.unstubAllEnvs(); }
  });
}

describe("managed SDK agent streaming", () => {
  it("streams large event histories, isolates concurrent calls, and emits one terminal record per call", async () => {
    await withRuntime(`
      if (process.env.AGENT_COMPOSE_RUNTIME_OUTPUT !== 'frames') process.exit(9);
      let seq = 0;
      const emit = (type, fields = {}) => process.stdout.write(JSON.stringify({ v:1, seq:seq++, type, ...fields }) + '\\n');
      emit('started');
      for (let i = 0; i < 260; i++) emit('agent_event', { event: { kind:'text_delta', text:'x'.repeat(4096) } });
      emit('agent_turn_completed', { finalText:'done', stopReason:'stop', provider:'codex' });
      emit('result', { finalText:'done', stopReason:'stop', provider:'codex' });
    `, async (root) => {
      const stdio = captureStdio();
      try {
        const results = await Promise.all([runtime.agent("first", { workspace: root }), runtime.agent("second", { workspace: root })]);
        expect(results.map((r) => r.finalText)).toEqual(["done", "done"]);
        const frames = stdio.stderr.split("\n").filter(Boolean).map((line) => {
          expect(line.startsWith(prefix)).toBe(true);
          return JSON.parse(line.slice(prefix.length));
        });
        const ids = [...new Set(frames.map((f) => f.invocationId))];
        expect(ids).toHaveLength(2);
        for (const id of ids) {
          const call = frames.filter((f) => f.invocationId === id);
          expect(call.map((f) => f.seq)).toEqual(call.map((_, i) => i));
          expect(call.filter((f) => f.type === "agent_turn_completed")).toHaveLength(1);
          expect(call.filter((f) => f.type === "agent_event")).toHaveLength(260);
        }
        expect(stdio.stdout).toBe("");
      } finally { stdio.restore(); }
    });
  });

  it("emits an invocation error when the protocol is malformed", async () => {
    await withRuntime("process.stdout.write('{bad json}\\n');", async (root) => {
      const stdio = captureStdio();
      try {
        await expect(runtime.agent("fail", { workspace: root })).rejects.toThrow();
        expect(stdio.stderr).toContain('"code":"sdk_agent_failed"');
      } finally { stdio.restore(); }
    });
  });

  it("keeps the error frame in sequence when a forwarded event is too large", async () => {
    // The guest line fits, but re-wrapping it with the invocation ID does not.
    await withRuntime(`
      process.stdout.write(JSON.stringify({ v:1, seq:0, type:'started' }) + '\\n');
      const base = JSON.stringify({ v:1, seq:1, type:'agent_event', event:{ kind:'text_delta', text:'' } });
      const text = 'x'.repeat((8 << 20) - 10 - base.length);
      process.stdout.write(JSON.stringify({ v:1, seq:1, type:'agent_event', event:{ kind:'text_delta', text } }) + '\\n');
    `, async (root) => {
      const stdio = captureStdio();
      try {
        await expect(runtime.agent("big", { workspace: root })).rejects.toThrow("exceeds size limit");
        const frames = stdio.stderr.split("\n").filter(Boolean).map((line) => JSON.parse(line.slice(prefix.length)));
        expect(frames.map((frame) => [frame.seq, frame.type])).toEqual([[0, "started"], [1, "error"]]);
      } finally { stdio.restore(); }
    });
  });

  it("keeps a final-answer fallback for older guests", async () => {
    await withRuntime("process.stdout.write('__AGENT_RESULT__' + JSON.stringify({ finalText: 'legacy answer' }) + '\\n');", async (root) => {
      const stdio = captureStdio();
      try {
        await expect(runtime.agent("legacy", { workspace: root })).resolves.toMatchObject({ finalText: "legacy answer" });
        const frames = stdio.stderr.split("\n").filter(Boolean).map((line) => JSON.parse(line.slice(prefix.length)));
        expect(frames.map((frame) => frame.type)).toEqual(["started", "agent_turn_completed"]);
      } finally { stdio.restore(); }
    });
  });

  it("reports timeout as an invocation error instead of completion", async () => {
    await withRuntime("setInterval(() => {}, 1000);", async (root) => {
      const stdio = captureStdio();
      try {
        await expect(runtime.agent("timeout", { workspace: root, timeoutMs: 100 })).rejects.toThrow("timed out");
        const frames = stdio.stderr.split("\n").filter(Boolean).map((line) => JSON.parse(line.slice(prefix.length)));
        expect(frames.map((frame) => frame.type)).toEqual(["started", "error"]);
      } finally { stdio.restore(); }
    });
  });
});
