import crypto from "node:crypto";
import { StringDecoder } from "node:string_decoder";
import { paths } from "./env.js";
import { runProcess } from "./exec.js";
import type { RuntimeAgentOptions, RuntimeAgentResult } from "./agent.js";

// Shared wire contract with runtime/javascript/src/command-agent.ts. The record
// separator works even after ordinary stderr that did not end in a newline.
const PREFIX = "\x1e__AC_AGENT_FRAME__";
const MAX_FRAME_BYTES = 8 << 20;

export function commandAgentEventsEnabled(): boolean {
  return process.env.AGENT_COMPOSE_COMMAND_AGENT_EVENTS === "1";
}

/** Stream protocol without retaining the entire event history in the SDK. */
export async function runStreamingAgent(
  prompt: string, provider: string, args: string[], options: RuntimeAgentOptions,
): Promise<Partial<RuntimeAgentResult>> {
  const invocationId = crypto.randomUUID();
  let seq = 0;
  const emit = (type: string, fields: object = {}) => {
    const line = JSON.stringify({ ...fields, v: 1, invocationId, seq, type });
    // Take a sequence number only for a frame that is written, so the error
    // frame after a rejected one stays in order for the daemon.
    if (Buffer.byteLength(line) > MAX_FRAME_BYTES) throw new Error("agent frame exceeds size limit");
    seq++;
    process.stderr.write(`${PREFIX}${line}\n`);
  };
  const decoder = new StringDecoder("utf8");
  let pending = "";
  let result: Partial<RuntimeAgentResult> | undefined;
  let terminal = false;
  let lastSeq = -1;
  const onLine = (line: string) => {
    if (!line.trim()) return;
    if (Buffer.byteLength(line) > MAX_FRAME_BYTES) throw new Error("agent frame exceeds size limit");
    // Older guests ignore the frames environment option. Their final result
    // remains usable, but cannot provide streamed tool history.
    const legacy = line.startsWith("__AGENT_RESULT__");
    const frame = JSON.parse(legacy ? line.slice("__AGENT_RESULT__".length) : line);
    if (!frame || typeof frame !== "object" || Array.isArray(frame)) throw new Error("invalid agent frame");
    if (legacy) {
      result = frame;
      if (!terminal) emit("agent_turn_completed", frame);
      terminal = true;
      return;
    }
    if (frame.v !== 1 || !Number.isSafeInteger(frame.seq) || frame.seq !== lastSeq + 1) {
      throw new Error("invalid agent frame version or sequence");
    }
    lastSeq = frame.seq;
    switch (frame.type) {
      case "started": break; // The SDK already supplied the prompt and ID.
      case "agent_event":
        if (terminal || !frame.event || typeof frame.event !== "object" || Array.isArray(frame.event)) {
          throw new Error("invalid agent event frame");
        }
        emit("agent_event", { event: frame.event });
        break;
      case "agent_turn_completed":
      case "result":
        result = frame;
        if (!terminal) emit("agent_turn_completed", frame);
        terminal = true;
        break;
      case "error": throw new Error(String(frame.message || "agent runtime failed"));
      default: throw new Error(`unsupported agent frame type ${frame.type}`);
    }
  };
  emit("started", { provider, prompt });
  try {
    const child = await runProcess("agent-compose-runtime", args, {
      cwd: options.workspace ?? paths.workspace,
      env: { AGENT_COMPOSE_RUNTIME_OUTPUT: "frames" },
      timeoutMs: options.timeoutMs, captureStdout: false, forwardStderr: true,
      onStdout(chunk) {
        pending += decoder.write(chunk);
        let newline: number;
        while ((newline = pending.indexOf("\n")) >= 0) {
          onLine(pending.slice(0, newline));
          pending = pending.slice(newline + 1);
        }
        if (Buffer.byteLength(pending) > MAX_FRAME_BYTES) throw new Error("agent frame exceeds size limit");
      },
    });
    pending += decoder.end();
    if (pending) onLine(pending);
    if (child.exitCode !== 0) throw new Error(`agent runtime exited with code ${child.exitCode}`);
    if (!result) throw new Error("agent runtime did not emit a result");
    return { ...result, stderr: result.stderr ?? child.stderr.text };
  } catch (error) {
    emit("error", { code: "sdk_agent_failed", message: error instanceof Error ? error.message : String(error) });
    throw error;
  }
}
