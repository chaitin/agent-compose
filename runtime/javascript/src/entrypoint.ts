import { spawn } from "node:child_process";
import fs from "node:fs/promises";
import path from "node:path";
import process from "node:process";
import type { Readable, Writable } from "node:stream";
import { Ajv } from "ajv";
import { Ajv2020 } from "ajv/dist/2020.js";
import { AGENT_OUTPUT_ENV, SANDBOX_ROOT } from "./constants.js";
import { createStreamCapture, waitForChildExit } from "./child-process.js";
import { stopGraceMs } from "./detach/contract.js";
import { formatError } from "./errors.js";
import { createFrameEmitter } from "./frame.js";
import { readText } from "./fs.js";
import type { InteractiveSession } from "./interactive.js";
import type { AgentResult, Provider } from "./types.js";

/**
 * Deterministic agent entrypoint.
 *
 * An agent that declares `entrypoint` hands every business turn to a guest
 * command instead of a coding-agent provider. One process runs per turn; state
 * that spans turns lives in the sandbox (files, runtime SDK state), never in a
 * long-lived process.
 *
 * The command talks back on file descriptor 3 with one JSON object per line:
 *   {"type":"progress","phase":"...","message":"...","detail":{...}}
 *   {"type":"reply","text":"...","json":...}
 * Progress becomes activity, never assistant text. The reply is the only
 * source of the turn's answer; without one, a successful command's stdout is.
 * Ordinary stdout and stderr stay out of the frame stream, so a nested tool or
 * agent cannot inject text into the conversation.
 */

export const ENTRYPOINT_CONTROL_FD = 3;
export const ENTRYPOINT_TURN_INPUT_ENV = "AGENT_COMPOSE_TURN_INPUT";
export const ENTRYPOINT_CONTROL_FD_ENV = "AGENT_COMPOSE_ENTRYPOINT_CONTROL_FD";
const COMMAND_AGENT_EVENTS_ENV = "AGENT_COMPOSE_COMMAND_AGENT_EVENTS";
const MAX_CONTROL_LINE_BYTES = 1 << 20;
const MAX_STDOUT_BYTES = 1 << 20;

export interface EntrypointEffectiveConfig {
  provider?: Provider;
  model?: string;
  skills?: string[];
}

/** Run-level facts the daemon knows and the command cannot derive itself. */
export interface EntrypointContext {
  runId?: string;
  projectId?: string;
  projectRevision?: number;
  agentName?: string;
  source?: string;
  triggerId?: string;
  labels?: Record<string, string>;
  effectiveConfig?: EntrypointEffectiveConfig;
  outputSchema?: Record<string, unknown> | null;
}

export interface EntrypointTurnFile {
  name: string;
  path: string;
  mediaType?: string;
  sizeBytes?: number;
}

export interface EntrypointTurnInput extends EntrypointContext {
  version: 1;
  turnIndex: number;
  prompt: string;
  files: EntrypointTurnFile[];
}

export interface EntrypointProcessOptions {
  command: string[];
  cwd?: string;
  stateRoot: string;
  workspace: string;
  home: string;
  context: EntrypointContext;
  /** Receives activity as agent_event frames. */
  emit: (type: string, fields?: object) => void;
  /** Diagnostic output; the command's stderr is copied here verbatim. */
  stderr: Writable;
  signal?: AbortSignal;
}

export interface EntrypointTurnResult {
  finalText: string;
  result?: unknown;
  stopReason: "completed" | "cancelled";
}

export class EntrypointFailedError extends Error {
  readonly code = "entrypoint_failed";

  constructor(message: string, readonly exitCode: number) {
    super(message);
    this.name = "EntrypointFailedError";
  }
}

/** Runs the command once for one turn and returns that turn's answer. */
export async function runEntrypointTurn(
  options: EntrypointProcessOptions,
  turn: { index: number; prompt: string; files: EntrypointTurnFile[] },
): Promise<EntrypointTurnResult> {
  if (options.command.length === 0 || !options.command[0]) {
    throw new Error("entrypoint command is required");
  }
  const schema = options.context.outputSchema;
  // SDK-generated Zod schemas declare draft 2020-12. Unversioned schemas
  // retain the default draft-07 dialect used by existing clients.
  const Validator = schema?.$schema === "https://json-schema.org/draft/2020-12/schema" ? Ajv2020 : Ajv;
  const validate = schema ? new Validator({ strict: false }).compile(schema) : undefined;
  if (validate && "$async" in validate && validate.$async) {
    throw new EntrypointFailedError("entrypoint output schema must be synchronous", 1);
  }
  const inputPath = await writeTurnInput(options, turn);
  if (options.signal?.aborted) return { finalText: "", stopReason: "cancelled" };
  const env: NodeJS.ProcessEnv = { ...process.env, HOME: options.home };
  // These select this runtime's own wire formats. A nested SDK call made by
  // the command must keep the default contracts, and must not stream agent
  // frames that could be mistaken for this turn's events.
  delete env[AGENT_OUTPUT_ENV];
  delete env[COMMAND_AGENT_EVENTS_ENV];
  env[ENTRYPOINT_TURN_INPUT_ENV] = inputPath;
  env[ENTRYPOINT_CONTROL_FD_ENV] = String(ENTRYPOINT_CONTROL_FD);
  env.WORKSPACE = options.workspace;
  env.STATE_ROOT = options.stateRoot;

  const child = spawn(options.command[0], options.command.slice(1), {
    cwd: options.cwd || options.workspace,
    env,
    // The command runs in its own process group so cancellation reaches the
    // processes it starts, not only the command itself.
    detached: true,
    stdio: ["ignore", "pipe", "pipe", "pipe"],
  });
  const control = new ControlChannel(options);
  const stdout = createStreamCapture(MAX_STDOUT_BYTES);
  child.stdout?.on("data", (chunk: Buffer) => stdout.push(chunk));
  child.stderr?.on("data", (chunk: Buffer) => options.stderr.write(chunk));
  const controlStream = child.stdio[ENTRYPOINT_CONTROL_FD] as Readable | null;
  controlStream?.on("data", (chunk: Buffer) => control.push(chunk));

  let escalation: NodeJS.Timeout | undefined;
  const stopOnAbort = () => {
    const pid = child.pid;
    if (!pid) return;
    signalGroup(pid, "SIGTERM");
    // Escalate before the detach supervisor kills this wrapper. Keep the
    // timer alive until close, even if the group leader has already exited.
    escalation = setTimeout(() => signalGroup(pid, "SIGKILL"), Math.floor(stopGraceMs() / 2));
  };
  options.signal?.addEventListener("abort", stopOnAbort, { once: true });
  if (options.signal?.aborted) {
    stopOnAbort();
  }
  let exit;
  try {
    exit = await waitForChildExit(child, options.signal);
  } finally {
    options.signal?.removeEventListener("abort", stopOnAbort);
    if (escalation) {
      clearTimeout(escalation);
      // Descendants may have closed their pipes without terminating.
      if (child.pid) signalGroup(child.pid, "SIGKILL");
    }
  }
  control.finish();

  if (options.signal?.aborted) {
    return { finalText: "", stopReason: "cancelled" };
  }
  if (exit.spawnError) {
    throw new EntrypointFailedError(`entrypoint command could not start: ${exit.spawnError.message}`, 127);
  }
  if (exit.exitCode !== 0) {
    const reason = child.signalCode ? `was terminated by ${child.signalCode}` : `exited with code ${exit.exitCode}`;
    throw new EntrypointFailedError(`entrypoint command ${reason}`, exit.exitCode);
  }
  if (control.failure) throw new EntrypointFailedError(control.failure, 1);
  if (validate) {
    if (control.reply?.json === undefined) {
      throw new EntrypointFailedError("entrypoint must reply with json when the run requests an output schema", 1);
    }
    if (!validate(control.reply.json)) {
      throw new EntrypointFailedError("entrypoint reply does not match the output schema", 1);
    }
  }
  let finalText = control.reply?.text;
  if (finalText === undefined) {
    const fallback = stdout.finish();
    if (fallback.truncated) throw new EntrypointFailedError("entrypoint stdout exceeds size limit", 1);
    finalText = fallback.text.trim();
  }
  if (finalText) {
    // The answer is delivered as assistant text exactly once, after the
    // command succeeded, so a failed turn never leaves a partial answer.
    options.emit("agent_event", { event: { kind: "text_delta", text: finalText } });
  }
  return { finalText, result: control.reply?.json, stopReason: "completed" };
}

async function writeTurnInput(
  options: EntrypointProcessOptions,
  turn: { index: number; prompt: string; files: EntrypointTurnFile[] },
): Promise<string> {
  const dir = path.join(options.stateRoot, "runs", runStateSegment(options.context.runId), "turns", `turn-${turn.index}`);
  await fs.mkdir(dir, { recursive: true });
  const input: EntrypointTurnInput = {
    version: 1,
    ...options.context,
    outputSchema: options.context.outputSchema ?? null,
    turnIndex: turn.index,
    prompt: turn.prompt,
    files: turn.files,
  };
  const file = path.join(dir, "input.json");
  const temporary = `${file}.tmp`;
  await fs.writeFile(temporary, `${JSON.stringify(input, null, 2)}\n`, "utf8");
  await fs.rename(temporary, file);
  return file;
}

/** Mirrors the daemon's runStateSegment so both sides name the same directory. */
export function runStateSegment(runId: string | undefined): string {
  const trimmed = String(runId ?? "").trim();
  if (!trimmed) {
    return "run";
  }
  return trimmed.replace(/[^A-Za-z0-9._-]/g, "_").slice(0, 128);
}

function signalGroup(pid: number, signal: NodeJS.Signals): void {
  try {
    process.kill(-pid, signal);
  } catch {
    // The group is already gone.
  }
}

class ControlChannel {
  reply?: { text: string; json?: unknown };
  failure?: string;
  private pending = Buffer.alloc(0);
  private progressCount = 0;

  constructor(private readonly options: EntrypointProcessOptions) {}

  push(chunk: Buffer): void {
    if (this.failure) return;
    this.pending = Buffer.concat([this.pending, chunk]);
    while (!this.failure) {
      const newline = this.pending.indexOf(10);
      if ((newline < 0 ? this.pending.length : newline) > MAX_CONTROL_LINE_BYTES) {
        this.failure = "entrypoint control record exceeds size limit";
        return;
      }
      if (newline < 0) return;
      this.handle(this.pending.toString("utf8", 0, newline));
      this.pending = this.pending.subarray(newline + 1);
    }
  }

  finish(): void {
    if (!this.failure && this.pending.length) this.handle(this.pending.toString("utf8"));
  }

  private handle(line: string): void {
    if (!line.trim()) {
      return;
    }
    let record: unknown;
    try {
      record = JSON.parse(line);
    } catch {
      this.failure = "entrypoint control record is not JSON";
      return;
    }
    if (!isRecord(record)) {
      this.failure = "entrypoint control record must be a JSON object";
      return;
    }
    switch (record.type) {
      case "progress":
        this.progress(record);
        return;
      case "reply":
        if (typeof record.text !== "string") {
          this.failure = "entrypoint reply record requires text";
          return;
        }
        // The last reply wins: a command may refine its answer before exit.
        this.reply = "json" in record ? { text: record.text, json: record.json } : { text: record.text };
        return;
      default:
        this.warn(`unsupported control record type ${String(record.type)}`);
    }
  }

  private progress(record: Record<string, unknown>): void {
    const phase = typeof record.phase === "string" ? record.phase : "";
    const message = typeof record.message === "string" ? record.message : "";
    if (!phase && !message) {
      this.warn("progress record requires phase or message");
      return;
    }
    const input: Record<string, unknown> = { phase, message };
    if (isRecord(record.detail)) {
      input.detail = record.detail;
    }
    // Progress travels as a completed tool call: every consumer already shows
    // those as activity and none of them treats one as assistant text.
    this.options.emit("agent_event", {
      event: {
        kind: "tool_call",
        id: `entrypoint-progress-${++this.progressCount}`,
        name: "progress",
        toolKind: "other",
        status: "completed",
        input,
      },
    });
  }

  private warn(reason: string): void {
    this.options.stderr.write(`agent-compose-runtime entrypoint: ignored ${reason}\n`);
  }
}

/**
 * One stream run of an entrypoint agent. Each human message runs the command
 * once; started belongs to the run, agent_turn_completed to each turn, and the
 * result frame emitted from finish ends the run.
 */
export class EntrypointInteractiveSession implements InteractiveSession {
  private turnIndex = 0;
  private lastTurn?: EntrypointTurnResult;

  constructor(private readonly options: EntrypointProcessOptions) {}

  async start(): Promise<void> {
    this.options.emit("started", { provider: this.options.context.effectiveConfig?.provider, mode: "entrypoint" });
  }

  async runHumanMessage(message: string, files: EntrypointTurnFile[] = []): Promise<void> {
    const result = await runEntrypointTurn(this.options, { index: this.turnIndex++, prompt: message, files });
    this.lastTurn = result;
    if (result.stopReason === "cancelled") return;
    this.options.emit("agent_turn_completed", this.answer(result.stopReason));
  }

  async finish(stopReason = this.lastTurn?.stopReason ?? "eof"): Promise<AgentResult> {
    return { ...this.answer(stopReason), transcript: "", stderr: "" };
  }

  private answer(stopReason: string): Omit<AgentResult, "transcript" | "stderr"> {
    const finalText = this.lastTurn?.finalText ?? "";
    return {
      provider: this.options.context.effectiveConfig?.provider ?? "codex",
      threadId: "", stopReason, finalText, result: this.lastTurn?.result,
      finalTextSource: finalText ? "provider_message" : "none",
    };
  }
}

/** Resolve CLI and stream inputs at the same guest boundary. */
export function createEntrypointSession(
  fields: Record<string, unknown>,
  emit: EntrypointProcessOptions["emit"],
  stderr: Writable,
  signal?: AbortSignal,
): EntrypointInteractiveSession {
  const { command, context = {} } = fields;
  if (!Array.isArray(command) || !command.every((arg) => typeof arg === "string") || !command[0]) {
    throw new Error("entrypoint start frame requires a non-empty command array");
  }
  if (!isRecord(context)) throw new Error("entrypoint context must be an object");
  const dir = (value: unknown, fallback: string) => path.resolve(typeof value === "string" && value ? value : fallback);
  return new EntrypointInteractiveSession({
    command, context, emit, stderr, signal,
    cwd: typeof fields.cwd === "string" ? fields.cwd : undefined,
    stateRoot: dir(fields.stateRoot, path.join(SANDBOX_ROOT, "state")),
    workspace: dir(fields.workspace, process.env.WORKSPACE || path.join(SANDBOX_ROOT, "workspace")),
    home: dir(fields.home, process.env.HOME || path.join(SANDBOX_ROOT, "home")),
  });
}

export interface EntrypointCommandOptions {
  requestFile: string;
  command: string[];
  cwd?: string;
  stateRoot?: string;
  workspace?: string;
  home?: string;
  abortController?: AbortController;
}

/**
 * One-shot form used by non-interactive runs. It writes the same frames a
 * prompt run writes with AGENT_COMPOSE_RUNTIME_OUTPUT=frames, so the daemon
 * decodes both identically.
 */
export async function runEntrypointCommand(
  options: EntrypointCommandOptions,
  write: (line: string) => void = (line) => { process.stdout.write(line); },
  stderr: Writable = process.stderr,
): Promise<void> {
  const emit = createFrameEmitter(write);
  try {
    const request: unknown = JSON.parse(await readText(path.resolve(options.requestFile)));
    if (!isRecord(request)) throw new Error("entrypoint request must be a JSON object");
    const session = createEntrypointSession({ ...options, context: request.context }, emit, stderr, options.abortController?.signal);
    await session.start();
    await session.runHumanMessage(typeof request.prompt === "string" ? request.prompt : "", parseEntrypointFiles(request.files));
    emit("result", await session.finish());
  } catch (error) {
    emit("error", { code: error instanceof EntrypointFailedError ? error.code : "entrypoint_error", message: formatError(error) });
    throw error;
  }
}

export function parseEntrypointFiles(value: unknown): EntrypointTurnFile[] {
  if (!Array.isArray(value)) {
    return [];
  }
  const files: EntrypointTurnFile[] = [];
  for (const entry of value) {
    if (!isRecord(entry) || typeof entry.name !== "string" || typeof entry.path !== "string") {
      throw new Error("entrypoint file requires name and path");
    }
    const file: EntrypointTurnFile = { name: entry.name, path: entry.path };
    if (typeof entry.mediaType === "string" && entry.mediaType) {
      file.mediaType = entry.mediaType;
    }
    if (typeof entry.sizeBytes === "number" && Number.isFinite(entry.sizeBytes)) {
      file.sizeBytes = entry.sizeBytes;
    }
    files.push(file);
  }
  return files;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
