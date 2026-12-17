import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import path from "node:path";
import process from "node:process";
import { optionalEnvValue, paths } from "./env.js";

// Shared contract with runtime/javascript/src/entrypoint.ts.
const TURN_INPUT_ENV = "AGENT_COMPOSE_TURN_INPUT";
const CONTROL_FD_ENV = "AGENT_COMPOSE_ENTRYPOINT_CONTROL_FD";

export interface RuntimeEntrypointFile {
  name: string;
  path: string;
  mediaType?: string;
  sizeBytes?: number;
}

export interface RuntimeEntrypointEffectiveConfig {
  provider?: string;
  model?: string;
  skills?: string[];
}

/** One turn handed to an agent entrypoint. */
export interface RuntimeEntrypointInput {
  version: 1;
  turnIndex: number;
  prompt: string;
  files: RuntimeEntrypointFile[];
  runId?: string;
  projectId?: string;
  projectRevision?: number;
  agentName?: string;
  /** "scheduler" for scheduled and event runs; "manual" or "api" otherwise. */
  source?: string;
  triggerId?: string;
  labels?: Record<string, string>;
  effectiveConfig?: RuntimeEntrypointEffectiveConfig;
  outputSchema?: Record<string, unknown> | null;
}

/** Reports whether this process runs as an agent entrypoint turn. */
export function isEntrypoint(): boolean {
  return optionalEnvValue(TURN_INPUT_ENV) !== undefined;
}

// Each turn runs in its own process. Share one read between concurrent SDK
// calls; keep the snapshot private so user edits cannot change inherited defaults.
let snapshot: { file: string; turn: Promise<RuntimeEntrypointInput> } | undefined;

function readTurn(file: string): Promise<RuntimeEntrypointInput> {
  if (snapshot?.file === file) return snapshot.turn;
  const turn = fsp.readFile(file, "utf8").then((text) => {
    const parsed: unknown = JSON.parse(text);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      throw new Error("entrypoint turn input must be a JSON object");
    }
    return parsed as RuntimeEntrypointInput;
  });
  snapshot = { file, turn };
  return turn;
}

/** Reads the current turn. Only available inside an agent entrypoint. */
export async function input(): Promise<RuntimeEntrypointInput> {
  const file = optionalEnvValue(TURN_INPUT_ENV);
  if (!file) throw new Error(`runtime.input is only available inside an agent entrypoint (${TURN_INPUT_ENV} is not set)`);
  return structuredClone(await readTurn(file));
}

/**
 * Reports progress. It is shown as activity and never becomes part of the
 * answer. Outside an entrypoint it is written to stderr.
 */
export function progress(phase: string, message = "", detail?: Record<string, unknown>): void {
  const record: Record<string, unknown> = { type: "progress", phase, message };
  if (detail !== undefined) {
    record.detail = detail;
  }
  if (!writeControl(record)) {
    process.stderr.write(`[${phase}] ${message}\n`);
  }
}

/**
 * Sets the turn's answer. The last call wins; it is delivered only if the
 * entrypoint then exits with code 0. A run that requested an output schema
 * must pass json. Outside an entrypoint the text is written to stdout.
 */
export function reply(text: string, options: { json?: unknown } = {}): void {
  const record: Record<string, unknown> = { type: "reply", text };
  if (options.json !== undefined) {
    record.json = options.json;
  }
  if (!writeControl(record)) {
    process.stdout.write(text.endsWith("\n") ? text : `${text}\n`);
  }
}

function writeControl(record: Record<string, unknown>): boolean {
  const raw = optionalEnvValue(CONTROL_FD_ENV);
  if (raw === undefined) {
    return false;
  }
  const fd = Number(raw);
  if (!Number.isInteger(fd) || fd < 3) {
    throw new Error(`${CONTROL_FD_ENV} must name a file descriptor of 3 or above`);
  }
  // Synchronous so records keep their order and are flushed before exit.
  const data = Buffer.from(JSON.stringify(record) + "\n");
  let offset = 0;
  while (offset < data.length) {
    const written = fs.writeSync(fd, data, offset, data.length - offset);
    if (!written) throw new Error("entrypoint control channel closed during write");
    offset += written;
  }
  return true;
}

/**
 * Small JSON state that survives between turns of one conversation. It lives
 * in the sandbox, so each conversation's sandbox keeps its own state.
 */
export const state = {
  async get<T = unknown>(key: string): Promise<T | undefined> {
    try {
      return JSON.parse(await fsp.readFile(stateFile(key), "utf8")) as T;
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === "ENOENT") return undefined;
      throw error;
    }
  },

  async set(key: string, value: unknown): Promise<void> {
    if (value === undefined) {
      throw new Error("runtime.state.set requires a JSON value; use delete to remove a key");
    }
    const file = stateFile(key);
    const data = JSON.stringify(value);
    if (data === undefined) throw new Error("runtime.state.set requires a JSON value");
    await fsp.mkdir(path.dirname(file), { recursive: true });
    const temporary = `${file}.${crypto.randomUUID()}.tmp`;
    try {
      await fsp.writeFile(temporary, data, { mode: 0o600 });
      await fsp.rename(temporary, file);
    } finally {
      await fsp.rm(temporary, { force: true });
    }
  },

  async delete(key: string): Promise<void> {
    await fsp.rm(stateFile(key), { force: true });
  },
};

// One atomic replacement per key: unrelated writes cannot overwrite each other,
// even across processes. Concurrent writes to the same key are last-write-wins.
function stateFile(key: string): string {
  const root = optionalEnvValue("STATE_ROOT") ?? optionalEnvValue("AGENT_COMPOSE_STATE_ROOT") ?? paths.stateRoot;
  const digest = crypto.createHash("sha256").update(key).digest("hex");
  return path.join(root, "entrypoint", "state", digest + ".json");
}

/** An explicit provider opts out of the owner's model and skills. */
export async function agentDefaults(options: { provider?: string; model?: string }) {
  const file = optionalEnvValue(TURN_INPUT_ENV);
  const inherited = file && !options.provider ? (await readTurn(file)).effectiveConfig : undefined;
  return {
    provider: options.provider ?? inherited?.provider ?? "codex",
    model: options.model ?? inherited?.model,
    skills: inherited?.skills ?? [],
    insideEntrypoint: !!file,
  };
}
