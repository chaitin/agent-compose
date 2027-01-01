import { codexTelemetryConfig, providerTelemetryEnv } from "../telemetry.js";
import { resolveCodexPath } from "../codex-path.js";
import { codexModelConfig } from "../codex-model-config.js";
import { codexThreadStateMetadata, hashSystemContext } from "../codex-thread-state.js";
import { providerEnv, stringEnv } from "../env.js";
import { uniqueDirectories } from "../paths.js";
import { readStoredThread, writeStoredThread } from "../session-state.js";
import { extractStructuredJSON } from "../structured-json.js";
import { extractText, jsonString } from "../text.js";
import { appendDelta, TranscriptWriter, type TextWriter } from "../transcript.js";
import type { AgentEvent, AgentEventSink } from "../agent-event.js";
import { finiteNumber, toolOutputText } from "../agent-event.js";
import type { AgentResult, RunnerOptions } from "../types.js";
import { cancellationRequested } from "../shutdown.js";

interface CodexItemState {
  commandStarted?: boolean;
  commandOutput?: string;
  fileChangeEmitted?: boolean;
  mcpStarted?: boolean;
  mcpResultEmitted?: boolean;
  mcpErrorEmitted?: boolean;
  webSearchEmitted?: boolean;
}

interface TranscriptRecorder extends TextWriter {
  transcript(): string;
}

function webSearchQuery(item: Record<string, unknown>): string {
  if (typeof item.query === "string" && item.query.trim()) {
    return item.query;
  }
  const action = item.action as Record<string, unknown> | undefined;
  if (typeof action?.query === "string" && action.query.trim()) {
    return action.query;
  }
  if (Array.isArray(action?.queries)) {
    return action.queries.filter((entry) => typeof entry === "string" && entry.trim()).join(", ");
  }
  return "";
}

function reconnectEvent(message: string, previousAttempt: number): Extract<AgentEvent, { kind: "retry" }> | null {
  // The exec JSONL stream omits will_retry; recognize both upstream retry formats.
  const match = /^Reconnecting\.\.\.\s+(?:(\d+)\/(\d+)|waiting for network)(?:\s|$)/.exec(message);
  if (!match) {
    return null;
  }
  const reason = /high demand|overload|capacity|\b503\b/i.test(message)
    ? "overloaded"
    : /rate.?limit|\b429\b/i.test(message)
      ? "rate_limit"
      : /network|connection|transport|timed?\s*out|disconnect/i.test(message)
        ? "network"
        : "other";
  return {
    kind: "retry",
    reason,
    // Unbounded network retries have no wire count; count observed notifications.
    attempt: match[1] ? Number(match[1]) : previousAttempt + 1,
    maxAttempts: match[2] ? Number(match[2]) : undefined,
    message,
  };
}

export class CodexRunner {
  private readonly itemState = new Map<string, string | CodexItemState>();
  private reconnectMessage?: string;
  private reconnectAttempt = 0;
  private turnCompleted = false;
  private structuredOutputCaptured = false;

  constructor(
    private readonly options: RunnerOptions,
    private readonly writer: TranscriptRecorder = new TranscriptWriter(),
  ) {}

  transcript(): string {
    return this.writer.transcript();
  }

  async runTurn(
    thread: { runStreamed(input: string, options?: unknown): Promise<{ events: AsyncIterable<unknown> }> },
    promptText: string,
    result: AgentResult,
  ): Promise<void> {
    // Each SDK turn starts a new CLI process whose item IDs can start over.
    // Deduplicate updates within the turn, never against a previous turn.
    this.itemState.clear();
    this.emittedText.clear();
    this.reconnectMessage = undefined;
    this.reconnectAttempt = 0;
    this.turnCompleted = false;
    this.structuredOutputCaptured = false;
    try {
      const turnOptions = this.options.outputSchema || this.options.abortController
        ? {
          ...(this.options.outputSchema ? { outputSchema: this.options.outputSchema } : {}),
          ...(this.options.abortController ? { signal: this.options.abortController.signal } : {}),
        }
        : undefined;
      const { events } = await thread.runStreamed(promptText, turnOptions);
      for await (const event of events) {
        this.handleEvent(event as Record<string, unknown>, result);
      }
      if (this.reconnectMessage && !this.turnCompleted && !cancellationRequested(this.options.abortController?.signal)) {
        const message = `Codex stream ended before turn.completed after ${this.reconnectMessage}`;
        this.emit({ kind: "error", severity: "fatal", message });
        throw new Error(message);
      }
    } catch (error) {
      if (!cancellationRequested(this.options.abortController?.signal)) {
        throw error;
      }
      result.stopReason = "cancelled";
    }
    if (cancellationRequested(this.options.abortController?.signal)) {
      result.stopReason = "cancelled";
    }
  }

  private readonly emittedText = new Map<string, string>();

  /** Codex re-sends the whole text on every item update; emit only the delta. */
  private emitTextDelta(kind: "text_delta" | "reasoning_delta", key: string, next: string): void {
    const previous = this.emittedText.get(key) || "";
    if (next === previous) {
      return;
    }
    const delta = next.startsWith(previous) ? next.slice(previous.length) : next;
    this.emittedText.set(key, next);
    if (delta) {
      this.emit({ kind, text: delta });
    }
  }

  private emit(event: AgentEvent): void {
    const sink: AgentEventSink | undefined = this.options.onEvent;
    sink?.(event);
  }

  /**
   * Codex is the only provider that separates shell execution and patch
   * application from ordinary tool calls at the protocol level, so the
   * ToolKind comes from the item type rather than the tool name.
   */
  private emitCommandEvents(item: Record<string, unknown> & { id: string }): void {
    const status = String(item.status || "in_progress");
    const exitCode = typeof item.exit_code === "number" ? item.exit_code : undefined;
    this.emit({
      kind: "tool_call",
      id: item.id,
      name: "shell",
      toolKind: "execute",
      status: status === "completed" ? "completed" : status === "failed" ? "failed" : "in_progress",
      command: String(item.command || ""),
      ...(exitCode === undefined ? {} : { exitCode }),
    });
    if (status !== "in_progress") {
      this.emit({
        kind: "tool_result",
        id: item.id,
        ok: exitCode === 0,
        output: String(item.aggregated_output || ""),
      });
    }
  }

  private emitFileChangeEvents(item: Record<string, unknown> & { id: string }): void {
    const status = String(item.status || "");
    this.emit({
      kind: "tool_call",
      id: item.id,
      name: "apply_patch",
      toolKind: "edit",
      status: status === "completed" ? "completed" : status === "failed" ? "failed" : "in_progress",
      changes: (Array.isArray(item.changes) ? item.changes : []).map((change) => {
        const record = change as Record<string, unknown>;
        return { path: String(record.path || ""), kind: String(record.kind || "update") as "add" | "delete" | "update" };
      }),
    });
    if (status === "completed" || status === "failed") {
      this.emit({ kind: "tool_result", id: item.id, ok: status === "completed" });
    }
  }

  private emitMcpEvents(item: Record<string, unknown> & { id: string }): void {
    const status = String(item.status || "in_progress");
    this.emit({
      kind: "tool_call",
      id: item.id,
      name: `${item.server}/${item.tool}`,
      toolKind: "other",
      status: status === "completed" ? "completed" : status === "failed" ? "failed" : "in_progress",
      input: item.arguments,
    });
    if (status !== "in_progress") {
      const error = item.error as Record<string, unknown> | undefined;
      this.emit({
        kind: "tool_result",
        id: item.id,
        ok: status === "completed",
        output: toolOutputText((item.result as Record<string, unknown> | undefined)?.content),
        ...(typeof error?.message === "string" ? { error: error.message } : {}),
      });
    }
  }

  threadOptions(): Record<string, unknown> {
    return {
      workingDirectory: this.options.workspace,
      additionalDirectories: uniqueDirectories([this.options.stateRoot, this.options.home, this.options.runtimeRoot]),
      skipGitRepoCheck: true,
      sandboxMode: "danger-full-access",
      approvalPolicy: "never",
      networkAccessEnabled: true,
      ...(this.options.model ? { model: this.options.model } : {}),
      ...(this.options.effort ? { modelReasoningEffort: this.options.effort === "off" ? "none" : this.options.effort } : {}),
    };
  }

  emitCommand(item: Record<string, unknown> & { id: string }): void {
    const state = (this.itemState.get(item.id) || {}) as CodexItemState;
    if (!state.commandStarted) {
      this.writer.line(`\n$ ${item.command}`);
      state.commandStarted = true;
      this.itemState.set(item.id, state);
    }
    appendDelta(this.writer, this.itemState as Map<string, string>, `${item.id}:command`, String(item.aggregated_output || ""));
    state.commandOutput = String(item.aggregated_output || "");
    this.itemState.set(item.id, state);
  }

  emitFileChange(item: Record<string, unknown> & { id: string }): void {
    const changes = Array.isArray(item.changes) ? item.changes : [];
    if (changes.length === 0) {
      return;
    }
    const state = (this.itemState.get(item.id) || {}) as CodexItemState;
    if (state.fileChangeEmitted) {
      return;
    }
    this.writer.line("\n[file_change]");
    for (const change of changes) {
      const record = change as Record<string, unknown>;
      this.writer.line(`${record.kind}: ${record.path}`);
    }
    state.fileChangeEmitted = true;
    this.itemState.set(item.id, state);
  }

  emitMcp(item: Record<string, unknown> & { id: string }): void {
    const state = (this.itemState.get(item.id) || {}) as CodexItemState;
    if (!state.mcpStarted) {
      this.writer.line(`\n[mcp:${item.server}/${item.tool}]`);
      if (item.arguments !== undefined) {
        this.writer.line(jsonString(item.arguments));
      }
      state.mcpStarted = true;
    }
    const error = item.error as Record<string, unknown> | undefined;
    if (item.status === "completed" && item.result && !state.mcpResultEmitted) {
      const content = extractText(item.result);
      if (content.trim()) {
        this.writer.line(content);
      }
      state.mcpResultEmitted = true;
    }
    if (item.status === "failed" && typeof error?.message === "string" && !state.mcpErrorEmitted) {
      this.writer.line(error.message);
      state.mcpErrorEmitted = true;
    }
    this.itemState.set(item.id, state);
  }

  emitTodo(item: Record<string, unknown> & { id: string }): void {
    const lines = Array.isArray(item.items)
      ? item.items.map((entry) => {
        const record = entry as Record<string, unknown>;
        return `${record.completed ? "[x]" : "[ ]"} ${record.text}`;
      })
      : [];
    const nextText = lines.length > 0 ? `\n[todo]\n${lines.join("\n")}\n` : "";
    appendDelta(this.writer, this.itemState as Map<string, string>, item.id, nextText);
  }

  emitWebSearch(item: Record<string, unknown> & { id: string }, eventType: unknown): void {
    const state = (this.itemState.get(item.id) || {}) as CodexItemState;
    if (state.webSearchEmitted) {
      return;
    }
    const query = webSearchQuery(item);
    // Match Codex CLI transcript behavior: if the search completes without an
    // exposed query, still emit the marker so the tool use remains visible.
    if (!query && eventType !== "item.completed") {
      return;
    }
    this.writer.line(`\n[web_search] ${query}`);
    state.webSearchEmitted = true;
    this.itemState.set(item.id, state);
  }

  handleEvent(event: Record<string, unknown>, result: AgentResult): void {
    if (event.type === "thread.started") {
      result.threadId = String(event.thread_id || result.threadId);
      return;
    }
    if (event.type === "turn.completed") {
      this.turnCompleted = true;
      if (hasStructuredOutput(event)) {
        result.finalText = JSON.stringify(event.structured_output);
        result.finalTextSource = "provider_message";
        this.structuredOutputCaptured = true;
      }
      // Codex already reports inclusive input and output totals per turn.
      const usage = event.usage as Record<string, unknown> | null | undefined;
      if (!usage) {
        return;
      }
      const input = finiteNumber(usage.input_tokens);
      const output = finiteNumber(usage.output_tokens);
      const cached = finiteNumber(usage.cached_input_tokens);
      const reasoning = finiteNumber(usage.reasoning_output_tokens);
      const cacheWrite = finiteNumber(usage.cache_write_input_tokens);
      this.emit({
        kind: "usage",
        scope: "turn",
        // The v2 flat fields default missing counts to zero; OTel does not.
        inputTokens: Math.max((input ?? 0) - (cached ?? 0), 0),
        outputTokens: output ?? 0,
        cachedTokens: cached ?? 0,
        reasoningTokens: reasoning,
        cacheWriteTokens: cacheWrite,
        tokenUsage: {
          inputTokens: input,
          outputTokens: output,
          reasoningOutputTokens: reasoning,
          cacheReadInputTokens: cached,
          cacheCreationInputTokens: cacheWrite,
        },
      });
      return;
    }
    if (event.type === "turn.failed") {
      const error = event.error as Record<string, unknown> | undefined;
      const message = String(error?.message || "codex turn failed");
      this.emit({ kind: "error", severity: "fatal", message });
      throw new Error(message);
    }
    if (event.type === "error") {
      const message = String(event.message || "codex stream error");
      // Codex reports its own reconnect attempts as error events while the
      // streamed turn is still running; let the SDK finish or report turn.failed.
      const retry = reconnectEvent(message, this.reconnectAttempt);
      if (retry) {
        this.reconnectMessage = message;
        this.reconnectAttempt = retry.attempt;
        this.emit(retry);
        return;
      }
      // A fatal stream error carries no `item`, so the guard below used to drop
      // it silently and the turn just ended with no explanation.
      this.emit({ kind: "error", severity: "fatal", message });
      throw new Error(message);
    }
    if (!event.item || typeof event.item !== "object") {
      return;
    }
    const item = event.item as Record<string, unknown> & { id: string; type: string };
    switch (item.type) {
      case "agent_message":
        this.emitTextDelta("text_delta", item.id, String(item.text || ""));
        appendDelta(this.writer, this.itemState as Map<string, string>, item.id, String(item.text || ""));
        if (event.type === "item.completed") {
          if (hasStructuredOutput(item)) {
            result.finalText = JSON.stringify(item.structured_output);
            result.finalTextSource = "provider_message";
            this.structuredOutputCaptured = true;
          } else {
            const finalText = String(item.text || "");
            if (finalText) {
              if (this.options.outputSchema) {
                const extracted = extractStructuredJSON(finalText);
                if (extracted.ok) {
                  result.finalText = extracted.json;
                  result.finalTextSource = "provider_message";
                  this.structuredOutputCaptured = true;
                } else if (!this.structuredOutputCaptured) {
                  result.finalText = finalText;
                  result.finalTextSource = "provider_message";
                }
              } else {
                result.finalText = finalText;
                result.finalTextSource = "provider_message";
              }
            }
          }
        }
        break;
      case "reasoning":
        this.emitTextDelta("reasoning_delta", `reasoning:${item.id}`, String(item.text || ""));
        appendDelta(this.writer, this.itemState as Map<string, string>, item.id, String(item.text || ""));
        break;
      case "command_execution":
        this.emitCommandEvents(item);
        this.emitCommand(item);
        break;
      case "file_change":
        this.emitFileChangeEvents(item);
        this.emitFileChange(item);
        break;
      case "mcp_tool_call":
        this.emitMcpEvents(item);
        this.emitMcp(item);
        break;
      case "web_search":
        this.emit({
          kind: "tool_call",
          id: item.id,
          name: "web_search",
          toolKind: "fetch",
          status: event.type === "item.completed" ? "completed" : "in_progress",
          input: { query: webSearchQuery(item) },
        });
        this.emitWebSearch(item, event.type);
        break;
      case "todo_list":
        this.emit({
          kind: "todo",
          items: (Array.isArray(item.items) ? item.items : []).map((entry) => {
            const record = entry as Record<string, unknown>;
            return { text: String(record.text || ""), completed: Boolean(record.completed) };
          }),
        });
        this.emitTodo(item);
        break;
      case "error":
        this.emit({ kind: "error", severity: "error", message: String(item.message || "codex item error") });
        this.writer.line(String(item.message || "codex item error"));
        break;
      default:
        break;
    }
  }

  async runPrompt(promptText: string): Promise<AgentResult> {
    const { Codex } = await import("@openai/codex-sdk");
    const stored = await readStoredThread(this.options.sessionRoot, "codex");
    const codex = new Codex({
      codexPathOverride: resolveCodexPath(),
      env: stringEnv(providerTelemetryEnv("codex", this.options.telemetry, providerEnv(process.env))),
      // `config` (the `--config key=value` overrides) is a CodexOptions field on the
      // constructor; it is NOT read from ThreadOptions/startThread. Pass an empty
      // value too, so clearing the application prompt does not inherit local config.
      config: {
        ...codexTelemetryConfig(this.options.telemetry),
        ...codexModelConfig(process.env),
        developer_instructions: this.options.systemContext,
      },
    });
    const systemContextHash = hashSystemContext(this.options.systemContext);
    // The provider thread owns conversation history. Configuration changes
    // must not discard it, including state written before fingerprint support.
    const thread = stored?.threadId
      ? codex.resumeThread(stored.threadId, this.threadOptions())
      : codex.startThread(this.threadOptions());

    const result: AgentResult = {
      provider: "codex",
      threadId: stored?.threadId || "",
      stopReason: "completed",
      finalText: "",
      finalTextSource: "none",
      transcript: "",
      stderr: "",
    };

    await this.runTurn(thread, promptText, result);
    result.threadId = thread.id || result.threadId;
    result.transcript = this.writer.transcript();
    if (!result.finalText && result.transcript) {
      result.finalText = result.transcript;
      result.finalTextSource = "transcript_fallback";
    }
    if (result.threadId) {
      await writeStoredThread(
        this.options.sessionRoot,
        "codex",
        result.threadId,
        new Date(),
        codexThreadStateMetadata(systemContextHash),
      );
    }
    return result;
  }
}

function hasStructuredOutput(record: Record<string, unknown>): boolean {
  return Object.prototype.hasOwnProperty.call(record, "structured_output") && record.structured_output !== undefined;
}
