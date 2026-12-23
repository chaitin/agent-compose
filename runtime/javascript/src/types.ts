import type { AgentTelemetry } from "./telemetry.js";
import type { AgentEventSink } from "./agent-event.js";

export type Provider = "codex" | "claude" | "opencode" | "pi" | "dsh";
export type RuntimeJsonSchema = Record<string, unknown>;
export type FinalTextSource = "none" | "provider_message" | "transcript_fallback";

export interface AgentResult {
  provider: Provider;
  threadId: string;
  stopReason: string;
  finalText: string;
  finalTextSource: FinalTextSource;
  transcript: string;
  stderr: string;
}

export const effortLevels = ["off", "minimal", "low", "medium", "high", "xhigh", "max"] as const;
export type Effort = typeof effortLevels[number];

export function parseEffort(value: unknown): Effort | undefined {
  return effortLevels.find(level => level === value);
}

export interface RunnerOptions {
  telemetry?: AgentTelemetry;
  provider: Provider;
  model?: string;
  effort?: Effort;
  stateRoot: string;
  sessionRoot: string;
  workspace: string;
  home: string;
  runtimeRoot: string;
  systemContext: string;
  mcpConfig?: Record<string, unknown>;
  skills?: string[];
  outputSchema?: RuntimeJsonSchema;
  abortController?: AbortController;
  /**
   * Receives provider-neutral events as the runner maps them. Optional and
   * defaulted to a no-op, so the non-attach `prompt` path pays nothing.
   */
  onEvent?: AgentEventSink;
}

export interface StoredThread {
  provider: string;
  threadId: string;
  sessionId?: string;
  updatedAt?: string;
  systemContextHash?: string;
  systemContextHashVersion?: number;
}
