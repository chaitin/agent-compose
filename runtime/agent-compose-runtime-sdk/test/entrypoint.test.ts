import { spawn } from "node:child_process";
import fs from "node:fs/promises";
import path from "node:path";
import process from "node:process";
import type { Readable } from "node:stream";
import { describe, expect, it } from "vitest";
import { runtime } from "../src/index.js";
import { captureStdio, withTempDir } from "./helpers.js";

describe("entrypoint helpers", () => {
  it("reads turn input from AGENT_COMPOSE_TURN_INPUT and reports isEntrypoint", async () => {
    await withTempDir(async (root) => {
      const saved = process.env.AGENT_COMPOSE_TURN_INPUT;
      delete process.env.AGENT_COMPOSE_TURN_INPUT;
      try {
        expect(runtime.isEntrypoint()).toBe(false);
        await expect(runtime.input()).rejects.toThrow("only available inside an agent entrypoint");

        const turnFile = path.join(root, "input.json");
        await fs.writeFile(turnFile, JSON.stringify({
          version: 1,
          turnIndex: 0,
          prompt: "review pkg/runs",
          files: [{ name: "notes.txt", path: "/workspace/.agent-compose/uploads/r/turn-0/notes.txt" }],
          effectiveConfig: { provider: "claude", model: "claude-sonnet", skills: ["code-review"] },
        }), "utf8");
        process.env.AGENT_COMPOSE_TURN_INPUT = turnFile;

        expect(runtime.isEntrypoint()).toBe(true);
        const turn = await runtime.input();
        expect(turn.prompt).toBe("review pkg/runs");
        expect(turn.files).toHaveLength(1);
        expect(turn.effectiveConfig?.provider).toBe("claude");
      } finally {
        restoreEnv("AGENT_COMPOSE_TURN_INPUT", saved);
      }
    });
  });

  it("persists and deletes JSON values in entrypoint state", async () => {
    await withTempDir(async (root) => {
      const saved = process.env.STATE_ROOT;
      process.env.STATE_ROOT = path.join(root, "state");
      try {
        const keys = ["plan", "approval", "../report", "__proto__"];
        await Promise.all(keys.map((key) => runtime.state.set(key, key)));
        expect(await Promise.all(keys.map((key) => runtime.state.get(key)))).toEqual(keys);
        expect(await runtime.state.get("missing")).toBeUndefined();
        await runtime.state.set("flow", { step: "confirm", count: 2 });
        expect(await runtime.state.get("flow")).toEqual({ step: "confirm", count: 2 });
        await runtime.state.delete("flow");
        expect(await runtime.state.get("flow")).toBeUndefined();
        await expect(runtime.state.set("bad", undefined)).rejects.toThrow("JSON value");
      } finally {
        restoreEnv("STATE_ROOT", saved);
      }
    });
  });

  it("writes progress and reply to control fd 3 inside an entrypoint", async () => {
    await withTempDir(async (root) => {
      const script = path.join(root, "entry.mjs");
      const entryModule = path.resolve(process.cwd(), "dist", "esm", "index.js");
      await fs.writeFile(script, [
        `import { runtime } from ${JSON.stringify(entryModule)};`,
        `runtime.progress("plan", "selecting workflow", { count: 2 });`,
        `runtime.reply("done", { json: { ok: true } });`,
      ].join("\n"), "utf8");

      const child = spawn(process.execPath, [script], {
        env: { ...process.env, AGENT_COMPOSE_ENTRYPOINT_CONTROL_FD: "3" },
        stdio: ["ignore", "pipe", "pipe", "pipe"],
      });
      let control = "";
      (child.stdio[3] as Readable).on("data", (chunk: Buffer) => { control += chunk.toString("utf8"); });
      const code = await new Promise<number | null>((resolve, reject) => {
        child.once("error", reject);
        child.once("close", resolve);
      });
      expect(code).toBe(0);
      const records = control.trim().split("\n").map((line) => JSON.parse(line));
      expect(records).toEqual([
        { type: "progress", phase: "plan", message: "selecting workflow", detail: { count: 2 } },
        { type: "reply", text: "done", json: { ok: true } },
      ]);
    });
  });

  it("falls back to stderr and stdout outside an entrypoint", () => {
    const saved = process.env.AGENT_COMPOSE_ENTRYPOINT_CONTROL_FD;
    delete process.env.AGENT_COMPOSE_ENTRYPOINT_CONTROL_FD;
    const stdio = captureStdio();
    try {
      runtime.progress("check", "running");
      runtime.reply("hello");
    } finally {
      stdio.restore();
      restoreEnv("AGENT_COMPOSE_ENTRYPOINT_CONTROL_FD", saved);
    }
    expect(stdio.stderr).toContain("[check] running\n");
    expect(stdio.stdout).toContain("hello\n");
  });

  it("inherits effectiveConfig and isolates sessionRoot for runtime.agent inside an entrypoint only", async () => {
    await withTempDir(async (root) => {
      const binDir = path.join(root, "bin");
      await fs.mkdir(binDir, { recursive: true });
      const argsLog = path.join(root, "args.jsonl");
      const fakeBin = path.join(binDir, "agent-compose-runtime");
      await fs.writeFile(fakeBin, [
        `#!${process.execPath}`,
        `const fs = require("node:fs");`,
        `fs.appendFileSync(${JSON.stringify(argsLog)}, JSON.stringify(process.argv.slice(2)) + "\\n");`,
        `const sub = process.argv[2];`,
        `if (sub === "workflow") {`,
        `  process.stdout.write("__WORKFLOW_RESULT__" + JSON.stringify({ runId: "r1", status: "completed", meta: { name: "w", description: "d" }, result: "ok", phases: [], logs: [], agents: [], agentCount: 0, durationMs: 1 }) + "\\n");`,
        `} else {`,
        `  process.stdout.write("__AGENT_RESULT__" + JSON.stringify({ provider: "claude", threadId: "t1", stopReason: "completed", finalText: "ok", transcript: "", stderr: "" }) + "\\n");`,
        `}`,
      ].join("\n"), "utf8");
      await fs.chmod(fakeBin, 0o755);

      const workflowPath = path.join(root, "w.js");
      await fs.writeFile(workflowPath, `export const meta = { name: "w", description: "d" }; return "ok";`, "utf8");

      const turnFile = path.join(root, "turn.json");
      await fs.writeFile(turnFile, JSON.stringify({
        version: 1,
        turnIndex: 0,
        prompt: "hi",
        files: [],
        effectiveConfig: { provider: "claude", model: "claude-opus", skills: ["review", "deploy"] },
      }), "utf8");

      const savedPath = process.env.PATH;
      const savedTurn = process.env.AGENT_COMPOSE_TURN_INPUT;
      process.env.PATH = `${binDir}${path.delimiter}${savedPath ?? ""}`;
      delete process.env.AGENT_COMPOSE_TURN_INPUT;
      try {
        // Outside entrypoint: default provider=codex, no --session-root, no --model.
        await runtime.agent("outside", { stateRoot: path.join(root, "state"), workspace: root, home: root });

        // Inside entrypoint: inherits provider/model/skills and isolates --session-root.
        process.env.AGENT_COMPOSE_TURN_INPUT = turnFile;
        const turn = await runtime.input();
        turn.effectiveConfig!.model = "changed by caller";
        await fs.unlink(turnFile); // Nested calls must use the original turn snapshot.
        await runtime.agent("inside-auto", { stateRoot: path.join(root, "state"), workspace: root, home: root });
        await runtime.agent("inside-keyed", { stateRoot: path.join(root, "state"), workspace: root, home: root, sessionKey: "reviewer" });
        await runtime.agent("inside-override", { stateRoot: path.join(root, "state"), workspace: root, home: root, provider: "pi" });
        await runtime.workflowFile(workflowPath, { stateRoot: path.join(root, "state"), workspace: root, home: root });

        await expect(runtime.agent("bad-key", { sessionKey: "../escape" })).rejects.toThrow("sessionKey");
      } finally {
        restoreEnv("PATH", savedPath);
        restoreEnv("AGENT_COMPOSE_TURN_INPUT", savedTurn);
      }

      const calls = (await fs.readFile(argsLog, "utf8")).trim().split("\n").map((line) => JSON.parse(line) as string[]);
      expect(calls).toHaveLength(5);

      // Call 0: outside entrypoint
      expect(calls[0]).toContain("codex");
      expect(calls[0]).not.toContain("--session-root");
      expect(calls[0]).not.toContain("--model");

      // Call 1: inside entrypoint, automatic isolated session root
      expect(calls[1]).toContain("claude");
      expect(calls[1]).toContain("--model");
      expect(calls[1]).toContain("claude-opus");
      expect(calls[1]).toContain("--skill");
      expect(calls[1]).toContain("review");
      expect(calls[1]).toContain("deploy");
      const autoIdx = calls[1].indexOf("--session-root");
      expect(autoIdx).toBeGreaterThan(-1);
      expect(calls[1][autoIdx + 1]).toContain(path.join(root, "state", "sdk-sessions"));

      // Call 2: inside entrypoint, explicit sessionKey
      const keyedIdx = calls[2].indexOf("--session-root");
      expect(calls[2][keyedIdx + 1]).toBe(path.join(root, "state", "sdk-sessions", "reviewer"));

      // Call 3: explicit provider override does not inherit claude's model or skills
      expect(calls[3]).toContain("pi");
      expect(calls[3]).not.toContain("claude-opus");
      expect(calls[3]).not.toContain("--skill");

      // Call 4: workflowFile inherits provider and model
      expect(calls[4][0]).toBe("workflow");
      expect(calls[4]).toContain("claude");
      expect(calls[4]).toContain("--model");
      expect(calls[4]).toContain("claude-opus");
      expect(calls[4].slice(calls[4].indexOf("--skill"), calls[4].indexOf("--skill") + 4)).toEqual(["--skill", "review", "--skill", "deploy"]);
    });
  });
});

function restoreEnv(name: string, value: string | undefined): void {
  if (value === undefined) {
    delete process.env[name];
  } else {
    process.env[name] = value;
  }
}
