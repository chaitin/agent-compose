import { createInterface } from "node:readline/promises";
import type { Readable, Writable } from "node:stream";
import { runRuntimeCommand, type RuntimeCommandRequest } from "./command.js";
import { createFrameEmitter, decodeFrame, type StreamFrame } from "./frame.js";
import { EntrypointFailedError, EntrypointInteractiveSession, createEntrypointSession, parseEntrypointFiles } from "./entrypoint.js";
import { createInteractiveSession, UnsupportedProviderError, type InteractiveSession } from "./interactive.js";

export interface RunStreamOptions {
  stdin?: Readable;
  stdout?: Writable;
  stderr?: Writable;
  abortController?: AbortController;
}

export async function runStreamCommand(options: RunStreamOptions = {}): Promise<void> {
  const stdin = options.stdin || process.stdin;
  const stdout = options.stdout || process.stdout;
  const stderr = options.stderr || process.stderr;
  let session: InteractiveSession | undefined;
  let finished = false;
  // The daemon gates turns. For piped CLI input, drain already received turns
  // on EOF while still accepting cancel during an active command.
  const controller = options.abortController ?? new AbortController();
  let turns = Promise.resolve();
  let stopReason: "cancelled" | "eof" | undefined;

  const emit = createFrameEmitter((line) => { stdout.write(line); });
  const emitError = (error: unknown, inputSeq?: number) => {
    emit("error", structuredError(error, inputSeq));
  };

  const lines = createInterface({ input: stdin, crlfDelay: Infinity });
  const { signal } = controller;
  const closeOnAbort = () => lines.close();
  signal.addEventListener("abort", closeOnAbort, { once: true });
  if (signal.aborted) {
    closeOnAbort();
  }
  try {
    inputLoop: for await (const line of lines) {
      // Closing readline on abort can still leave buffered frames to consume.
      if (finished || signal.aborted) {
        break;
      }
      if (!line.trim()) {
        continue;
      }
      let frame: StreamFrame;
      try {
        frame = decodeFrame(line);
      } catch (error) {
        emitError(error);
        continue;
      }

      try {
        switch (frame.type) {
        case "start":
          if (session) {
            throw new Error("stream has already been started");
          }
          if (frame.mode === "command") {
            emit("started", { mode: "command" });
            emit("result", await runCommandFrame(frame, emit, signal));
            finished = true;
            lines.close();
            break;
          }
          if (frame.mode === "entrypoint") {
            session = createEntrypointSession(frame, emit, stderr, signal);
            await session.start();
            break;
          }
          session = await createInteractiveSession({
            provider: stringField(frame, "provider"),
            stateRoot: stringField(frame, "stateRoot"),
            workspace: stringField(frame, "workspace"),
            home: stringField(frame, "home"),
            model: stringField(frame, "model"),
            effort: effortField(frame),
            skills: skillsField(frame),
            outputSchemaFile: stringField(frame, "outputSchemaFile"),
            abortController: options.abortController,
          }, emit);
          break;
        case "human_message":
          if (!session) {
            throw new Error("stream has not been started");
          }
          if (session instanceof EntrypointInteractiveSession) {
            const current = session;
            turns = turns.then(async () => {
              if (finished || signal.aborted) return;
              await current.runHumanMessage(messageText(frame), parseEntrypointFiles(frame.files));
            }).catch((error) => {
              emitError(error, frame.seq);
              finished = true;
              lines.close();
            });
          } else {
            await session.runHumanMessage(messageText(frame));
          }
          break;
        case "command":
          if (session) {
            throw new Error("command frames are not supported after interactive start");
          }
          emit("started", { mode: "command" });
          emit("result", await runCommandFrame(frame, emit, signal));
          finished = true;
          lines.close();
          break;
        case "cancel":
        case "eof":
          stopReason = frame.type === "cancel" ? "cancelled" : "eof";
          if (frame.type === "cancel" && session instanceof EntrypointInteractiveSession) controller.abort();
          lines.close();
          break inputLoop;
        default:
          throw new Error(`unsupported input frame type ${frame.type}`);
        }
      } catch (error) {
        emitError(error, frame.seq);
        if (error instanceof UnsupportedProviderError || frame.type === "human_message" || (frame.type === "start" && frame.mode === "entrypoint")) {
          // A failed interactive turn leaves the provider session and daemon
          // turn gate unusable; terminate the stream without a success result.
          // An entrypoint that cannot start must never fall back to a provider
          // session, so its start failure ends the stream the same way.
          finished = true;
          lines.close();
          break;
        }
      }
    }
  } catch (error) {
    if (session instanceof EntrypointInteractiveSession) controller.abort();
    throw error;
  } finally {
    await turns;
    signal.removeEventListener("abort", closeOnAbort);
  }

  if (finished) return;
  if (signal.aborted) stopReason = "cancelled";
  if (!session) {
    if (stopReason) emit("result", { stopReason });
    return;
  }
  try {
    emit("result", await session.finish(stopReason ?? "eof"));
  } catch (error) {
    stderr.write(`${error instanceof Error ? error.message : String(error)}\n`);
    emitError(error);
  }
}

async function runCommandFrame(
  frame: StreamFrame,
  emit: (type: string, fields?: object) => void,
  signal?: AbortSignal,
) {
  const request = commandRequest(frame);
  return runRuntimeCommand({
    request,
    artifactDir: request.artifactDir || stringField(frame, "artifactDir"),
    stateRoot: stringField(frame, "stateRoot"),
    workspace: stringField(frame, "workspace"),
    home: stringField(frame, "home"),
    onStdout(chunk) {
      emitTextFrame(emit, "stdout", chunk);
      emitOutputFrame(emit, "stdout", chunk);
    },
    onStderr(chunk) {
      emitTextFrame(emit, "stderr", chunk);
      emitOutputFrame(emit, "stderr", chunk);
    },
    signal,
    onAgentFrame: (frame) => emit("command_agent", { frame }),
  });
}

function commandRequest(frame: StreamFrame): RuntimeCommandRequest {
  if (isRecord(frame.request)) {
    return frame.request as unknown as RuntimeCommandRequest;
  }
  throw new Error(`${frame.type} frame in command mode requires request object`);
}

function emitTextFrame(
  emit: (type: string, fields?: object) => void,
  type: "stdout" | "stderr",
  chunk: Buffer,
) {
  emit(type, { text: chunk.toString("utf8") });
}

function emitOutputFrame(
  emit: (type: string, fields?: object) => void,
  source: "stdout" | "stderr",
  chunk: Buffer,
) {
  emit("output", { source, text: chunk.toString("utf8") });
}

const efforts = new Set(["low", "medium", "high", "xhigh", "max"]);

/**
 * Read the optional reasoning effort from a start frame.
 *
 * The daemon does not send it yet: prompt-attach builds its start frame from
 * execution.AgentConfig, which carries no effort, and no agent definition
 * field feeds one. `agent-compose-runtime prompt --effort` remains the only
 * producer, so this reader exists for the frame protocol, not for a live path.
 */
function effortField(frame: StreamFrame): "low" | "medium" | "high" | "xhigh" | "max" | undefined {
  const value = stringField(frame, "effort") ?? "";
  return efforts.has(value) ? value as "low" | "medium" | "high" | "xhigh" | "max" : undefined;
}

/**
 * Read the optional skill names from a start frame.
 *
 * The daemon sends the names sandbox preparation published for the agent, the
 * same ones a one-shot run passes as --skill, but only for the providers whose
 * runner loads nothing without them (pi, dsh). Absent otherwise, when the
 * agent declares no skills, or when the daemon predates the field.
 */
function skillsField(frame: StreamFrame): string[] | undefined {
  const value = frame.skills;
  if (!Array.isArray(value)) {
    return undefined;
  }
  const names = value.filter((entry): entry is string => typeof entry === "string" && entry.trim() !== "");
  return names.length > 0 ? names : undefined;
}

function stringField(frame: StreamFrame, field: string): string | undefined {
  const value = frame[field];
  return typeof value === "string" ? value : undefined;
}

function messageText(frame: StreamFrame): string {
  if (typeof frame.message === "string") {
    return frame.message;
  }
  if (typeof frame.text === "string") {
    return frame.text;
  }
  throw new Error("human_message frame requires message");
}

function structuredError(error: unknown, inputSeq?: number): Record<string, unknown> {
  const record: Record<string, unknown> = {
    code: error instanceof EntrypointFailedError ? error.code : "runtime_stream_error",
    message: error instanceof Error ? error.message : String(error),
  };
  if (inputSeq !== undefined) {
    record.inputSeq = inputSeq;
  }
  if (error instanceof UnsupportedProviderError) {
    record.code = error.code;
    record.provider = error.provider;
  }
  return record;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
