import fs from "node:fs/promises";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { runRuntimeCommand } from "../src/command.js";
import { COMMAND_AGENT_PREFIX } from "../src/command-agent.js";
import { withTempSession } from "./helpers.js";

describe("SDK events inside shell/exec", () => {
  it.each(["shell", "exec"] as const)("separates events before %s result and artifact capture", async (mode) => {
    await withTempSession(async (root) => {
      const script = path.join(root, "child.cjs");
      const frames = [
        { v: 1, seq: 0, invocationId: "a1", type: "started", prompt: "first" },
        { v: 1, seq: 1, invocationId: "a1", type: "agent_event", event: { kind: "text_delta", text: "answer" } },
        { v: 1, seq: 2, invocationId: "a1", type: "agent_turn_completed", finalText: "answer" },
        { v: 1, seq: 0, invocationId: "a2", type: "started", prompt: "second" },
      ];
      await fs.writeFile(script, `
        if (process.env.AGENT_COMPOSE_COMMAND_AGENT_EVENTS !== '1') process.exit(8);
        process.stdout.write('{"v":1,"type":"result"}');
        process.stderr.write('plain error without newline');
        for (const frame of ${JSON.stringify(frames)}) {
          process.stderr.write(${JSON.stringify(COMMAND_AGENT_PREFIX)} + JSON.stringify(frame) + '\\n');
        }
        process.stdout.write('shell continued');
      `);
      const received: unknown[] = [];
      const result = await runRuntimeCommand({
        request: { mode, command: process.execPath, args: [script], script: '"' + process.execPath + '" "' + script + '"', agentEvents: true },
        artifactDir: path.join(root, "artifacts"), workspace: root,
        onAgentFrame: (frame) => received.push(frame),
      });
      expect(result.success).toBe(true);
      expect(result.stdout).toBe('{"v":1,"type":"result"}shell continued');
      expect(result.stderr).toBe("plain error without newline");
      expect(result.output).not.toContain(COMMAND_AGENT_PREFIX);
      expect(received).toEqual(frames);
      for (const name of ["stdout", "stderr", "output", "result"] as const) {
        expect(await fs.readFile(result.artifacts[name], "utf8")).not.toContain("invocationId");
      }
    });
  });

  it("drops a torn record without failing the command", async () => {
    await withTempSession(async (root) => {
      const result = await runRuntimeCommand({
        request: { mode: "exec", command: process.execPath, args: ["-e", `process.stderr.write(${JSON.stringify(COMMAND_AGENT_PREFIX + "{")})`], agentEvents: true },
        artifactDir: path.join(root, "artifacts"), workspace: root, onAgentFrame: () => {},
      });
      expect(result).toMatchObject({ success: true, exitCode: 0, stderr: "" });
    });
  });

  it("keeps the command's outcome when SDK processes write records concurrently", async () => {
    await withTempSession(async (root) => {
      // Records well above PIPE_BUF from two processes can interleave on the
      // shared stderr pipe; whether or not they do, the exit code decides.
      const writer = path.join(root, "writer.cjs");
      await fs.writeFile(writer, `
        const id = process.argv[2];
        const text = id.repeat(64 * 1024);
        process.stderr.write(${JSON.stringify(COMMAND_AGENT_PREFIX)} + JSON.stringify({ v: 1, seq: 0, invocationId: id, type: "started", prompt: id }) + "\\n");
        for (let seq = 1; seq <= 20; seq++) {
          process.stderr.write(${JSON.stringify(COMMAND_AGENT_PREFIX)} + JSON.stringify({ v: 1, seq, invocationId: id, type: "agent_event", event: { kind: "text_delta", text } }) + "\\n");
        }
      `);
      const node = JSON.stringify(process.execPath);
      const received: Array<{ invocationId: string }> = [];
      const result = await runRuntimeCommand({
        request: { mode: "shell", script: `${node} ${JSON.stringify(writer)} a & ${node} ${JSON.stringify(writer)} b & wait; printf done`, agentEvents: true },
        artifactDir: path.join(root, "artifacts"), workspace: root,
        onAgentFrame: (frame) => received.push(frame),
      });
      expect(result).toMatchObject({ success: true, exitCode: 0, stdout: "done" });
      expect(result.stderr).not.toContain("agent protocol error");
      expect(received.every((frame) => frame.invocationId === "a" || frame.invocationId === "b")).toBe(true);
    });
  });

  it("allows a shell to catch an agent failure and continue successfully", async () => {
    await withTempSession(async (root) => {
      const frames = [
        { v: 1, seq: 0, invocationId: "failed-agent", type: "started", prompt: "try" },
        { v: 1, seq: 1, invocationId: "failed-agent", type: "error", code: "sdk_agent_failed", message: "agent failed" },
      ];
      const received: unknown[] = [];
      const result = await runRuntimeCommand({
        request: {
          mode: "exec", command: process.execPath, agentEvents: true,
          args: ["-e", `for (const frame of ${JSON.stringify(frames)}) process.stderr.write(${JSON.stringify(COMMAND_AGENT_PREFIX)} + JSON.stringify(frame) + '\\n'); process.stdout.write('recovered');`],
        },
        artifactDir: path.join(root, "artifacts"), workspace: root,
        onAgentFrame: (frame) => received.push(frame),
      });
      expect(received).toEqual(frames);
      expect(result).toMatchObject({ success: true, exitCode: 0, stdout: "recovered", stderr: "", output: "recovered" });
    });
  });
});
