/**
 * Provider-neutral agent event model. Every runner maps its provider's native
 * event stream onto this union so consumers do not need five parsers.
 *
 * Two rules the mappers must honour, both derived from measured provider
 * behaviour against the recorded fixtures under
 * test/fixtures/providers/:
 *
 * - A provider that structurally cannot produce a kind emits no event of that
 *   kind at all. Never emit a placeholder with empty fields: consumers cannot
 *   distinguish "did not happen" from "this provider never reports it".
 * - Token usage follows OpenTelemetry GenAI: input includes cache reads and
 *   creation; output includes reasoning. Breakdowns are not additive.
 * - A tool call may be announced more than once. claude and codex report a
 *   call twice (`in_progress` then `completed`), the others once, so anything
 *   counting or listing tool calls must de-duplicate by `id` — the number of
 *   `tool_call` events is a provider detail, the number of distinct ids is not.
 */

/** Tool categories, mirroring ACP's ToolKind minus its editor-only `switch_mode`. */
export type ToolKind =
  | "read"
  | "edit"
  | "delete"
  | "move"
  | "search"
  | "execute"
  | "think"
  | "fetch"
  | "other";

export type AgentStopReason = "stop" | "tool_use" | "max_tokens" | "cancelled" | "error";

export type ToolCallStatus = "pending" | "in_progress" | "completed" | "failed";

/**
 * Which aggregation level a usage record covers. Providers disagree: codex
 * reports per turn, the rest per step. Consumers must not sum
 * records of differing scope.
 */
export interface TokenUsage {
  inputTokens?: number;
  outputTokens?: number;
  reasoningOutputTokens?: number;
  cacheReadInputTokens?: number;
  cacheCreationInputTokens?: number;
  costUsd?: number;
}

export type UsageScope = "step" | "turn" | "run";

export interface FileChange {
  path: string;
  kind: "add" | "delete" | "update";
}

export interface TodoItem {
  text: string;
  completed: boolean;
}

export type AgentEvent =
  | { kind: "step_start"; step?: number }
  /**
   * `scope: "run"` marks a turn/run terminator that closes no individual step
   * — claude and dsh emit one after their last step. Consumers pairing
   * step boundaries must ignore it, or every turn gains a phantom step.
   */
  | { kind: "step_end"; step?: number; scope?: "step" | "run"; stopReason?: AgentStopReason; rawStopReason?: string }
  | { kind: "text_delta"; step?: number; blockIndex?: number; text: string }
  | { kind: "reasoning_delta"; step?: number; blockIndex?: number; text: string }
  | {
    kind: "tool_call";
    step?: number;
    parentToolUseId?: string;
    id: string;
    name: string;
    toolKind: ToolKind;
    status: ToolCallStatus;
    input?: unknown;
    /** Present when toolKind is "execute". */
    command?: string;
    exitCode?: number;
    /** Present when the call is a patch application. */
    changes?: FileChange[];
  }
  | {
    kind: "tool_result";
    step?: number;
    parentToolUseId?: string;
    id: string;
    ok: boolean;
    output?: string;
    error?: string;
  }
  | { kind: "todo"; items: TodoItem[] }
  | {
    kind: "usage";
    step?: number;
    scope: UsageScope;
    /** Legacy SDK label, not the daemon-resolved model ID. */
    model?: string;
    /** Deprecated provider-specific counters. Keep the v2 values from the SDK; never derive them from tokenUsage. */
    inputTokens?: number;
    outputTokens?: number;
    reasoningTokens?: number;
    cachedTokens?: number;
    cacheWriteTokens?: number;
    costUsd?: number;
    /** Preferred OTel counters; legacy fields will be removed in a future incompatible API version. */
    tokenUsage: TokenUsage;
  }
  | {
    kind: "retry";
    reason: "rate_limit" | "overloaded" | "network" | "other";
    attempt: number;
    maxAttempts?: number;
    message?: string;
  }
  | { kind: "compaction"; phase: "start" | "end" }
  | {
    kind: "error";
    severity: "warning" | "error" | "fatal";
    code?: string;
    retryable?: boolean;
    message: string;
  };

/** Sink a runner calls for each mapped event. Sequencing is the sink's job. */
export type AgentEventSink = (event: AgentEvent) => void;

const shellToolNames = new Set([
  "bash",
  "shell",
  "run_shell_command",
  "run_command",
  "execute_command",
  "terminal",
]);
const readToolNames = new Set(["read", "read_file", "view", "cat", "read_many_files"]);
const editToolNames = new Set(["write", "edit", "write_file", "replace", "apply_patch", "str_replace", "multiedit"]);
const searchToolNames = new Set(["grep", "glob", "search", "search_file_content", "find"]);
const fetchToolNames = new Set(["fetch", "web_fetch", "web_search", "google_web_search", "webfetch", "websearch"]);

/**
 * Classify a provider tool name. Only codex separates shell and patch calls at
 * the protocol level; every other provider reports them as ordinary tools, so
 * the name is all we have. Cross-provider counting must therefore key on
 * `kind === "tool_call"` de-duplicated by `id`, never on the resulting ToolKind.
 */
export function toolKindForName(name: string): ToolKind {
  const normalized = String(name || "").trim().toLowerCase();
  if (!normalized) {
    return "other";
  }
  if (shellToolNames.has(normalized)) return "execute";
  if (readToolNames.has(normalized)) return "read";
  if (editToolNames.has(normalized)) return "edit";
  if (searchToolNames.has(normalized)) return "search";
  if (fetchToolNames.has(normalized)) return "fetch";
  if (normalized === "delete" || normalized === "rm") return "delete";
  if (normalized === "move" || normalized === "mv" || normalized === "rename") return "move";
  if (normalized.startsWith("think") || normalized === "sequentialthinking") return "think";
  return "other";
}

/** Coerce a tool result payload into the string shape `tool_result.output` expects. */
export function toolOutputText(value: unknown): string | undefined {
  if (value === undefined || value === null) {
    return undefined;
  }
  if (typeof value === "string") {
    return value;
  }
  try {
    return JSON.stringify(value);
  } catch {
    return String(value);
  }
}

/**
 * Name the model a run-scope usage record belongs to, given the provider's
 * per-model breakdown.
 *
 * The first key is not the run's model: claude lists its sidecar (haiku) ahead
 * of the model that answered, so indexing position 0 charges one model with
 * another's tokens. Pick the entry that actually spent tokens; when none did,
 * name no model rather than one at random.
 */
export function dominantUsageModel(
  breakdown: Record<string, unknown>,
  tokensOf: (entry: Record<string, unknown>) => number,
): string | undefined {
  let name: string | undefined;
  let best = 0;
  for (const [key, entry] of Object.entries(breakdown)) {
    if (!entry || typeof entry !== "object") {
      continue;
    }
    const tokens = tokensOf(entry as Record<string, unknown>);
    if (tokens > best) {
      name = key;
      best = tokens;
    }
  }
  return name;
}

// Add a provider's separately reported breakdowns to its base counter without
// turning an unreported base counter into zero.
export function addTokenBreakdown(base: unknown, ...breakdowns: unknown[]): number | undefined {
  if (typeof base !== "number") return undefined;
  let total = base;
  for (const value of breakdowns) {
    if (typeof value === "number") total += value;
  }
  return total;
}

export function finiteNumber(value: unknown): number | undefined {
  return typeof value === "number" && Number.isFinite(value) ? value : undefined;
}

/** Preserve runner-provided legacy counters and serialize independent OTel totals. */
export function agentEventPayload(event: AgentEvent) {
  if (event.kind !== "usage") return event;
  const inputTokens = finiteNumber(event.tokenUsage.inputTokens);
  const outputTokens = finiteNumber(event.tokenUsage.outputTokens);
  return {
    ...event,
    tokenUsage: {
      inputTokens, outputTokens,
      cacheReadInputTokens: finiteNumber(event.tokenUsage.cacheReadInputTokens),
      cacheCreationInputTokens: finiteNumber(event.tokenUsage.cacheCreationInputTokens),
      reasoningOutputTokens: finiteNumber(event.tokenUsage.reasoningOutputTokens),
      costUsd: finiteNumber(event.tokenUsage.costUsd),
      totalTokens: inputTokens !== undefined && outputTokens !== undefined ? inputTokens + outputTokens : undefined,
    },
  };
}
