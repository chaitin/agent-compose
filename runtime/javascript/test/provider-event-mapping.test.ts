import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { agentEventPayload, type AgentEvent } from "../src/agent-event.js";
import { ClaudeRunner } from "../src/runners/claude.js";
import { CodexRunner } from "../src/runners/codex.js";
import { DshRunner } from "../src/runners/dsh.js";
import { OpenCodeRunner } from "../src/runners/opencode.js";
import { PiRunner } from "../src/runners/pi.js";
import type { AgentResult, Provider, RunnerOptions } from "../src/types.js";

// Fixtures are real recorded runs of one prompt ("write hello.txt, read it
// back") against each provider. They exist to catch provider field drift —
// codex, for instance, sends cache_write_input_tokens, which its SDK type only
// declared from 0.174.0 onward.
const fixturesDir = path.join(import.meta.dirname, "fixtures", "providers");

function readFixture(provider: Provider): Record<string, unknown>[] {
  return readFileSync(path.join(fixturesDir, `${provider}.jsonl`), "utf8")
    .split("\n")
    .filter((line) => line.trim() !== "")
    .map((line) => JSON.parse(line) as Record<string, unknown>);
}

function options(provider: Provider, onEvent: (event: AgentEvent) => void): RunnerOptions {
  return {
    provider,
    stateRoot: "/state",
    sessionRoot: "/state",
    workspace: "/workspace",
    home: "/home",
    runtimeRoot: "/runtime",
    systemContext: "",
    onEvent,
  };
}

const silentWriter = { write() {}, line() {}, transcript: () => "" };

function blankResult(provider: Provider): AgentResult {
  return { provider, threadId: "", stopReason: "", finalText: "", finalTextSource: "none", transcript: "", stderr: "" };
}

function replay(provider: Provider): AgentEvent[] {
  const events: AgentEvent[] = [];
  const push = (event: AgentEvent) => events.push(event);
  const result = blankResult(provider);
  const lines = readFixture(provider);
  if (provider === "claude") {
    const runner = new ClaudeRunner(options(provider, push), silentWriter);
    for (const message of lines) {
      runner.emitTopLevel(message);
      if (message.type === "stream_event") {
        runner.handleStreamEvent(message);
      }
    }
    return events;
  }
  if (provider === "dsh") {
    const runner = new DshRunner(options(provider, push), silentWriter);
    for (const line of lines) {
      if (line.type !== "session_event" || typeof line.event !== "object" || line.event === null) {
        continue;
      }
      runner.handleEvent(line.event as Record<string, unknown>, result);
    }
    return events;
  }
  const runner = provider === "codex"
    ? new CodexRunner(options(provider, push), silentWriter)
    : provider === "opencode"
      ? new OpenCodeRunner(options(provider, push), silentWriter)
      : new PiRunner(options(provider, push), silentWriter);
  for (const event of lines) {
    runner.handleEvent(event, result);
  }
  return events;
}

const providers: Provider[] = ["codex", "claude", "opencode", "pi", "dsh"];

describe("provider event mapping", () => {
  // Per-provider coverage without a snapshot: a serialised dump would be
  // 12KB a reviewer cannot judge, and updating it after an intentional mapper
  // change hides a regression in the diff. These assert what the mapping is
  // actually for.
  const knownKinds = new Set([
    "step_start", "step_end", "text_delta", "reasoning_delta", "tool_call",
    "tool_result", "todo", "usage", "retry", "compaction", "error",
  ]);

  for (const provider of providers) {
    it(`maps the recorded ${provider} run onto well-formed neutral events`, () => {
      const events = replay(provider);
      expect(events.length).toBeGreaterThan(0);
      for (const event of events) {
        expect(knownKinds.has(event.kind), `${provider}: ${event.kind}`).toBe(true);
        // An empty delta is noise the mapper should have dropped, not passed on.
        if (event.kind === "text_delta" || event.kind === "reasoning_delta") {
          expect(event.text, provider).not.toBe("");
        }
        if (event.kind === "tool_call") {
          expect(event.id, provider).not.toBe("");
          expect(event.name, provider).not.toBe("");
        }
      }
      // Every provider answered the prompt, so text must have reached the client.
      expect(events.some((event) => event.kind === "text_delta"), provider).toBe(true);
    });
  }

  it("emits a tool_call and a correlated tool_result for every provider", () => {
    for (const provider of providers) {
      const events = replay(provider);
      const calls = events.filter((event) => event.kind === "tool_call");
      const results = events.filter((event) => event.kind === "tool_result");
      expect(calls.length, provider).toBeGreaterThan(0);
      expect(results.length, provider).toBeGreaterThan(0);
      // A result must reference a call that was announced, or consumers cannot
      // pair a tool's output with its input.
      const callIds = new Set(calls.map((event) => event.id));
      for (const result of results) {
        expect(callIds.has(result.id), `${provider}: ${result.id}`).toBe(true);
      }
    }
  });

  it("reports usage without double counting and never as an all-zero record", () => {
    // DSH publishes identical usage twice (assistant/chunk and
    // assistant/message); only one may be mapped or every count doubles.
    const expected: Record<Provider, number> = {
      codex: 1, claude: 3, opencode: 2, pi: 3, dsh: 3,
    };
    for (const provider of providers) {
      const usage = replay(provider).filter((event) => event.kind === "usage");
      expect(usage.length, provider).toBe(expected[provider]);
      for (const record of usage) {
        expect((record.tokenUsage.inputTokens ?? 0) + (record.tokenUsage.outputTokens ?? 0), provider).toBeGreaterThan(0);
      }
    }
  });

  it("attributes run-scope usage to the model that spent the tokens", () => {
    // Claude does not list that model first: its fixture leads with the haiku
    // sidecar (931/15), so indexing the breakdown by position charges the wrong
    // model.
    const claudeUsage = replay("claude").filter((event) => event.kind === "usage");
    expect(claudeUsage.at(-1)).toMatchObject({ scope: "run", model: "claude-opus-5", tokenUsage: { inputTokens: 29451, outputTokens: 104 } });
  });

  it("marks a turn terminator so it is not counted as a step boundary", () => {
    // claude and dsh close the turn with a step-less step_end after their last
    // step. Without the scope marker, pairing or counting step boundaries
    // invents one phantom step per turn.
    for (const provider of ["claude", "dsh"] as Provider[]) {
      const ends = replay(provider).filter((event) => event.kind === "step_end");
      const terminators = ends.filter((event) => event.scope === "run");
      expect(terminators.length, provider).toBe(1);
      expect(terminators[0]?.step, provider).toBeUndefined();
      const starts = replay(provider).filter((event) => event.kind === "step_start");
      expect(ends.length - terminators.length, provider).toBe(starts.length);
    }
  });

  it("announces a tool call once per id even when a provider repeats it", () => {
    // claude re-emits a call once its arguments finish streaming and codex
    // sends both item.started and item.completed, so the event count is a
    // provider detail — only the distinct ids are portable.
    const perProvider: Record<Provider, number> = {
      codex: 2, claude: 1, opencode: 1, pi: 2, dsh: 2,
    };
    for (const provider of providers) {
      const calls = replay(provider).filter((event) => event.kind === "tool_call");
      expect(new Set(calls.map((event) => event.id)).size, provider).toBe(perProvider[provider]);
    }
  });

  it("reports inclusive input totals and separate cache reads from recorded runs", () => {
    const expected: Record<Provider, [number, number]> = {
      codex: [28604, 2816],
      claude: [29451, 22686],
      opencode: [7643, 665],
      pi: [1646, 179],
      dsh: [7504, 0],
    };
    for (const provider of providers) {
      const events = replay(provider).filter((event) => event.kind === "usage");
      const record = provider === "claude" ? events.at(-1) : events[0];
      const [input, cached] = expected[provider];
      expect(record?.tokenUsage, provider).toMatchObject({ inputTokens: input, cacheReadInputTokens: cached });
    }
  });

  it("counts writes as non-hits exactly once and keeps them as a breakdown", () => {
    const events: AgentEvent[] = [];
    const push = (event: AgentEvent) => events.push(event);
    new CodexRunner(options("codex", push), silentWriter).handleEvent({
      type: "turn.completed", usage: { input_tokens: 100, cached_input_tokens: 40, cache_write_input_tokens: 20, output_tokens: 5 },
    }, blankResult("codex"));
    new ClaudeRunner(options("claude", push), silentWriter).handleStreamEvent({
      event: { type: "message_delta", usage: { input_tokens: 40, cache_read_input_tokens: 40, cache_creation_input_tokens: 20, output_tokens: 5 } },
    });
    new OpenCodeRunner(options("opencode", push), silentWriter).handleEvent({
      type: "step_finish", part: { tokens: { input: 40, output: 3, reasoning: 2, cache: { read: 40, write: 20 } } },
    }, blankResult("opencode"));
    new PiRunner(options("pi", push), silentWriter).handleEvent({
      type: "message_end", message: { role: "assistant", usage: { input: 40, output: 5, cacheRead: 40, cacheWrite: 20 } },
    }, blankResult("pi"));
    new DshRunner(options("dsh", push), silentWriter).handleEvent({
      type: "assistant/message", data: { usage: { inputTokens: 40, cacheReadTokens: 40, cacheWriteTokens: 20, outputTokens: 5 } },
    }, blankResult("dsh"));
    const reports = events.filter((event) => event.kind === "usage");
    expect(reports).toHaveLength(5);
    for (const report of reports) {
      expect(report.tokenUsage).toMatchObject({ inputTokens: 100, cacheReadInputTokens: 40, cacheCreationInputTokens: 20, outputTokens: 5 });
    }
    expect(reports.map((report) => [report.inputTokens, report.outputTokens, report.cacheWriteTokens])).toEqual([
      [60, 5, 20], [40, 5, 20], [40, 3, 20], [40, 5, 20], [40, 5, undefined],
    ]);
  });

  it("preserves every provider's legacy counters alongside OTel reports", () => {
    // These are the v2 flat values from the recorded SDK fixtures, not
    // values calculated by subtracting cache reads from OTel input.
    const expected: Record<Provider, [number, number]> = {
      codex: [25788, 201],
      claude: [4, 104],
      opencode: [6978, 73],
      pi: [1467, 60],
      dsh: [7504, 61],
    };
    for (const provider of providers) {
      const events = replay(provider).filter((event) => event.kind === "usage");
      const record = provider === "claude" ? events.at(-1)! : events[0];
      const [inputTokens, outputTokens] = expected[provider];
      expect(agentEventPayload(record), provider).toMatchObject({ inputTokens, outputTokens });
    }
  });

  it("does not assume zero hits when Codex omits the cache counter", () => {
    const events: AgentEvent[] = [];
    new CodexRunner(options("codex", (event) => events.push(event)), silentWriter).handleEvent({
      type: "turn.completed", usage: { input_tokens: 100, output_tokens: 5 },
    }, blankResult("codex"));
    const record = events.find((event) => event.kind === "usage");
    expect(record?.tokenUsage.outputTokens).toBe(5);
    expect(record?.tokenUsage.inputTokens).toBe(100);
    expect(record?.tokenUsage.cacheReadInputTokens).toBeUndefined();
  });

  it("omits null Codex counters while preserving reported zero", () => {
    const events: AgentEvent[] = [];
    const runner = new CodexRunner(options("codex", (event) => events.push(event)), silentWriter);
    runner.handleEvent({
      type: "turn.completed",
      usage: { input_tokens: 100, output_tokens: 5, cached_input_tokens: null, cache_write_input_tokens: null, reasoning_output_tokens: null },
    }, blankResult("codex"));
    runner.handleEvent({
      type: "turn.completed", usage: { input_tokens: null, output_tokens: 5, cached_input_tokens: 0 },
    }, blankResult("codex"));
    const reports = events.filter((event) => event.kind === "usage");
    expect(reports.map((report) => JSON.parse(JSON.stringify(report.tokenUsage)))).toEqual([
      { inputTokens: 100, outputTokens: 5 },
      { outputTokens: 5, cacheReadInputTokens: 0 },
    ]);
    const first = agentEventPayload(reports[0]);
    const second = agentEventPayload(reports[1]);
    expect(first).toMatchObject({ inputTokens: 100, cachedTokens: 0, tokenUsage: { totalTokens: 105 } });
    expect(second).toMatchObject({ inputTokens: 0, cachedTokens: 0, tokenUsage: { totalTokens: undefined } });
  });

  it("does not coerce malformed usage at the Guest serialization boundary", () => {
    const malformed = JSON.parse('{"kind":"usage","scope":"turn","tokenUsage":{"inputTokens":null,"outputTokens":5,"cacheReadInputTokens":null}}') as AgentEvent;
    expect(JSON.parse(JSON.stringify(agentEventPayload(malformed)))).toEqual({
      kind: "usage", scope: "turn", tokenUsage: { outputTokens: 5 },
    });
  });

  it("omits kinds the provider cannot produce rather than emitting empty ones", () => {
    // No provider reported reasoning in these runs (design doc §7): the kind
    // must be absent, not present with an empty payload.
    for (const provider of providers) {
      expect(replay(provider).some((event) => event.kind === "reasoning_delta"), provider).toBe(false);
    }
    // codex exposes no per-model-call boundary at all.
    for (const provider of ["codex"] as Provider[]) {
      expect(replay(provider).some((event) => event.kind === "step_start"), provider).toBe(false);
    }
  });
});
