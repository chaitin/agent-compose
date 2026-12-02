import fs from "node:fs/promises";
import path from "node:path";
import { Readable, Writable } from "node:stream";
import { afterEach, describe, expect, it, vi } from "vitest";
import { CODEX_SYSTEM_CONTEXT_HASH_VERSION, hashSystemContext } from "../src/codex-thread-state.js";
import { decodeBinary, decodeFrame, encodeBinary, encodeFrame, FRAME_VERSION, type StreamFrame } from "../src/frame.js";
import { OpenCodeRunner } from "../src/runners/opencode.js";
import { PiRunner } from "../src/runners/pi.js";
import { runStreamCommand } from "../src/stream.js";
import { withTempSession } from "./helpers.js";

const runInputs: string[] = [];
let codexEventFactory: ((turn: number) => Array<Record<string, unknown>>) | undefined;
const thread = {
  id: "thread-1",
  async runStreamed(input: string) {
    runInputs.push(input);
    return {
      events: asyncGenerator(codexEventFactory?.(runInputs.length) || [
        { type: "thread.started", thread_id: "thread-1" },
        { type: "item.completed", item: { id: `msg-${runInputs.length}`, type: "agent_message", text: `answer ${runInputs.length}` } },
      ]),
    };
  },
};

const startThread = vi.fn(() => thread);
const resumeThread = vi.fn((id: string) => ({ ...thread, id }));
const constructorOptions: Array<Record<string, unknown>> = [];

const claudeState = vi.hoisted(() => ({
  queryCalls: [] as Array<Record<string, unknown>>,
}));

vi.mock("@openai/codex-sdk", () => ({
  Codex: vi.fn(function CodexMock(this: object, options: Record<string, unknown>) {
    constructorOptions.push(options);
    Object.assign(this, {
      startThread,
      resumeThread,
    });
  }),
}));

vi.mock("@anthropic-ai/claude-agent-sdk", () => ({
  query: vi.fn((request: Record<string, unknown>) => {
    claudeState.queryCalls.push(request);
    const turn = claudeState.queryCalls.length;
    return {
      close: vi.fn(),
      [Symbol.asyncIterator]: async function* iterator() {
        yield {
          type: "stream_event",
          session_id: "claude-session-1",
          event: {
            type: "content_block_delta",
            delta: { type: "text_delta", text: `claude answer ${turn}` },
          },
        };
        yield {
          type: "result",
          subtype: "success",
          session_id: "claude-session-1",
          stop_reason: "end_turn",
          result: `claude answer ${turn}`,
        };
      },
    };
  }),
}));

afterEach(() => {
  runInputs.length = 0;
  codexEventFactory = undefined;
  startThread.mockClear();
  resumeThread.mockClear();
  constructorOptions.length = 0;
  claudeState.queryCalls = [];
  vi.restoreAllMocks();
});

describe("runtime stream frames", () => {
  it("encodes and decodes newline-delimited frames", () => {
    const encoded = encodeFrame({ v: FRAME_VERSION, seq: 7, type: "human_message", message: "hello" });

    expect(encoded.endsWith("\n")).toBe(true);
    expect(decodeFrame(encoded)).toMatchObject({
      v: FRAME_VERSION,
      seq: 7,
      type: "human_message",
      message: "hello",
    });
  });

  it("encodes binary fields as base64", () => {
    const encoded = encodeBinary(Buffer.from("abc"));

    expect(encoded).toEqual({ encoding: "base64", data: "YWJj" });
    expect(Buffer.from(decodeBinary(encoded)).toString("utf8")).toBe("abc");
  });

  it("rejects malformed frames", () => {
    expect(() => decodeFrame("not json")).toThrow(/valid JSON/);
    expect(() => encodeFrame({ v: 2, seq: 0, type: "start" })).toThrow(/version/);
    expect(() => encodeFrame({ v: FRAME_VERSION, seq: -1, type: "start" })).toThrow(/seq/);
  });
});

describe("runStreamCommand", () => {
  it("runs multiple Codex human messages on the same thread and writes only NDJSON frames to stdout", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      const stderr = new MemoryWritable();

      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "codex", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "human_message", message: "second" }),
          frame({ seq: 3, type: "eof" }),
        ]),
        stdout,
        stderr,
      });

      const frames = parseOutput(stdout.text);
      // thread.started carries no agent-observable content, so it maps to no
      // neutral event; each turn now emits a single text_delta.
      expect(frames.map((entry) => entry.type)).toEqual([
        "started",
        "agent_event",
        "agent_turn_completed",
        "agent_event",
        "agent_turn_completed",
        "result",
      ]);
      expect(frames.filter((entry) => entry.type === "agent_event")).toEqual([
        expect.objectContaining({ event: { kind: "text_delta", text: "answer 1" } }),
        expect.objectContaining({ event: { kind: "text_delta", text: "answer 2" } }),
      ]);
      expect(frames.every((entry, index) => entry.seq === index)).toBe(true);
      expect(runInputs).toEqual(["first", "second"]);
      expect(startThread).toHaveBeenCalledTimes(1);
      expect(resumeThread).not.toHaveBeenCalled();
      expect(frames.at(-1)).toMatchObject({
        type: "result",
        provider: "codex",
        threadId: "thread-1",
        stopReason: "eof",
        finalText: "answer 2",
        finalTextSource: "provider_message",
        transcript: "answer 1\nanswer 2",
      });
      expect(parseOutput(stdout.text)).toHaveLength(6);
      const stored = JSON.parse(await fs.readFile(path.join(root, "state", "agents", "providers", "codex.json"), "utf8"));
      expect(stored).toMatchObject({
        threadId: "thread-1",
        systemContextHash: hashSystemContext(""),
        systemContextHashVersion: CODEX_SYSTEM_CONTEXT_HASH_VERSION,
      });
    });
  });

  it.each([
    ["Reconnecting... 1/3 (connection timed out)", false, false],
    ["Reconnecting... 3/3 (connection timed out)", false, false],
    ["Reconnecting... 3/3 (connection timed out)", true, false],
    ["Reconnecting... 3/3 (connection timed out)", true, true],
    ["Reconnecting... waiting for network (connection refused)", true, false],
    ["Reconnecting... waiting for network (connection refused)", true, true],
  ])("terminates an unfinished interactive %s with partial output %s after a completed turn %s", async (message, partialOutput, previousTurn) => {
    await withTempSession(async (root) => {
      codexEventFactory = (turn) => {
        if (previousTurn && turn === 1) {
          return [
            { type: "item.completed", item: { id: "completed", type: "agent_message", text: "complete answer" } },
            { type: "turn.completed" },
          ];
        }
        return [
          { type: "error", message },
          ...(partialOutput ? [{ type: "item.completed", item: { id: "partial", type: "agent_message", text: "partial answer" } }] : []),
        ];
      };
      const stdout = new MemoryWritable();

      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "codex", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          ...(previousTurn ? [frame({ seq: 1, type: "human_message", message: "completed" })] : []),
          frame({ seq: 2, type: "human_message", message: "first" }),
          frame({ seq: 3, type: "human_message", message: "must not run" }),
          frame({ seq: 4, type: "eof" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });

      const frames = parseOutput(stdout.text);
      const failure = `Codex stream ended before turn.completed after ${message}`;
      expect(runInputs).toEqual(previousTurn ? ["completed", "first"] : ["first"]);
      expect(frames).toContainEqual(expect.objectContaining({
        type: "agent_event", event: { kind: "error", severity: "fatal", message: failure },
      }));
      expect(frames.at(-1)).toMatchObject({ type: "error", code: "runtime_stream_error", message: failure, inputSeq: 2 });
      expect(frames.filter((entry) => entry.type === "agent_turn_completed")).toHaveLength(previousTurn ? 1 : 0);
      expect(frames.some((entry) => entry.type === "result")).toBe(false);
    });
  });

  it.each(["Reconnecting... 1/3 (connection timed out)", "Reconnecting... waiting for network"])("keeps a Codex interactive turn alive when %s completes", async (message) => {
    await withTempSession(async (root) => {
      codexEventFactory = () => [
        { type: "thread.started", thread_id: "thread-1" },
        { type: "error", message },
        { type: "item.completed", item: { id: "msg-1", type: "agent_message", text: "recovered" } },
        { type: "turn.completed", usage: { input_tokens: 1, cached_input_tokens: 0, output_tokens: 1 } },
      ];
      const stdout = new MemoryWritable();

      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "codex", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "eof" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });

      const frames = parseOutput(stdout.text);
      expect(frames.map((entry) => entry.type)).toEqual([
        "started",
        "agent_event",
        "agent_event",
        "agent_event",
        "agent_turn_completed",
        "result",
      ]);
      expect(frames.some((entry) => entry.type === "error")).toBe(false);
      expect(frames.at(-1)).toMatchObject({ type: "result", finalText: "recovered" });
    });
  });

  it.each([
    ["Reconnecting... 3/3 (connection timed out)", false],
    ["Reconnecting... 3/3 (connection timed out)", true],
    ["Reconnecting... waiting for network", true],
  ])("preserves cancellation during %s with buffered input %s", async (message, bufferedInput) => {
    await withTempSession(async (root) => {
      const abortController = new AbortController();
      codexEventFactory = () => {
        abortController.abort();
        return [{ type: "error", message }];
      };
      const stdout = new MemoryWritable();
      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "codex", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          ...(bufferedInput ? [
            frame({ seq: 2, type: "human_message", message: "must not run" }),
            frame({ seq: 3, type: "eof" }),
          ] : []),
        ]),
        stdout,
        stderr: new MemoryWritable(),
        abortController,
      });
      const frames = parseOutput(stdout.text);
      expect(runInputs).toEqual(["first"]);
      expect(frames.at(-1)).toMatchObject({ type: "result", stopReason: "cancelled" });
      expect(frames.some((entry) => entry.type === "error" || (entry.event as { kind?: string })?.kind === "error")).toBe(false);
    });
  });

  it("counts unbounded Codex reconnect notices per turn without inventing a retry limit", async () => {
    await withTempSession(async (root) => {
      codexEventFactory = (turn) => [
        { type: "error", message: "Reconnecting... waiting for network" },
        { type: "error", message: "Reconnecting... waiting for network" },
        { type: "item.completed", item: { id: `msg-${turn}`, type: "agent_message", text: `answer ${turn}` } },
        { type: "turn.completed" },
      ];
      const stdout = new MemoryWritable();
      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "codex", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "human_message", message: "second" }),
          frame({ seq: 3, type: "eof" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });
      const frames = parseOutput(stdout.text);
      const retries = frames.filter((entry) => (entry.event as { kind?: string })?.kind === "retry");
      expect(retries.map((entry) => (entry.event as { attempt: number }).attempt)).toEqual([1, 2, 1, 2]);
      expect(retries.every((entry) => !("maxAttempts" in (entry.event as object)))).toBe(true);
      expect(frames.filter((entry) => entry.type === "agent_turn_completed")).toHaveLength(2);
      expect(frames.some((entry) => entry.type === "error")).toBe(false);
      expect(frames.at(-1)).toMatchObject({ type: "result", finalText: "answer 2", stopReason: "eof" });
    });
  });

  it("terminates a failed prompt-runner turn without processing buffered human messages", async () => {
    await withTempSession(async (root) => {
      const runPrompt = vi.spyOn(OpenCodeRunner.prototype, "runPrompt").mockRejectedValue(new Error("provider failed"));
      const stdout = new MemoryWritable();
      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "opencode", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "human_message", message: "must not run" }),
          frame({ seq: 3, type: "eof" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });
      const frames = parseOutput(stdout.text);
      expect(frames.map((entry) => entry.type)).toEqual(["started", "error"]);
      expect(frames.at(-1)).toMatchObject({ code: "runtime_stream_error", message: "provider failed", inputSeq: 1 });
      expect(runPrompt).toHaveBeenCalledTimes(1);
    });
  });

  it.each([
    { name: "changed context", current: "new persona", metadata: { systemContextHash: hashSystemContext("old persona"), systemContextHashVersion: CODEX_SYSTEM_CONTEXT_HASH_VERSION } },
    { name: "cleared context", current: "", metadata: { systemContextHash: hashSystemContext("old persona"), systemContextHashVersion: CODEX_SYSTEM_CONTEXT_HASH_VERSION } },
    { name: "legacy state", current: "new persona", metadata: {} },
    { name: "unknown fingerprint version", current: "new persona", metadata: { systemContextHash: "older hash", systemContextHashVersion: CODEX_SYSTEM_CONTEXT_HASH_VERSION + 1 } },
  ])("resumes an interactive Codex thread with $name", async ({ current, metadata }) => {
    await withTempSession(async (root) => {
      const providerRoot = path.join(root, "state", "agents", "providers");
      await fs.mkdir(providerRoot, { recursive: true });
      await fs.writeFile(path.join(providerRoot, "codex.json"), JSON.stringify({
        provider: "codex", threadId: "stored-thread", ...metadata,
      }), "utf8");
      const promptDir = path.join(root, "state", "agents", "system-prompts");
      await fs.mkdir(promptDir, { recursive: true });
      await fs.writeFile(path.join(promptDir, "system-prompt.txt"), current, "utf8");
      const stdout = new MemoryWritable();
      codexEventFactory = () => [{ type: "item.completed", item: { id: "answer", type: "agent_message", text: "continued" } }];
      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "codex", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "continue history" }),
          frame({ seq: 2, type: "eof" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });
      expect(resumeThread).toHaveBeenCalledWith("stored-thread", expect.any(Object));
      expect(startThread).not.toHaveBeenCalled();
      const context = current ? `## Agent Identity\n\n${current}` : "";
      expect(constructorOptions.at(-1)).toMatchObject({ config: { developer_instructions: context } });
      expect(runInputs).toEqual(["continue history"]);
      expect(parseOutput(stdout.text)[0]).toMatchObject({ type: "started", threadId: "stored-thread" });
      expect(parseOutput(stdout.text).at(-1)).toMatchObject({ type: "result", threadId: "stored-thread" });
      expect(JSON.parse(await fs.readFile(path.join(providerRoot, "codex.json"), "utf8"))).toMatchObject({
        threadId: "stored-thread", systemContextHash: hashSystemContext(context),
      });
    });
  });

  it("marks Codex interactive transcript fallback in turn and result frames", async () => {
    await withTempSession(async (root) => {
      codexEventFactory = () => [
        { type: "thread.started", thread_id: "thread-1" },
        { type: "item.completed", item: { id: "cmd", type: "command_execution", command: "pwd", aggregated_output: "/work\n" } },
      ];
      const stdout = new MemoryWritable();

      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "codex", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "inspect" }),
          frame({ seq: 2, type: "eof" }),
        ]),
        stdout,
        stderr: new MemoryWritable(),
      });

      const frames = parseOutput(stdout.text);
      const completed = frames.find((entry) => entry.type === "agent_turn_completed");
      expect(completed).toMatchObject({
        finalTextSource: "transcript_fallback",
      });
      expect(String(completed?.finalText)).toContain("$ pwd");
      expect(frames.at(-1)).toMatchObject({
        type: "result",
        finalTextSource: "transcript_fallback",
      });
    });
  });

  it("runs multiple Claude human messages by resuming the stored provider session", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      const stderr = new MemoryWritable();

      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "claude", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "human_message", message: "second" }),
          frame({ seq: 3, type: "eof" }),
        ]),
        stdout,
        stderr,
      });

      const frames = parseOutput(stdout.text);
      expect(frames.map((entry) => entry.type)).toEqual([
        "started",
        "agent_event",
        "agent_event",
        "agent_turn_completed",
        "agent_event",
        "agent_event",
        "agent_turn_completed",
        "result",
      ]);
      expect(frames.every((entry, index) => entry.seq === index)).toBe(true);
      // Each turn now yields the answer text plus the terminal step_end that
      // the provider's result message carries.
      expect(frames.filter((entry) => entry.type === "agent_event")).toEqual([
        expect.objectContaining({ event: expect.objectContaining({ kind: "text_delta", text: "claude answer 1" }) }),
        expect.objectContaining({ event: expect.objectContaining({ kind: "step_end" }) }),
        expect.objectContaining({ event: expect.objectContaining({ kind: "text_delta", text: "claude answer 2" }) }),
        expect.objectContaining({ event: expect.objectContaining({ kind: "step_end" }) }),
      ]);
      expect(claudeState.queryCalls.map((call) => call.prompt)).toEqual(["first", "second"]);
      expect(claudeState.queryCalls[0]?.options).not.toMatchObject({ resume: expect.anything() });
      expect(claudeState.queryCalls[1]?.options).toMatchObject({ resume: "claude-session-1" });
      expect(frames.at(-1)).toMatchObject({
        type: "result",
        provider: "claude",
        threadId: "claude-session-1",
        stopReason: "eof",
        finalText: "claude answer 2",
        transcript: "claude answer 1\nclaude answer 2",
      });
      expect(stderr.text).toBe("");
    });
  });

  it("runs multiple OpenCode human messages through the provider session", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      const stderr = new MemoryWritable();
      const prompts: string[] = [];
      vi.spyOn(OpenCodeRunner.prototype, "runPrompt").mockImplementation(async function (message) {
        prompts.push(message);
        const turn = prompts.length;
        const self = this as unknown as {
          writer: { write(text: string): void; transcript(): string };
          options: { onEvent?: (event: { kind: string; text: string }) => void };
        };
        // A real runner publishes structured events through its onEvent sink;
        // writing to the transcript alone no longer produces a frame.
        self.options.onEvent?.({ kind: "text_delta", text: `opencode answer ${turn}` });
        self.writer.write(`opencode answer ${turn}`);
        return {
          provider: "opencode",
          threadId: "opencode-session-1",
          stopReason: "completed",
          finalText: `opencode answer ${turn}`,
          transcript: self.writer.transcript(),
          stderr: "",
        };
      });

      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "opencode", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "human_message", message: "second" }),
          frame({ seq: 3, type: "eof" }),
        ]),
        stdout,
        stderr,
      });

      const frames = parseOutput(stdout.text);
      expect(frames.map((entry) => entry.type)).toEqual([
        "started",
        "agent_event",
        "agent_turn_completed",
        "agent_event",
        "agent_turn_completed",
        "result",
      ]);
      expect(prompts).toEqual(["first", "second"]);
      expect(frames.filter((entry) => entry.type === "agent_event")).toEqual([
        expect.objectContaining({ event: expect.objectContaining({ kind: "text_delta", text: "opencode answer 1" }) }),
        expect.objectContaining({ event: expect.objectContaining({ kind: "text_delta", text: "opencode answer 2" }) }),
      ]);
      expect(frames.at(-1)).toMatchObject({
        type: "result",
        provider: "opencode",
        threadId: "opencode-session-1",
        stopReason: "eof",
        finalText: "opencode answer 2",
        transcript: "opencode answer 1\nopencode answer 2",
      });
      expect(stderr.text).toBe("");
    });
  });

  it("runs multiple Pi human messages through the provider session", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      const stderr = new MemoryWritable();
      const prompts: string[] = [];
      vi.spyOn(PiRunner.prototype, "runPrompt").mockImplementation(async function (message) {
        prompts.push(message);
        const turn = prompts.length;
        const self = this as unknown as {
          writer: { write(text: string): void; transcript(): string };
          options: { onEvent?: (event: { kind: string; text: string }) => void };
        };
        // A real runner publishes structured events through its onEvent sink;
        // writing to the transcript alone no longer produces a frame.
        self.options.onEvent?.({ kind: "text_delta", text: `pi answer ${turn}` });
        self.writer.write(`pi answer ${turn}`);
        return {
          provider: "pi",
          threadId: "pi-session-1",
          stopReason: "completed",
          finalText: `pi answer ${turn}`,
          transcript: self.writer.transcript(),
          stderr: "",
        };
      });

      await runStreamCommand({
        stdin: Readable.from([
          frame({ seq: 0, type: "start", provider: "pi", stateRoot: `${root}/state`, workspace: `${root}/workspace`, home: `${root}/home` }),
          frame({ seq: 1, type: "human_message", message: "first" }),
          frame({ seq: 2, type: "human_message", message: "second" }),
          frame({ seq: 3, type: "eof" }),
        ]),
        stdout,
        stderr,
      });

      const frames = parseOutput(stdout.text);
      expect(prompts).toEqual(["first", "second"]);
      expect(frames.filter((entry) => entry.type === "agent_event")).toEqual([
        expect.objectContaining({ event: expect.objectContaining({ kind: "text_delta", text: "pi answer 1" }) }),
        expect.objectContaining({ event: expect.objectContaining({ kind: "text_delta", text: "pi answer 2" }) }),
      ]);
      expect(frames.at(-1)).toMatchObject({
        type: "result",
        provider: "pi",
        threadId: "pi-session-1",
        stopReason: "eof",
        finalText: "pi answer 2",
        transcript: "pi answer 1\npi answer 2",
      });
      expect(stderr.text).toBe("");
    });
  });

  it("emits parser errors without writing diagnostics to stdout", async () => {
    const stdout = new MemoryWritable();
    const stderr = new MemoryWritable();

    await runStreamCommand({
      stdin: Readable.from(["{}\n"]),
      stdout,
      stderr,
    });

    expect(parseOutput(stdout.text)).toEqual([
      {
        v: FRAME_VERSION,
        seq: 0,
        type: "error",
        code: "runtime_stream_error",
        message: `frame version must be ${FRAME_VERSION}`,
      },
    ]);
    expect(stderr.text).toBe("");
  });

  it("runs a non-TTY command from a start command-mode request and emits NDJSON stream frames", async () => {
    await withTempSession(async (root) => {
      const stdout = new MemoryWritable();
      const stderr = new MemoryWritable();
      const artifactDir = path.join(root, "artifacts");

      await runStreamCommand({
        stdin: Readable.from([
          frame({
            seq: 0,
            type: "start",
            mode: "command",
            workspace: root,
            request: {
              mode: "exec",
              command: "node",
              args: ["-e", "process.stdout.write('out-1\\n'); process.stderr.write('err-1\\n')"],
              artifactDir,
            },
          }),
        ]),
        stdout,
        stderr,
      });

      const frames = parseOutput(stdout.text);
      expect(frames.map((entry) => entry.type)).toEqual([
        "started",
        "stdout",
        "output",
        "stderr",
        "output",
        "result",
      ]);
      expect(frames.every((entry, index) => entry.seq === index)).toBe(true);
      expect(frames.find((entry) => entry.type === "stdout")).toMatchObject({ text: "out-1\n" });
      expect(frames.find((entry) => entry.type === "stderr")).toMatchObject({ text: "err-1\n" });
      expect(frames.filter((entry) => entry.type === "output")).toEqual([
        expect.objectContaining({ source: "stdout", text: "out-1\n" }),
        expect.objectContaining({ source: "stderr", text: "err-1\n" }),
      ]);
      expect(stderr.text).toBe("");

      const result = frames.at(-1);
      expect(result).toMatchObject({
        type: "result",
        stdout: "out-1\n",
        stderr: "err-1\n",
        output: expect.stringContaining("out-1\n"),
        exitCode: 0,
        success: true,
      });
      expect(result?.output).toContain("err-1\n");

      expect(await fs.readFile(path.join(artifactDir, "stdout.txt"), "utf8")).toBe("out-1\n");
      expect(await fs.readFile(path.join(artifactDir, "stderr.txt"), "utf8")).toBe("err-1\n");
      expect(await fs.readFile(path.join(artifactDir, "output.txt"), "utf8")).toContain("out-1\n");
      expect(await fs.readFile(path.join(artifactDir, "output.txt"), "utf8")).toContain("err-1\n");
      const savedRequest = JSON.parse(await fs.readFile(path.join(artifactDir, "command-request.json"), "utf8"));
      const savedResult = JSON.parse(await fs.readFile(path.join(artifactDir, "command-result.json"), "utf8"));
      expect(savedRequest).toMatchObject({ mode: "exec", command: "node", cwd: root });
      expect(savedResult).toMatchObject({
        stdout: "out-1\n",
        stderr: "err-1\n",
        exitCode: 0,
        success: true,
      });
      expect(result).toMatchObject(savedResult);
    });
  });
});

function frame(fields: Omit<StreamFrame, "v">): string {
  return encodeFrame({ v: FRAME_VERSION, ...fields });
}

function parseOutput(output: string): StreamFrame[] {
  return output.trimEnd().split("\n").filter(Boolean).map((line) => JSON.parse(line) as StreamFrame);
}

async function* asyncGenerator(events: unknown[]): AsyncIterable<unknown> {
  for (const event of events) {
    yield event;
  }
}

class MemoryWritable extends Writable {
  private readonly chunks: Buffer[] = [];

  override _write(chunk: Buffer | string, _encoding: BufferEncoding, callback: (error?: Error | null) => void): void {
    this.chunks.push(Buffer.from(chunk));
    callback();
  }

  get text(): string {
    return Buffer.concat(this.chunks).toString("utf8");
  }
}
