import fs from "node:fs/promises";
import path from "node:path";
import process from "node:process";
import { PassThrough, Readable, Writable } from "node:stream";
import { describe, expect, it } from "vitest";
import { EntrypointFailedError, runEntrypointCommand, runEntrypointTurn, type EntrypointProcessOptions } from "../src/entrypoint.js";
import { decodeFrame, type StreamFrame } from "../src/frame.js";
import { runStreamCommand } from "../src/stream.js";
import { withTempSession } from "./helpers.js";

class MemoryWritable extends Writable {
  text = "";

  override _write(chunk: Buffer | string, _encoding: BufferEncoding, callback: (error?: Error | null) => void): void {
    this.text += chunk.toString();
    callback();
  }
}

/** A command that runs this script with node, writing control records on fd 3. */
function nodeCommand(script: string): string[] {
  return [process.execPath, "-e", `const fs=require("node:fs");const control=(r)=>fs.writeSync(3,JSON.stringify(r)+"\\n");${script}`];
}

function processOptions(root: string, command: string[], emitted: StreamFrame[], extra: Partial<EntrypointProcessOptions> = {}): EntrypointProcessOptions {
  let seq = 0;
  return {
    command,
    stateRoot: path.join(root, "state"),
    workspace: root,
    home: root,
    context: { runId: "run:1", agentName: "router", source: "manual", effectiveConfig: { provider: "codex" } },
    emit: (type, fields = {}) => emitted.push({ ...fields, v: 1, seq: seq++, type }),
    stderr: new MemoryWritable(),
    ...extra,
  };
}

function eventsOf(frames: StreamFrame[]): Array<Record<string, unknown>> {
  return frames.filter((frame) => frame.type === "agent_event").map((frame) => frame.event as Record<string, unknown>);
}

describe("runEntrypointTurn", () => {
  it("delivers the reply once and progress only as activity", async () => {
    await withTempSession(async (root) => {
      const emitted: StreamFrame[] = [];
      const result = await runEntrypointTurn(processOptions(root, nodeCommand(`
        const input=JSON.parse(fs.readFileSync(process.env.AGENT_COMPOSE_TURN_INPUT,"utf8"));
        control({type:"progress",phase:"route",message:"routing"});
        process.stdout.write("debug output that must not become the answer\\n");
        control({type:"reply",text:"answer to "+input.prompt+" with "+input.files.length+" file"});
      `), emitted), { index: 0, prompt: "hello", files: [{ name: "a.txt", path: "/workspace/a.txt" }] });

      expect(result).toEqual({ finalText: "answer to hello with 1 file", stopReason: "completed" });
      const events = eventsOf(emitted);
      expect(events).toEqual([
        { kind: "tool_call", id: "entrypoint-progress-1", name: "progress", toolKind: "other", status: "completed", input: { phase: "route", message: "routing" } },
        { kind: "text_delta", text: "answer to hello with 1 file" },
      ]);
    });
  });

  it("writes a per-turn input file with the run context", async () => {
    await withTempSession(async (root) => {
      await runEntrypointTurn(processOptions(root, nodeCommand(`control({type:"reply",text:"ok"});`), []), { index: 2, prompt: "p", files: [] });
      const input = JSON.parse(await fs.readFile(path.join(root, "state", "runs", "run_1", "turns", "turn-2", "input.json"), "utf8"));
      expect(input).toMatchObject({ version: 1, runId: "run:1", agentName: "router", source: "manual", turnIndex: 2, prompt: "p", files: [], outputSchema: null });
    });
  });

  it("falls back to stdout when the command sends no reply", async () => {
    await withTempSession(async (root) => {
      const emitted: StreamFrame[] = [];
      const result = await runEntrypointTurn(processOptions(root, nodeCommand(`process.stdout.write("  plain answer\\n");`), emitted), { index: 0, prompt: "", files: [] });
      expect(result.finalText).toBe("plain answer");
      expect(eventsOf(emitted)).toEqual([{ kind: "text_delta", text: "plain answer" }]);
    });
  });

  it("fails without emitting any answer when the command exits non-zero", async () => {
    await withTempSession(async (root) => {
      const emitted: StreamFrame[] = [];
      const run = runEntrypointTurn(processOptions(root, nodeCommand(`control({type:"reply",text:"partial"});process.exit(3);`), emitted), { index: 0, prompt: "", files: [] });
      await expect(run).rejects.toBeInstanceOf(EntrypointFailedError);
      await expect(run).rejects.toThrow("exited with code 3");
      expect(eventsOf(emitted)).toEqual([]);
    });
  });

  it("fails when the command cannot start", async () => {
    await withTempSession(async (root) => {
      await expect(runEntrypointTurn(processOptions(root, [path.join(root, "missing")], []), { index: 0, prompt: "", files: [] }))
        .rejects.toThrow("could not start");
    });
  });

  it("requires a json reply when the run requests an output schema", async () => {
    await withTempSession(async (root) => {
      const schema = { $schema: "https://json-schema.org/draft/2020-12/schema", type: "object", required: ["ok"], properties: { ok: { type: "boolean" } } };
      const textOnly = processOptions(root, nodeCommand(`control({type:"reply",text:"prose"});`), []);
      textOnly.context = { ...textOnly.context, outputSchema: schema };
      await expect(runEntrypointTurn(textOnly, { index: 0, prompt: "", files: [] })).rejects.toThrow("must reply with json");

      const structured = processOptions(root, nodeCommand(`control({type:"reply",text:"prose",json:{ok:true}});`), []);
      structured.context = { ...structured.context, outputSchema: schema };
      expect(await runEntrypointTurn(structured, { index: 1, prompt: "", files: [] })).toMatchObject({ finalText: "prose", result: { ok: true } });
      const invalid = processOptions(root, nodeCommand(`control({type:"reply",text:"ok",json:{ok:1}});`), []);
      invalid.context.outputSchema = schema;
      await expect(runEntrypointTurn(invalid, { index: 2, prompt: "", files: [] })).rejects.toThrow("does not match");
    });
  });

  it("keeps the runtime's own wire-format selection out of the command environment", async () => {
    await withTempSession(async (root) => {
      const saved = { output: process.env.AGENT_COMPOSE_RUNTIME_OUTPUT, events: process.env.AGENT_COMPOSE_COMMAND_AGENT_EVENTS };
      process.env.AGENT_COMPOSE_RUNTIME_OUTPUT = "frames";
      process.env.AGENT_COMPOSE_COMMAND_AGENT_EVENTS = "1";
      try {
        const result = await runEntrypointTurn(processOptions(root, nodeCommand(
          `control({type:"reply",text:String(process.env.AGENT_COMPOSE_RUNTIME_OUTPUT)+"/"+String(process.env.AGENT_COMPOSE_COMMAND_AGENT_EVENTS)+"/"+process.env.AGENT_COMPOSE_ENTRYPOINT_CONTROL_FD});`,
        ), []), { index: 0, prompt: "", files: [] });
        expect(result.finalText).toBe("undefined/undefined/3");
      } finally {
        restoreEnv("AGENT_COMPOSE_RUNTIME_OUTPUT", saved.output);
        restoreEnv("AGENT_COMPOSE_COMMAND_AGENT_EVENTS", saved.events);
      }
    });
  });

  it.each([
    ["malformed", 'fs.writeSync(3,"not json\\n");'],
    ["invalid reply", 'control({type:"reply",text:123});'],
    ["oversized reply", 'control({type:"reply",text:"x".repeat(1100000)});'],
    ["oversized stdout", 'process.stdout.write("x".repeat(1100000));'],
  ])("does not use diagnostics as the answer after %s", async (_, script) => {
    await withTempSession(async (root) => {
      const emitted: StreamFrame[] = [];
      const options = processOptions(root, nodeCommand('console.log("diagnostics");' + script), emitted);
      await expect(runEntrypointTurn(options, { index: 0, prompt: "", files: [] })).rejects.toBeInstanceOf(EntrypointFailedError);
      expect(eventsOf(emitted)).toEqual([]);
    });
  });

  it("reports cancellation without an answer", async () => {
    await withTempSession(async (root) => {
      const controller = new AbortController();
      const emitted: StreamFrame[] = [];
      const run = runEntrypointTurn(
        processOptions(root, nodeCommand(`control({type:"progress",message:"started"});setTimeout(()=>{},60000);`), emitted, { signal: controller.signal }),
        { index: 0, prompt: "", files: [] },
      );
      await waitFor(() => eventsOf(emitted).length > 0);
      controller.abort();
      expect(await run).toEqual({ finalText: "", stopReason: "cancelled" });
      expect(eventsOf(emitted).some((event) => event.kind === "text_delta")).toBe(false);
    });
  });
});

describe("runEntrypointCommand", () => {
  it("writes the prompt-compatible frame sequence", async () => {
    await withTempSession(async (root) => {
      const requestFile = path.join(root, "request.json");
      await fs.writeFile(requestFile, JSON.stringify({ context: { runId: "r", effectiveConfig: { provider: "claude" } }, prompt: "hi", files: [] }));
      const lines: string[] = [];
      await runEntrypointCommand(
        { requestFile, command: nodeCommand(`control({type:"reply",text:"done",json:{report:1}});`), stateRoot: path.join(root, "state"), workspace: root, home: root },
        (line) => lines.push(line),
        new MemoryWritable(),
      );
      const frames = lines.map((line) => decodeFrame(line.trim()));
      expect(frames.map((frame) => frame.type)).toEqual(["started", "agent_event", "agent_turn_completed", "result"]);
      expect(frames[0]).toMatchObject({ provider: "claude", mode: "entrypoint" });
      expect(frames[2]).toMatchObject({ finalText: "done", finalTextSource: "provider_message", stopReason: "completed" });
      expect(frames[3]).toMatchObject({ provider: "claude", finalText: "done", result: { report: 1 }, stopReason: "completed" });
    });
  });

  it("ends with an error frame when the command fails", async () => {
    await withTempSession(async (root) => {
      const requestFile = path.join(root, "request.json");
      await fs.writeFile(requestFile, JSON.stringify({ prompt: "" }));
      const lines: string[] = [];
      await expect(runEntrypointCommand(
        { requestFile, command: nodeCommand(`process.exit(2);`), stateRoot: path.join(root, "state"), workspace: root, home: root },
        (line) => lines.push(line),
        new MemoryWritable(),
      )).rejects.toThrow("exited with code 2");
      const frames = lines.map((line) => decodeFrame(line.trim()));
      expect(frames.map((frame) => frame.type)).toEqual(["started", "error"]);
      expect(frames[1]).toMatchObject({ code: "entrypoint_failed" });
    });
  });
});

describe("stream entrypoint mode", () => {
  it("interrupts a running command without publishing a success or starting another turn", async () => {
    await withTempSession(async (root) => {
      const stdin = new PassThrough();
      const stdout = new MemoryWritable();
      const command = nodeCommand(`process.on("SIGTERM",()=>{});control({type:"progress",phase:"ready",detail:{pid:process.pid}});setTimeout(()=>console.log("late"),10000);`);
      const run = runStreamCommand({ stdin, stdout, stderr: new MemoryWritable() });
      stdin.write(frame({ seq: 0, type: "start", mode: "entrypoint", command, stateRoot: root, workspace: root }));
      stdin.write(frame({ seq: 1, type: "human_message", message: "start" }));
      await waitFor(() => stdout.text.includes('"ready"'));
      stdin.write(frame({ seq: 2, type: "human_message", message: "queued" }));
      stdin.end(frame({ seq: 3, type: "cancel" }));
      await run;
      const frames = stdout.text.trim().split("\n").map(decodeFrame);
      expect(frames.map((f) => f.type)).toEqual(["started", "agent_event", "result"]);
      expect(frames.at(-1)).toMatchObject({ stopReason: "cancelled", finalText: "" });
      const { pid } = (frames[1].event as {input: {detail: {pid: number}}}).input.detail;
      expect(() => process.kill(pid, 0)).toThrow();
    });
  });

  it("runs the command once per human message within one run", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      const command = nodeCommand(`
        const input=JSON.parse(fs.readFileSync(process.env.AGENT_COMPOSE_TURN_INPUT,"utf8"));
        control({type:"reply",text:"turn "+input.turnIndex+": "+input.prompt+" ("+input.files.map(f=>f.name).join(",")+")"});
      `);
      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", mode: "entrypoint", command, context: { runId: "s", effectiveConfig: { provider: "codex" } }, stateRoot: path.join(root, "state"), workspace: root, home: root }),
          frame({ seq: 1, type: "human_message", message: "first", files: [{ name: "a.txt", path: "/workspace/a.txt" }] }),
          frame({ seq: 2, type: "human_message", message: "second" }),
          frame({ seq: 3, type: "eof" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });
      const frames = stdout.text.trim().split("\n").map((line) => decodeFrame(line));
      expect(frames.filter((f) => f.type === "started")).toHaveLength(1);
      expect(frames.filter((f) => f.type === "agent_turn_completed").map((f) => f.finalText)).toEqual(["turn 0: first (a.txt)", "turn 1: second ()"]);
      expect(frames.at(-1)).toMatchObject({ type: "result", stopReason: "eof", finalText: "turn 1: second ()" });
    });
  });

  it("refuses an entrypoint start without a command instead of starting a provider session", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", mode: "entrypoint", provider: "codex", stateRoot: path.join(root, "state"), workspace: root, home: root }),
          frame({ seq: 1, type: "human_message", message: "must not run" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });
      const frames = stdout.text.trim().split("\n").map((line) => decodeFrame(line));
      expect(frames.map((f) => f.type)).toEqual(["error"]);
      expect(frames[0].message).toContain("requires a non-empty command");
    });
  });

  it("ends the stream when a turn's command fails", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", mode: "entrypoint", command: nodeCommand("process.exit(4);"), stateRoot: path.join(root, "state"), workspace: root, home: root }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "human_message", message: "must not run" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });
      const frames = stdout.text.trim().split("\n").map((line) => decodeFrame(line));
      expect(frames.map((f) => f.type)).toEqual(["started", "error"]);
      expect(frames[1]).toMatchObject({ code: "entrypoint_failed", inputSeq: 1 });
    });
  });
});

function frame(value: Record<string, unknown>): string {
  return `${JSON.stringify({ v: 1, ...value })}\n`;
}

function restoreEnv(name: string, value: string | undefined): void {
  if (value === undefined) {
    delete process.env[name];
  } else {
    process.env[name] = value;
  }
}

async function waitFor(predicate: () => boolean): Promise<void> {
  for (let attempt = 0; attempt < 200 && !predicate(); attempt++) {
    await new Promise((resolve) => setTimeout(resolve, 10));
  }
  if (!predicate()) {
    throw new Error("condition was not met");
  }
}
