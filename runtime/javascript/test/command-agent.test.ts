import { describe, expect, it } from "vitest";
import { CommandAgentDecoder, COMMAND_AGENT_PREFIX } from "../src/command-agent.js";

describe("command agent control records", () => {
  it("preserves ordinary bytes and JSON across every byte split", () => {
    const frame = { v: 1, seq: 0, invocationId: "a", type: "started", prompt: "你好" };
    const plain = 'before你好{"v":1,"type":"result"}';
    const wire = Buffer.from(plain + COMMAND_AGENT_PREFIX + JSON.stringify(frame) + "\n" + "after");
    for (let split = 0; split <= wire.length; split++) {
      const chunks: Buffer[] = [];
      const frames: unknown[] = [];
      const decoder = new CommandAgentDecoder((chunk) => chunks.push(chunk), (item) => frames.push(item));
      decoder.push(wire.subarray(0, split));
      decoder.push(wire.subarray(split));
      decoder.finish();
      expect(Buffer.concat(chunks).toString("utf8")).toBe(plain + "after");
      expect(frames).toEqual([frame]);
    }
  });

  it.each([
    '{"v":2,"seq":0,"invocationId":"a","type":"started"}\n',
    '{"v":1,"seq":0,"type":"started"}\n',
    "not json\n", "{", "x".repeat((8 << 20) + 1),
    "x".repeat((8 << 20) + 1) + "\n",
  ])("drops invalid or incomplete marked data", (payload) => {
    const output: Buffer[] = [];
    const invalid: string[] = [];
    const decoder = new CommandAgentDecoder((chunk) => output.push(chunk), () => { throw new Error("decoded invalid data"); }, (reason) => invalid.push(reason));
    decoder.push(Buffer.from(COMMAND_AGENT_PREFIX + payload));
    decoder.finish();
    expect(invalid).toHaveLength(1);
    expect(output).toEqual([]);
  });

  it("recovers the record whose marker appears inside an interleaved one", () => {
    const a = COMMAND_AGENT_PREFIX + '{"v":1,"seq":1,"invocationId":"a","type":"agent_event","event":{"kind":"text_delta","text":"aaaa';
    const b = { v: 1, seq: 1, invocationId: "b", type: "agent_event", event: { kind: "text_delta", text: "bbbb" } };
    const output: Buffer[] = [];
    const frames: unknown[] = [];
    const invalid: string[] = [];
    const decoder = new CommandAgentDecoder((chunk) => output.push(chunk), (frame) => frames.push(frame), (reason) => invalid.push(reason));
    decoder.push(Buffer.from(a + COMMAND_AGENT_PREFIX + JSON.stringify(b) + "\n" + 'aaaa"}}\nplain\n'));
    decoder.finish();
    expect(invalid).toHaveLength(1);
    expect(frames).toEqual([b]);
    expect(Buffer.concat(output).toString("utf8")).toBe('aaaa"}}\nplain\n');
  });

  it.each(["\x1e", COMMAND_AGENT_PREFIX.slice(0, -1)])("flushes a trailing marker prefix as output", (tail) => {
    const output: Buffer[] = [];
    const decoder = new CommandAgentDecoder((chunk) => output.push(chunk), () => { throw new Error("not a frame"); });
    decoder.push(Buffer.from("x" + tail));
    decoder.finish();
    expect(Buffer.concat(output).toString("utf8")).toBe("x" + tail);
  });
});
