import { decodeFrame, type StreamFrame } from "./frame.js";

// Shared wire contract with the runtime SDK's agent-stream.ts and the daemon's
// execution/command_agent.go. Unmarked JSON is always ordinary process output.
export const COMMAND_AGENT_PREFIX = "\x1e__AC_AGENT_FRAME__";
const prefix = Buffer.from(COMMAND_AGENT_PREFIX);
const maxFrameBytes = 8 << 20;

export interface CommandAgentFrame extends StreamFrame {
  invocationId: string;
}

function decodeCommandAgentFrame(line: Buffer): CommandAgentFrame {
  if (line.length > maxFrameBytes) throw new Error("command agent frame exceeds size limit");
  const frame = decodeFrame(line.toString("utf8"));
  if (typeof frame.invocationId !== "string" || !frame.invocationId.trim() || frame.invocationId.length > 128) {
    throw new Error("command agent frame requires an invocationId");
  }
  if (!["started", "agent_event", "agent_turn_completed", "error"].includes(frame.type)) {
    throw new Error(`unsupported command agent frame type ${frame.type}`);
  }
  if (frame.type === "agent_event" && (!frame.event || typeof frame.event !== "object" || Array.isArray(frame.event))) {
    throw new Error("command agent frame requires an event object");
  }
  return frame as CommandAgentFrame;
}

/**
 * Demultiplex the SDK's reserved records before capturing command stderr.
 *
 * A damaged record is dropped and reported through onInvalid rather than
 * failing the command: records from several processes sharing one stderr can
 * interleave, and before agent events existed that only produced mixed text.
 * The daemon notices the resulting sequence gaps and records the loss.
 */
export class CommandAgentDecoder {
  private pending = Buffer.alloc(0);
  private inFrame = false;
  // Skips the rest of an oversized record up to its newline.
  private discard = false;

  constructor(
    private readonly onOutput: (chunk: Buffer) => void,
    private readonly onFrame: (frame: CommandAgentFrame) => void,
    private readonly onInvalid: (reason: string) => void = () => {},
  ) {}

  push(chunk: Buffer): void {
    this.pending = Buffer.concat([this.pending, chunk]);
    for (;;) {
      if (this.inFrame) {
        const newline = this.pending.indexOf(10);
        if (newline < 0) {
          if (!this.discard && this.pending.length > maxFrameBytes) {
            this.discard = true;
            this.onInvalid("command agent frame exceeds size limit");
          }
          if (this.discard) this.pending = Buffer.alloc(0);
          return;
        }
        const line = this.pending.subarray(0, newline);
        if (this.discard) {
          this.pending = this.pending.subarray(newline + 1);
          this.inFrame = this.discard = false;
          continue;
        }
        // Another record's marker inside this line means two writers
        // interleaved: drop the damaged head and decode from that marker.
        const inner = line.indexOf(prefix);
        if (inner >= 0) {
          this.pending = this.pending.subarray(inner);
          this.inFrame = false;
          this.onInvalid("interleaved command agent frame");
          continue;
        }
        this.pending = this.pending.subarray(newline + 1);
        this.inFrame = false;
        let frame: CommandAgentFrame;
        try {
          frame = decodeCommandAgentFrame(line);
        } catch (error) {
          this.onInvalid(error instanceof Error ? error.message : String(error));
          continue;
        }
        this.onFrame(frame);
      } else {
        const start = this.pending.indexOf(prefix);
        if (start >= 0) {
          if (start) this.onOutput(this.pending.subarray(0, start));
          this.pending = this.pending.subarray(start + prefix.length);
          this.inFrame = true;
          continue;
        }
        // Retain only a suffix that could be a split protocol marker. All
        // other bytes, including partial UTF-8, remain byte-for-byte output.
        let held = Math.min(this.pending.length, prefix.length - 1);
        while (held && !this.pending.subarray(this.pending.length - held).equals(prefix.subarray(0, held))) held--;
        const plain = this.pending.length - held;
        if (plain) this.onOutput(this.pending.subarray(0, plain));
        this.pending = this.pending.subarray(plain);
        return;
      }
    }
  }

  finish(): void {
    if (this.inFrame) {
      // A torn control record is dropped, not leaked into returned stderr.
      const reported = this.discard;
      this.pending = Buffer.alloc(0);
      this.inFrame = this.discard = false;
      if (!reported) this.onInvalid("incomplete command agent frame");
      return;
    }
    // Bytes held only because they might begin the marker are ordinary
    // output, e.g. stderr that ends with a record separator.
    if (this.pending.length) {
      const held = this.pending;
      this.pending = Buffer.alloc(0);
      this.onOutput(held);
    }
  }
}
