import { providerEnv } from "../env.js";
import { providerTelemetryEnv } from "../telemetry.js";
import { spawn } from "node:child_process";
import fs from "node:fs/promises";
import path from "node:path";
import readline from "node:readline";
import { extractText, jsonString } from "../text.js";
import { readStoredThread, writeStoredThread } from "../session-state.js";
import { TranscriptWriter, writeDiagnostic, type TranscriptTextWriter } from "../transcript.js";
import type { AgentEvent } from "../agent-event.js";
import { addTokenBreakdown, toolKindForName, toolOutputText } from "../agent-event.js";
import type { AgentResult, RunnerOptions } from "../types.js";
import { preparePiAgentDir } from "./pi-mcp.js";
import { cancellationRequested } from "../shutdown.js";
import { waitForChildExit } from "../child-process.js";
import { resolveFacadeModel } from "./model-reference.js";

const maxDiagnosticBytes = 64 * 1024;

export class PiRunner {
  private reportedError: Error | null = null;
  private latestAssistantError: Error | null = null;
  private lastAssistantStopReason = "";
  private step = 0;

  constructor(
    private readonly options: RunnerOptions,
    private readonly writer: TranscriptTextWriter = new TranscriptWriter(),
  ) {}

  async runPrompt(promptText: string): Promise<AgentResult> {
    this.reportedError = null;
    this.latestAssistantError = null;
    this.lastAssistantStopReason = "";
    if (this.options.outputSchema) {
      throw new Error("structured JSON output is not supported by pi runner");
    }
    const stored = await readStoredThread(this.options.sessionRoot, "pi");
    const sessionDir = path.join(this.options.sessionRoot, "agents", "providers", "pi", "sessions");
    const tempRoot = path.join(this.options.sessionRoot, "agents", "providers", "pi", "tmp");
    await fs.mkdir(sessionDir, { recursive: true });
    await fs.mkdir(tempRoot, { recursive: true });
    const invocationDir = await fs.mkdtemp(path.join(tempRoot, "prompt-"));
    const result: AgentResult = {
      provider: "pi",
      threadId: "",
      stopReason: "completed",
      finalText: "",
      finalTextSource: "none",
      transcript: "",
      stderr: "",
    };

    try {
      // Let Pi create the first session so its CLI follows the native creation
      // path. Supplying a new --session-id is treated as a resume miss and
      // intentionally produces a warning; only pass IDs Pi already emitted.
      const managedAgentDir = process.env.PI_CODING_AGENT_DIR || path.join(this.options.home, ".pi", "agent");
      const agentDir = await preparePiAgentDir(managedAgentDir, invocationDir, this.options.mcpConfig, this.options.effort);
      const mcpEnabled = agentDir !== managedAgentDir && await fs.stat(path.join(agentDir, "mcp.json")).then(() => true, () => false);
      const args = await this.buildArgs(promptText, stored?.threadId, sessionDir, invocationDir, mcpEnabled);
      const child = spawn("pi", args, {
        cwd: this.options.workspace,
        env: {
          ...providerTelemetryEnv("pi", this.options.telemetry, providerEnv(process.env)),
          HOME: this.options.home,
          PI_CODING_AGENT_DIR: agentDir,
          PI_OFFLINE: "1",
          PI_SKIP_VERSION_CHECK: "1",
        },
        stdio: ["ignore", "pipe", "pipe"],
        signal: this.options.abortController?.signal,
      });
      // Attach the process error handler immediately. A failed spawn may emit
      // before stdout iteration completes, and an unhandled child "error"
      // event would otherwise terminate the runtime process.
      const exit = waitForChildExit(child, this.options.abortController?.signal);

      let stderrBytes: Buffer = Buffer.alloc(0);
      child.stderr?.on("data", (chunk) => {
        const text = String(chunk || "");
        stderrBytes = appendBounded(stderrBytes, Buffer.from(text), maxDiagnosticBytes);
        writeDiagnostic(this.writer, text);
      });

      let protocolError: Error | null = null;
      const lines = readline.createInterface({ input: child.stdout, crlfDelay: Infinity });
      for await (const line of lines) {
        if (!line.trim()) continue;
        let event: Record<string, unknown>;
        try {
          const parsed: unknown = JSON.parse(line);
          if (!isRecord(parsed)) throw new Error("event is not an object");
          event = parsed;
        } catch (error) {
          protocolError ??= new Error(`pi emitted invalid JSON event: ${truncate(line, 4096)}`, { cause: error });
          continue;
        }
        this.handleEvent(event, result);
      }

      const processResult = await exit;
      const stderr = stderrBytes.toString("utf8");
      result.stderr = stderr;
      const cancelled = cancellationRequested(this.options.abortController?.signal);
      if (processResult.spawnError && !cancelled) throw processResult.spawnError;
      if (protocolError && !cancelled) throw protocolError;
      if (this.reportedError && !cancelled) throw this.reportedError;
      if (processResult.exitCode !== 0 && !cancelled) {
        throw new Error(`pi exited with code ${processResult.exitCode}${stderr ? `: ${stderr}` : ""}`);
      }
      if (!result.threadId && !cancelled) {
        throw new Error("pi completed without emitting a session id");
      }
      if (cancelled) {
        result.stopReason = "cancelled";
      }
      result.transcript = this.writer.transcript();
      if (!result.finalText && result.transcript) {
        result.finalText = lastAssistantTextFromTranscript(result.transcript);
        result.finalTextSource = "transcript_fallback";
      }
      if (result.threadId) {
        await writeStoredThread(this.options.sessionRoot, "pi", result.threadId);
      }
      return result;
    } finally {
      await fs.rm(invocationDir, { recursive: true, force: true });
    }
  }

  async buildArgs(
    promptText: string,
    sessionID: string | undefined,
    sessionDir: string,
    invocationDir: string,
    mcpEnabled: boolean,
  ): Promise<string[]> {
    const args = [
      "--mode", "json",
      "--session-dir", sessionDir,
      "--no-extensions",
      "--no-skills",
      "--no-prompt-templates",
      "--no-themes",
      "--no-context-files",
      "--no-approve",
      "--offline",
    ];
    if (sessionID) args.push("--session-id", sessionID);
    const model = resolveFacadeModel("pi", this.options.model, process.env.AGENT_COMPOSE_RESOLVED_MODEL);
    if (model) {
      args.push("--model", model);
    }
    if (this.options.effort) args.push("--thinking", this.options.effort);
    if (this.options.systemContext) {
      const systemPath = path.join(invocationDir, "system-context.md");
      await fs.writeFile(systemPath, this.options.systemContext, { encoding: "utf8", mode: 0o600 });
      args.push("--append-system-prompt", systemPath);
    }
    for (const skillPath of await this.resolveSkillPaths()) args.push("--skill", skillPath);
    if (mcpEnabled) {
      // Pi 1.x ships MCP as a built-in extension. `--no-extensions` keeps
      // discovery closed, so load only MCP and codemode: MCP servers default to
      // codemode exposure, which reaches their tools through codemode scripts.
      args.push("--extension", "builtin:mcp", "--extension", "builtin:codemode");
    }
    args.push(promptText);
    return args;
  }

  private emit(event: AgentEvent): void {
    this.options.onEvent?.(event);
  }

  /**
   * Map one `pi --mode json` event. Pi calls one model call plus its tool
   * executions a "turn" (an `agent_start`/`agent_end` pair wraps several of
   * them), which is what every other provider calls a step — hence the
   * turn_start -> step_start mapping.
   *
   * Pi closes the assistant message before running the tools, so tool events
   * for a step arrive after that step's `step_end`. Consumers must group by the
   * `step` field, never by the step_start/step_end interval.
   */
  private emitNeutral(event: Record<string, unknown>): void {
    const type = String(event.type || "");
    if (type === "turn_start") {
      this.step += 1;
      this.emit({ kind: "step_start", step: this.step });
      return;
    }
    if (type === "message_update") {
      const update = recordValue(event.assistantMessageEvent) || recordValue(event.assistant_message_event);
      const updateType = String(update?.type || "");
      const text = firstString(update, "delta", "text");
      const blockIndex = typeof update?.contentIndex === "number" ? update.contentIndex : undefined;
      if (updateType === "text_delta" && text) {
        this.emit({ kind: "text_delta", step: this.step, blockIndex, text });
      } else if (updateType === "thinking_delta" && text) {
        this.emit({ kind: "reasoning_delta", step: this.step, blockIndex, text });
      }
      return;
    }
    if (type === "message_end") {
      const message = recordValue(event.message);
      if (String(message?.role || "") !== "assistant") {
        return;
      }
      const usage = recordValue(message?.usage);
      if (usage) {
        const cost = recordValue(usage.cost);
        this.emit({
          kind: "usage",
          step: this.step,
          scope: "step",
          model: firstString(message, "model") || undefined,
          inputTokens: Number(usage.input ?? 0),
          outputTokens: Number(usage.output ?? 0),
          reasoningTokens: typeof usage.reasoning === "number" ? usage.reasoning : undefined,
          cachedTokens: typeof usage.cacheRead === "number" ? usage.cacheRead : undefined,
          cacheWriteTokens: typeof usage.cacheWrite === "number" ? usage.cacheWrite : undefined,
          costUsd: typeof cost?.total === "number" ? cost.total : undefined,
          tokenUsage: {
            inputTokens: addTokenBreakdown(usage.input, usage.cacheRead, usage.cacheWrite),
            outputTokens: typeof usage.output === "number" ? usage.output : undefined,
            reasoningOutputTokens: typeof usage.reasoning === "number" ? usage.reasoning : undefined,
            cacheReadInputTokens: typeof usage.cacheRead === "number" ? usage.cacheRead : undefined,
            cacheCreationInputTokens: typeof usage.cacheWrite === "number" ? usage.cacheWrite : undefined,
            costUsd: typeof cost?.total === "number" ? cost.total : undefined,
          },
        });
      }
      const stopReason = firstString(message, "stopReason", "stop_reason");
      this.emit({
        kind: "step_end",
        step: this.step,
        stopReason: piStepStopReason(stopReason),
        rawStopReason: firstString(message, "rawStopReason", "raw_stop_reason") || stopReason || undefined,
      });
      if (stopReason === "error") {
        this.emit({
          kind: "error",
          severity: "error",
          message: firstString(message, "errorMessage", "error_message") || "pi model error",
        });
      }
      return;
    }
    if (type === "tool_execution_start") {
      const name = firstString(event, "toolName");
      this.emit({
        kind: "tool_call",
        step: this.step,
        id: firstString(event, "toolCallId"),
        name,
        toolKind: toolKindForName(name),
        status: "in_progress",
        input: event.args,
      });
      return;
    }
    if (type === "tool_execution_end") {
      this.emit({
        kind: "tool_result",
        step: this.step,
        id: firstString(event, "toolCallId"),
        ok: !event.isError,
        output: toolOutputText(event.result),
        ...(event.isError ? { error: "tool error" } : {}),
      });
      return;
    }
    if (type === "auto_retry_start") {
      this.emit({
        kind: "retry",
        reason: "other",
        attempt: Number(event.attempt ?? 0),
        maxAttempts: typeof event.maxAttempts === "number" ? event.maxAttempts : undefined,
        message: firstString(event, "errorMessage") || undefined,
      });
      return;
    }
    if (type === "compaction_start" || type === "compaction_end") {
      this.emit({ kind: "compaction", phase: type === "compaction_start" ? "start" : "end" });
      return;
    }
    if (type === "error") {
      this.emit({
        kind: "error",
        severity: "error",
        message: extractText(event.error) || extractText(event.message) || jsonString(event),
      });
    }
  }

  handleEvent(event: Record<string, unknown>, result: AgentResult): void {
    this.emitNeutral(event);
    const type = String(event.type || "");
    if (type === "session") {
      result.threadId = firstString(event, "id", "sessionId", "session_id") || result.threadId;
      return;
    }
    if (type === "message_update") {
      const update = recordValue(event.assistantMessageEvent) || recordValue(event.assistant_message_event);
      if (String(update?.type || "") === "text_delta") {
        this.writer.write(firstString(update, "delta", "text"));
      }
      return;
    }
    if (type === "message_end") {
      const message = recordValue(event.message);
      if (String(message?.role || event.role || "") === "assistant") {
        const stopReason = firstString(message, "stopReason", "stop_reason")
          || firstString(event, "stopReason", "stop_reason");
        this.lastAssistantStopReason = stopReason;
        if (stopReason === "error") {
          const detail = firstString(message, "errorMessage", "error_message")
            || firstString(event, "errorMessage", "error_message")
            || "unknown Pi model error";
          this.latestAssistantError = new Error(`pi model request failed: ${detail}`);
        } else {
          this.latestAssistantError = null;
        }
        const finalText = extractText(message?.content) || extractText(event.content);
        if (finalText) {
          result.finalText = finalText;
          result.finalTextSource = "provider_message";
        }
      }
      return;
    }
    if (type.startsWith("tool_execution_")) {
      return;
    }
    if (type === "agent_end") {
      // Pi 1.x no longer puts a stop reason on agent_end; the authoritative
      // value is on the last assistant message. Keep reading the old field so
      // stored event fixtures from older releases remain interpretable.
      result.stopReason = firstString(event, "stopReason", "stop_reason")
        || piResultStopReason(this.lastAssistantStopReason);
      if (!result.finalText) {
        const finalText = lastAssistantMessage(event.messages);
        if (finalText) {
          result.finalText = finalText;
          result.finalTextSource = "provider_message";
        }
      }
      // An intermediate agent_end with willRetry=true can still recover through
      // a retry or compaction, so its assistant error is not final.
      if (event.willRetry !== true) {
        this.reportedError ??= this.latestAssistantError
          || (result.stopReason === "error" ? new Error("pi agent ended with an error") : null);
      }
      return;
    }
    if (type === "agent_settled") {
      if (event.aborted === true && result.stopReason === "completed") {
        result.stopReason = "cancelled";
      }
      this.reportedError ??= this.latestAssistantError;
      return;
    }
    if (type.startsWith("auto_retry_") || type.startsWith("compaction_")) {
      this.writer.line(`\n[pi:${type}]`);
      return;
    }
    if (type === "error") {
      const message = extractText(event.error) || extractText(event.message) || jsonString(event);
      this.reportedError ??= new Error(`pi reported an error: ${message}`);
    }
  }

  private async resolveSkillPaths(): Promise<string[]> {
    if (!this.options.skills?.length) return [];
    const root = path.join(this.options.home, ".agents", "skills");
    const realRoot = await fs.realpath(root);
    const resolved: string[] = [];
    for (const name of this.options.skills) {
      if (!name || path.isAbsolute(name) || name.includes("/") || name.includes("\\")) {
        throw new Error(`invalid pi skill name ${JSON.stringify(name)}`);
      }
      const skill = await fs.realpath(path.join(realRoot, name, "SKILL.md"));
      if (!isWithin(realRoot, skill)) throw new Error(`pi skill ${JSON.stringify(name)} escapes the skills directory`);
      resolved.push(skill);
    }
    return resolved;
  }
}

function appendBounded(current: Buffer, next: Buffer, limit: number): Buffer {
  if (current.length >= limit) return current;
  return Buffer.concat([current, next.subarray(0, limit - current.length)]);
}

function truncate(value: string, limit: number): string {
  return value.length <= limit ? value : `${value.slice(0, limit)}...[truncated]`;
}

function isWithin(root: string, target: string): boolean {
  const relative = path.relative(root, target);
  return relative !== ".." && !relative.startsWith(`..${path.sep}`) && !path.isAbsolute(relative);
}

function firstString(value: Record<string, unknown> | undefined, ...keys: string[]): string {
  for (const key of keys) if (typeof value?.[key] === "string") return String(value[key]);
  return "";
}

function recordValue(value: unknown): Record<string, unknown> | undefined {
  return isRecord(value) ? value : undefined;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function piStepStopReason(raw: string): "tool_use" | "stop" | "max_tokens" | "cancelled" | "error" | undefined {
  switch (raw) {
    case "toolUse": return "tool_use";
    case "stop": return "stop";
    case "length": return "max_tokens";
    case "aborted": return "cancelled";
    case "error": return "error";
    default: return undefined;
  }
}

function piResultStopReason(raw: string): string {
  switch (raw) {
    case "error": return "error";
    case "aborted": return "cancelled";
    case "length": return "max_tokens";
    default: return "completed";
  }
}

function lastAssistantMessage(value: unknown): string {
  if (!Array.isArray(value)) return "";
  for (let index = value.length - 1; index >= 0; index--) {
    const message = recordValue(value[index]);
    if (message?.role === "assistant") return extractText(message.content);
  }
  return "";
}

function lastAssistantTextFromTranscript(transcript: string): string {
	return transcript.trim();
}
