import { afterEach, describe, expect, it, vi } from "vitest";
import fs from "node:fs/promises";
import path from "node:path";
import { ClaudeRunner } from "../src/runners/claude.js";
import { CodexRunner } from "../src/runners/codex.js";
import { OpenCodeRunner } from "../src/runners/opencode.js";
import { TranscriptWriter } from "../src/transcript.js";
import { normalizeAgentOptions } from "../src/workflow/agent-invocation.js";
import { captureStdio, runnerOptions, withTempSession } from "./helpers.js";

afterEach(() => {
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
});

describe("CodexRunner", () => {
  it("maps off to none without changing the public level", async () => {
    await withTempSession(async (root) => {
      const runner = new CodexRunner({ ...runnerOptions(root), effort: "off" });
      expect(runner.threadOptions().modelReasoningEffort).toBe("none");
    });
  });

  it.each(["low", "medium", "high", "xhigh", "max"] as const)("passes %s to the SDK unchanged", async (effort) => {
    await withTempSession(async (root) => {
      const options = normalizeAgentOptions({ effort }, "codex");
      const runner = new CodexRunner({ ...runnerOptions(root, ""), effort: options.effort });
      expect(runner.threadOptions().modelReasoningEffort).toBe(effort);
    });
  });

  it("exposes Codex thread options without constructor-only config", async () => {
    await withTempSession(async (root) => {
      const systemContext = "## MPI Catalog\n\ncatalog body";
      const runner = new CodexRunner(runnerOptions(root, systemContext));

      const threadOptions = runner.threadOptions();

      expect(threadOptions.additionalDirectories).toEqual([
        `${root}/state`,
        `${root}/home`,
        `${root}/runtime`,
      ]);
      expect(threadOptions).not.toHaveProperty("config");
      expect(threadOptions).not.toHaveProperty("modelReasoningEffort");
    });
  });

  it("translates common events into transcript and final text", async () => {
    await withTempSession(async (root) => {
      const runner = new CodexRunner(runnerOptions(root));
      const result = {
        provider: "codex" as const,
        threadId: "",
        stopReason: "completed",
        finalText: "",
        finalTextSource: "none" as const,
        transcript: "",
        stderr: "",
      };
      const stdio = captureStdio();
      try {
        runner.handleEvent({ type: "thread.started", thread_id: "thread-1" }, result);
        runner.handleEvent({ type: "item.updated", item: { id: "m1", type: "agent_message", text: "hello" } }, result);
        runner.handleEvent({ type: "item.completed", item: { id: "m1", type: "agent_message", text: "hello!" } }, result);
        runner.handleEvent({ type: "item.updated", item: { id: "r1", type: "reasoning", text: " because" } }, result);
        runner.handleEvent({
          type: "item.updated",
          item: { id: "cmd", type: "command_execution", command: "pwd", aggregated_output: "/work\n" },
        }, result);
        runner.handleEvent({
          type: "item.updated",
          item: { id: "cmd", type: "command_execution", command: "pwd", aggregated_output: "/work\nnext\n" },
        }, result);
        runner.handleEvent({
          type: "item.completed",
          item: { id: "fc", type: "file_change", changes: [{ kind: "edit", path: "a.ts" }] },
        }, result);
        runner.handleEvent({
          type: "item.completed",
          item: {
            id: "mcp",
            type: "mcp_tool_call",
            server: "srv",
            tool: "lookup",
            arguments: { query: "docs" },
            status: "completed",
            result: { text: "mcp result" },
          },
        }, result);
        runner.handleEvent({
          type: "item.completed",
          item: { id: "mcp2", type: "mcp_tool_call", server: "srv", tool: "lookup", status: "failed", error: { message: "mcp failed" } },
        }, result);
        runner.handleEvent({
          type: "item.updated",
          item: { id: "todo", type: "todo_list", items: [{ text: "one", completed: true }, { text: "two", completed: false }] },
        }, result);
        runner.handleEvent({ type: "item.completed", item: { id: "err", type: "error", message: "item bad" } }, result);
        runner.handleEvent({ type: "item.completed", item: { id: "unknown", type: "new_type" } }, result);
        runner.handleEvent({ type: "item.completed" }, result);
        runner.handleEvent({ type: "item.started", item: { id: "ws", type: "web_search" } }, result);
        runner.handleEvent({ type: "item.completed", item: { id: "ws", type: "web_search", action: { query: "docs" } } }, result);
      } finally {
        stdio.restore();
      }

      expect(result.threadId).toBe("thread-1");
      expect(result.finalText).toBe("hello!");
      expect(result.finalTextSource).toBe("provider_message");
      expect(stdio.stderr).toContain("hello");
      expect(stdio.stderr).toContain("$ pwd");
      expect(stdio.stderr).toContain("[file_change]");
      expect(stdio.stderr).toContain("edit: a.ts");
      expect(stdio.stderr).toContain("[mcp:srv/lookup]");
      expect(stdio.stderr).toContain("\"query\": \"docs\"");
      expect(stdio.stderr).toContain("mcp result");
      expect(stdio.stderr).toContain("[mcp:srv/lookup]\n{\n  \"query\": \"docs\"\n}\nmcp result");
      expect(stdio.stderr).toContain("mcp failed");
      expect(stdio.stderr).toContain("[todo]");
      expect(stdio.stderr).toContain("[x] one");
      expect(stdio.stderr).toContain("item bad");
      expect(stdio.stderr).toContain("[web_search] docs");
      expect(stdio.stderr).not.toContain("[web_search] \n");
    });
  });

  it("skips duplicate and empty Codex event payloads", async () => {
    await withTempSession(async (root) => {
      const runner = new CodexRunner(runnerOptions(root));
      const result = {
        provider: "codex" as const,
        threadId: "",
        stopReason: "completed",
        finalText: "",
        finalTextSource: "none" as const,
        transcript: "",
        stderr: "",
      };
      const stdio = captureStdio();
      try {
        runner.emitFileChange({ id: "empty", changes: [] });
        runner.emitFileChange({ id: "fc", changes: [{ kind: "create", path: "a" }] });
        runner.emitFileChange({ id: "fc", changes: [{ kind: "create", path: "a" }] });
        runner.emitMcp({ id: "mcp", server: "srv", tool: "tool", status: "completed", result: { text: "" } });
        runner.emitMcp({ id: "mcp", server: "srv", tool: "tool", status: "completed", result: { text: "ignored" } });
        runner.emitMcp({ id: "mcp2", server: "srv", tool: "tool", status: "failed", error: {} });
        runner.emitTodo({ id: "todo-empty", items: [] });
        runner.handleEvent({ type: "item.completed", item: { id: "msg", type: "agent_message", text: "" } }, result);
      } finally {
        stdio.restore();
      }

      expect(stdio.stderr.match(/\[file_change\]/g)).toHaveLength(1);
      expect(stdio.stderr).toContain("[mcp:srv/tool]");
      expect(result.finalText).toBe("");
    });
  });

  it("keeps the Codex web search marker when no query is exposed", async () => {
    await withTempSession(async (root) => {
      const runner = new CodexRunner(runnerOptions(root));
      const result = {
        provider: "codex" as const,
        threadId: "",
        stopReason: "completed",
        finalText: "",
        finalTextSource: "none" as const,
        transcript: "",
        stderr: "",
      };
      const stdio = captureStdio();
      try {
        runner.handleEvent({ type: "item.started", item: { id: "ws", type: "web_search" } }, result);
        runner.handleEvent({ type: "item.completed", item: { id: "ws", type: "web_search" } }, result);
      } finally {
        stdio.restore();
      }

      expect(stdio.stderr).toBe("\n[web_search] \n");
    });
  });

  it("throws turn failure messages", async () => {
    await withTempSession(async (root) => {
      const runner = new CodexRunner(runnerOptions(root));
      const result = {
        provider: "codex" as const,
        threadId: "",
        stopReason: "completed",
        finalText: "",
        finalTextSource: "none" as const,
        transcript: "",
        stderr: "",
      };

      expect(() => runner.handleEvent({ type: "turn.failed", error: { message: "bad" } }, result)).toThrow("bad");
      expect(() => runner.handleEvent({ type: "error", message: "fatal stream error" }, result)).toThrow("fatal stream error");
    });
  });

  it("normalizes Codex structured_output and fenced or prose-wrapped JSON when outputSchema is set", async () => {
    await withTempSession(async (root) => {
      const schema = { type: "object", properties: { a: { type: "number" } } };
      const stdio = captureStdio();
      try {
        const turnRunner = new CodexRunner({ ...runnerOptions(root), outputSchema: schema });
        const turnResult = {
          provider: "codex" as const,
          threadId: "",
          stopReason: "completed",
          finalText: "",
          finalTextSource: "none" as const,
          transcript: "",
          stderr: "",
        };
        turnRunner.handleEvent({ type: "item.completed", item: { id: "m1", type: "agent_message", text: "prose summary" } }, turnResult);
        turnRunner.handleEvent({ type: "turn.completed", structured_output: { a: 1, ok: true } }, turnResult);
        expect(turnResult.finalText).toBe("{\"a\":1,\"ok\":true}");
        expect(turnResult.finalTextSource).toBe("provider_message");

        const itemStructuredRunner = new CodexRunner({ ...runnerOptions(root), outputSchema: schema });
        const itemStructuredResult = { ...turnResult, finalText: "", finalTextSource: "none" as const };
        itemStructuredRunner.handleEvent({
          type: "item.completed",
          item: { id: "m2", type: "agent_message", text: "ignored prose", structured_output: { a: 2 } },
        }, itemStructuredResult);
        // Trailing prose without structured output must not clobber captured structured JSON.
        itemStructuredRunner.handleEvent({
          type: "item.completed",
          item: { id: "m3", type: "agent_message", text: "trailing commentary without json" },
        }, itemStructuredResult);
        expect(itemStructuredResult.finalText).toBe("{\"a\":2}");

        const fencedRunner = new CodexRunner({ ...runnerOptions(root), outputSchema: schema });
        const fencedResult = { ...turnResult, finalText: "", finalTextSource: "none" as const };
        fencedRunner.handleEvent({
          type: "item.completed",
          item: { id: "m4", type: "agent_message", text: "Here is the JSON:\n```json\n{\"a\": 3}\n```" },
        }, fencedResult);
        expect(fencedResult.finalText).toBe("{\"a\":3}");
      } finally {
        stdio.restore();
      }
    });
  });
});

describe("ClaudeRunner", () => {
  it("maps minimal to Claude Code's lowest effort", async () => {
    await withTempSession(async (root) => {
      const runner = new ClaudeRunner({ ...runnerOptions(root, "", "claude"), effort: "minimal" });
      expect(runner.queryOptions(null).effort).toBe("low");
    });
  });

  it("disables thinking instead of sending off as effort", async () => {
    await withTempSession(async (root) => {
      const runner = new ClaudeRunner({ ...runnerOptions(root, "", "claude"), effort: "off" });
      const options = runner.queryOptions(null);
      expect(options.thinking).toEqual({ type: "disabled" });
      expect(options).not.toHaveProperty("effort");
    });
  });

  it("sends explicit off only to the managed Claude endpoint", async () => {
    await withTempSession(async (root) => {
      const endpoint = "http://agent-compose:7410/api/runtime/sandboxes/sandbox/llm/anthropic";
      vi.stubEnv("AGENT_COMPOSE_SANDBOX_TOKEN", "managed-token");
      vi.stubEnv("LLM_API_ENDPOINT", endpoint);
      vi.stubEnv("ANTHROPIC_BASE_URL", endpoint);
      vi.stubEnv("ANTHROPIC_CUSTOM_HEADERS", "X-Example: keep");
      const base = runnerOptions(root, "", "claude");
      const headers = (effort?: "off" | "low") =>
        (new ClaudeRunner({ ...base, effort }).queryOptions(null).env as NodeJS.ProcessEnv).ANTHROPIC_CUSTOM_HEADERS;
      expect(headers()).toBe("X-Example: keep");
      expect(headers("low")).toBe("X-Example: keep");
      expect(headers("off")).toBe("X-Example: keep\nX-Agent-Compose-Reasoning: off");
      vi.stubEnv("ANTHROPIC_BASE_URL", "https://other.example.invalid");
      expect(headers("off")).toBe("X-Example: keep");
    });
  });

  it("bridges generic LLM settings into Claude SDK environment variables", async () => {
    await withTempSession(async (root) => {
      vi.stubEnv("LLM_API_KEY", "generic-key");
      vi.stubEnv("LLM_API_ENDPOINT", "https://llm.example.invalid");
      vi.stubEnv("ANTHROPIC_API_KEY", "");
      vi.stubEnv("ANTHROPIC_BASE_URL", "");
      const runner = new ClaudeRunner(runnerOptions(root));

      const env = runner.queryOptions(null).env as NodeJS.ProcessEnv;

      expect(env.ANTHROPIC_API_KEY).toBe("generic-key");
      expect(env.ANTHROPIC_BASE_URL).toBe("https://llm.example.invalid");
    });
  });

  it("keeps explicit Claude SDK environment variables over generic LLM settings", async () => {
    await withTempSession(async (root) => {
      vi.stubEnv("LLM_API_KEY", "generic-key");
      vi.stubEnv("LLM_API_ENDPOINT", "https://llm.example.invalid");
      vi.stubEnv("ANTHROPIC_API_KEY", "anthropic-key");
      vi.stubEnv("ANTHROPIC_BASE_URL", "https://anthropic.example.invalid");
      const runner = new ClaudeRunner(runnerOptions(root));

      const env = runner.queryOptions(null).env as NodeJS.ProcessEnv;

      expect(env.ANTHROPIC_API_KEY).toBe("anthropic-key");
      expect(env.ANTHROPIC_BASE_URL).toBe("https://anthropic.example.invalid");
    });
  });

  it("passes explicit Claude executable paths and bypass permissions for non-root users", async () => {
    await withTempSession(async (root) => {
      vi.stubEnv("CLAUDE_CODE_EXECUTABLE", "/custom/bin/claude");
      vi.spyOn(process, "getuid").mockReturnValue(501);
      const runner = new ClaudeRunner(runnerOptions(root));

      expect(runner.queryOptions(null)).toMatchObject({
        pathToClaudeCodeExecutable: "/custom/bin/claude",
        permissionMode: "bypassPermissions",
        allowDangerouslySkipPermissions: true,
      });
    });
  });

  it("passes executable paths and bypass permissions when running as root", async () => {
    await withTempSession(async (root) => {
      vi.stubEnv("CLAUDE_CODE_EXECUTABLE", "/usr/bin/claude");
      vi.spyOn(process, "getuid").mockReturnValue(0);
      const runner = new ClaudeRunner(runnerOptions(root));

      expect(runner.queryOptions(null)).toMatchObject({
        pathToClaudeCodeExecutable: "/usr/bin/claude",
        permissionMode: "bypassPermissions",
        allowDangerouslySkipPermissions: true,
      });
    });
  });

  it("appends system context and exposes runtime directory", async () => {
    await withTempSession(async (root) => {
      const systemContext = "## MPI Catalog\n\ncatalog body";
      const runner = new ClaudeRunner({ ...runnerOptions(root, systemContext), skills: ["pdf"] });

      const queryOptions = runner.queryOptions({
        provider: "claude",
        threadId: "existing-session",
      });

      expect(queryOptions.additionalDirectories).toEqual([
        `${root}/state`,
        `${root}/home`,
        `${root}/runtime`,
      ]);
      expect(queryOptions.systemPrompt).toEqual({
        type: "preset",
        preset: "claude_code",
        append: systemContext,
      });
      expect(queryOptions.resume).toBe("existing-session");
      expect(queryOptions.settingSources).toEqual(["user"]);
      expect(queryOptions.skills).toEqual(["pdf"]);
    });
  });

  it("flattens Claude MCP env and headers for SDK options", async () => {
    await withTempSession(async (root) => {
      const runner = new ClaudeRunner({
        ...runnerOptions(root, "", "claude"),
        mcpConfig: {
          localFs: {
            type: "local",
            command: "npx",
            args: ["-y", "server"],
            env: {
              TOKEN: { value: "secret", secret: true },
            },
          },
          docs: {
            type: "remote",
            transport: "http",
            url: "https://docs.example.invalid/mcp",
            headers: {
              Authorization: { value: "Bearer token", secret: true },
            },
          },
        },
      });

      expect(runner.queryOptions(null)).toMatchObject({
        strictMcpConfig: true,
        mcpServers: {
          localFs: {
            type: "stdio",
            command: "npx",
            args: ["-y", "server"],
            env: {
              TOKEN: "secret",
            },
          },
          docs: {
            type: "http",
            url: "https://docs.example.invalid/mcp",
            headers: {
              Authorization: "Bearer token",
            },
          },
        },
      });
    });
  });

  it("handles stream text and tool starts", async () => {
    await withTempSession(async (root) => {
      const runner = new ClaudeRunner(runnerOptions(root));
      const stdio = captureStdio();
      try {
        runner.handleStreamEvent({
          event: { type: "content_block_start", content_block: { name: "Edit" } },
        });
        runner.handleStreamEvent({
          event: { type: "content_block_delta", delta: { type: "text_delta", text: "answer" } },
        });
        runner.handleStreamEvent({
          event: { type: "content_block_delta", delta: { type: "thinking_delta", thinking: "thinking" } },
        });
      } finally {
        stdio.restore();
      }

      expect(stdio.stderr).toContain("[tool:Edit]");
      expect(stdio.stderr).toContain("answer");
      expect(stdio.stderr).toContain("thinking");
    });
  });

  it("prints Claude tool input after streamed JSON deltas complete", async () => {
    await withTempSession(async (root) => {
      const runner = new ClaudeRunner(runnerOptions(root));
      const stdio = captureStdio();
      try {
        runner.handleStreamEvent({
          event: { type: "content_block_start", index: 0, content_block: { type: "tool_use", name: "WebSearch", input: {} } },
        });
        runner.handleStreamEvent({
          event: { type: "content_block_delta", index: 0, delta: { type: "input_json_delta", partial_json: "{\"query\":" } },
        });
        runner.handleStreamEvent({
          event: { type: "content_block_delta", index: 0, delta: { type: "input_json_delta", partial_json: "\"baidu news\"}" } },
        });
        expect(stdio.stderr).not.toContain("[tool:WebSearch]");
        runner.handleStreamEvent({ event: { type: "content_block_stop", index: 0 } });
      } finally {
        stdio.restore();
      }

      expect(stdio.stderr).toContain("[tool:WebSearch]");
      expect(stdio.stderr).toContain("\"query\": \"baidu news\"");
      expect(stdio.stderr).not.toContain("{}");
    });
  });

  it("ignores unrelated Claude stream events", async () => {
    await withTempSession(async (root) => {
      const runner = new ClaudeRunner(runnerOptions(root));
      const stdio = captureStdio();
      try {
        runner.handleStreamEvent({});
        runner.handleStreamEvent({ event: { type: "content_block_start", content_block: {} } });
        runner.handleStreamEvent({ event: { type: "message_stop" } });
        runner.handleStreamEvent({ event: { type: "content_block_delta", delta: { type: "other" } } });
      } finally {
        stdio.restore();
      }
      expect(stdio.stderr).toBe("");
    });
  });
});

describe("OpenCodeRunner", () => {
  it("keeps native config and ignores effort when variant metadata cannot be read", async () => {
    await withTempSession(async (root) => {
      const file = path.join(root, "config.jsonc");
      vi.stubEnv("OPENCODE_CONFIG", file);
      await fs.writeFile(file, "{/* native config */}");
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), effort: "max" });
      expect((await runner.environment()).OPENCODE_CONFIG).toBe(file);
      expect(runner.buildArgs("hello", null)).not.toContain("--variant");
    });
  });

  it.each([
    ["off", undefined], ["max", "xhigh"], ["minimal", "minimal"],
  ] as const)("selects the declared variant for %s or omits it", async (effort, variant) => {
    await withTempSession(async (root) => {
      const file = path.join(root, "config.json");
      vi.stubEnv("OPENCODE_CONFIG", file);
      await fs.writeFile(file, JSON.stringify({ provider: { custom: { models: { m: { variants: { xhigh: {}, minimal: {} } } } } } }));
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), model: "custom/m", effort });
      await runner.environment();
      const args = runner.buildArgs("hello", null);
      if (variant === undefined) expect(args).not.toContain("--variant");
      else expect(args.slice(-2)).toEqual(["--variant", variant]);
      await runner.cleanupSkillsConfig();
    });
  });

  it.each([undefined, "", "  "])("uses the resolved model for the off variant when model is %j", async (model) => {
    await withTempSession(async (root) => {
      const file = path.join(root, "config.json");
      const resolved = "agent-compose/org/m";
      vi.stubEnv("OPENCODE_CONFIG", file);
      vi.stubEnv("AGENT_COMPOSE_RESOLVED_MODEL", resolved);
      await fs.writeFile(file, JSON.stringify({
        provider: { "agent-compose": { npm: "@ai-sdk/openai-compatible", models: { "org/m": {} } } },
      }));
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), model, effort: "off" });
      try {
        const env = await runner.environment();
        const config = JSON.parse(await fs.readFile(String(env.OPENCODE_CONFIG), "utf8"));
        expect(config.provider["agent-compose"].models["org/m"].variants.off).toEqual({ reasoningEffort: "none" });
        expect(runner.buildArgs("review", { provider: "opencode", threadId: "ses_1" }).slice(-6))
          .toEqual(["--model", resolved, "--variant", "off", "--session", "ses_1"]);
      } finally {
        await runner.cleanupSkillsConfig();
      }
    });
  });

  it.each(["@ai-sdk/anthropic", "@ai-sdk/openai-compatible"])("creates a private off variant for %s", async (npm) => {
    await withTempSession(async (root) => {
      const file = path.join(root, "config.json");
      vi.stubEnv("OPENCODE_CONFIG", file);
      const original = JSON.stringify({ provider: { "agent-compose": { npm, models: { "org/m": {} } } } });
      vi.stubEnv("AGENT_COMPOSE_RESOLVED_MODEL", "agent-compose/other");
      await fs.writeFile(file, original);
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), model: " agent-compose/org/m ", effort: "off" });
      const env = await runner.environment();
      const cfg = JSON.parse(await fs.readFile(String(env.OPENCODE_CONFIG), "utf8"));
      expect(cfg.provider["agent-compose"].models["org/m"].variants.off).toEqual(
        npm === "@ai-sdk/anthropic" ? { thinking: { type: "disabled" } } : { reasoningEffort: "none" });
      expect(await fs.readFile(file, "utf8")).toBe(original);
      await runner.cleanupSkillsConfig();
    });
  });

  it.each([
    ["@ai-sdk/anthropic", "claude-sonnet-4-6", "minimal", { thinking: { type: "adaptive" }, effort: "low" }],
    ["@ai-sdk/anthropic", "claude-opus-4-6", "xhigh", { thinking: { type: "adaptive" }, effort: "high" }],
    ["@ai-sdk/anthropic", "claude-4.7-opus", "xhigh", { thinking: { type: "adaptive" }, effort: "xhigh" }],
    ["@ai-sdk/anthropic", "us.anthropic.claude-opus-4-5-20251101-v1:0", "max", { effort: "high" }],
    ["@ai-sdk/anthropic", "org/claude-sonnet-4-5-20250929", "high", undefined],
    ["@ai-sdk/openai-compatible", "gpt-5", "minimal", { reasoningEffort: "minimal" }],
  ] as const)("maps %s %s effort %s to a supported variant", async (npm, model, effort, expected) => {
    await withTempSession(async (root) => {
      const file = path.join(root, "config.json");
      vi.stubEnv("OPENCODE_CONFIG", file);
      await fs.writeFile(file, JSON.stringify({ provider: { "agent-compose": { npm, models: { [model]: {} } } } }));
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), model: `agent-compose/${model}`, effort });
      try {
        const env = await runner.environment();
        const config = JSON.parse(await fs.readFile(String(env.OPENCODE_CONFIG), "utf8"));
        const entry = config.provider["agent-compose"].models[model];
        const args = runner.buildArgs("hello", null);
        if (expected) {
          expect(entry.variants).toEqual({ [effort]: expected });
          expect(args.slice(-2)).toEqual(["--variant", effort]);
        } else {
          expect(entry).not.toHaveProperty("variants");
          expect(args).not.toContain("--variant");
        }
      } finally {
        await runner.cleanupSkillsConfig();
      }
    });
  });

  it("passes the selected effort as a variant on resume", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), effort: "xhigh" });
      const args = runner.buildArgs("review", { provider: "opencode", threadId: "ses_1" });
      expect(args.slice(-4)).toEqual(["--variant", "xhigh", "--session", "ses_1"]);
    });
  });

  it("builds non-interactive args for fresh and resumed sessions", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner({
        ...runnerOptions(root, "be concise", "opencode"),
        model: "anthropic/claude-sonnet-4-5",
      });

      expect(runner.buildArgs("review", null)).toEqual([
        "run",
        "be concise\n\nreview",
        "--format",
        "json",
        "--dir",
        `${root}/workspace`,
        "--dangerously-skip-permissions",
        "--model",
        "anthropic/claude-sonnet-4-5",
      ]);
      expect(runner.buildArgs("review", { provider: "opencode", threadId: "ses_1" })).toContain("ses_1");
    });
  });

  it("keeps explicit OpenCode auto-update environment overrides", async () => {
    await withTempSession(async (root) => {
      vi.stubEnv("OPENCODE_DISABLE_AUTOUPDATE", "false");
      const runner = new OpenCodeRunner(runnerOptions(root, "", "opencode"));

      await expect(runner.environment()).resolves.toMatchObject({ OPENCODE_DISABLE_AUTOUPDATE: "false" });
    });
  });

  it("disables OpenCode model catalog fetch by default", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner(runnerOptions(root, "", "opencode"));

      await expect(runner.environment()).resolves.toMatchObject({ OPENCODE_DISABLE_MODELS_FETCH: "1" });

      vi.stubEnv("OPENCODE_DISABLE_MODELS_FETCH", "0");
      await expect(runner.environment()).resolves.toMatchObject({ OPENCODE_DISABLE_MODELS_FETCH: "0" });
    });
  });

  it("writes run-scoped OpenCode skills config", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), skills: ["pdf"] });

      const env = await runner.environment();

      expect(env.OPENCODE_CONFIG).toBeTruthy();
      const config = JSON.parse(await import("node:fs/promises").then((fs) => fs.readFile(String(env.OPENCODE_CONFIG), "utf8")));
      expect(config.skills.paths).toEqual([`${root}/home/.agents/skills`]);
    });
  });

  it("cleans temporary OpenCode skills config", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), skills: ["pdf"] });

      const env = await runner.environment();
      const configPath = String(env.OPENCODE_CONFIG);
      await expect(fs.stat(configPath)).resolves.toBeTruthy();

      await runner.cleanupSkillsConfig();

      await expect(fs.stat(path.dirname(configPath))).rejects.toMatchObject({ code: "ENOENT" });
    });
  });

  it("does not throw when OpenCode skills cleanup fails", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), skills: ["pdf"] });
      await runner.environment();
      const rmSpy = vi.spyOn(fs, "rm").mockRejectedValueOnce(new Error("busy"));
      const stdio = captureStdio();
      try {
        await expect(runner.cleanupSkillsConfig()).resolves.toBeUndefined();
      } finally {
        stdio.restore();
        rmSpy.mockRestore();
      }
      expect(stdio.stderr).toContain("[opencode cleanup]");
      expect(stdio.stderr).toContain("busy");
    });
  });

  it("keeps OpenCode diagnostics on stderr when the transcript is not mirrored", async () => {
    await withTempSession(async (root) => {
      // Frames output turns mirroring off; diagnostics must still reach stderr.
      const writer = new TranscriptWriter({ mirror: false });
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), skills: ["pdf"] }, writer);
      await runner.environment();
      const rmSpy = vi.spyOn(fs, "rm").mockRejectedValueOnce(new Error("busy"));
      const stdio = captureStdio();
      try {
        await runner.cleanupSkillsConfig();
      } finally {
        stdio.restore();
        rmSpy.mockRestore();
      }
      expect(stdio.stderr).toContain("[opencode cleanup]");
      expect(writer.transcript()).toContain("[opencode cleanup]");
    });
  });

  it("merges OpenCode skills config with an existing config file", async () => {
    await withTempSession(async (root) => {
      const fs = await import("node:fs/promises");
      const path = await import("node:path");
      const baseConfigPath = path.join(root, "home", ".config", "opencode", "opencode.json");
      await fs.mkdir(path.dirname(baseConfigPath), { recursive: true });
      await fs.writeFile(baseConfigPath, JSON.stringify({
        "$schema": "https://opencode.ai/config.json",
        provider: { local: { npm: "@ai-sdk/openai-compatible" } },
        model: "local/test",
        skills: { paths: ["/existing/skills"] },
      }), "utf8");
      vi.stubEnv("OPENCODE_CONFIG", baseConfigPath);
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), skills: ["pdf"] });

      const env = await runner.environment();

      expect(env.OPENCODE_CONFIG).not.toBe(baseConfigPath);
      const config = JSON.parse(await fs.readFile(String(env.OPENCODE_CONFIG), "utf8"));
      expect(config.provider).toEqual({ local: { npm: "@ai-sdk/openai-compatible" } });
      expect(config.model).toBe("local/test");
      expect(config.skills.paths).toEqual(["/existing/skills", `${root}/home/.agents/skills`]);
    });
  });

  it("merges OpenCode skills config with the default home config", async () => {
    await withTempSession(async (root) => {
      const fs = await import("node:fs/promises");
      const path = await import("node:path");
      const baseConfigPath = path.join(root, "home", ".config", "opencode", "opencode.json");
      await fs.mkdir(path.dirname(baseConfigPath), { recursive: true });
      await fs.writeFile(baseConfigPath, JSON.stringify({
        "$schema": "https://opencode.ai/config.json",
        provider: { openai: { npm: "@ai-sdk/openai" } },
        model: "openai/gpt-test",
      }), "utf8");
      vi.stubEnv("OPENCODE_CONFIG", "");
      const runner = new OpenCodeRunner({ ...runnerOptions(root, "", "opencode"), skills: ["pdf"] });

      const env = await runner.environment();

      expect(env.OPENCODE_CONFIG).not.toBe(baseConfigPath);
      const config = JSON.parse(await fs.readFile(String(env.OPENCODE_CONFIG), "utf8"));
      expect(config.provider).toEqual({ openai: { npm: "@ai-sdk/openai" } });
      expect(config.model).toBe("openai/gpt-test");
      expect(config.skills.paths).toEqual([`${root}/home/.agents/skills`]);
    });
  });

  it("translates OpenCode JSON events into transcript and final text", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner(runnerOptions(root, "", "opencode"));
      const result = {
        provider: "opencode" as const,
        threadId: "",
        stopReason: "completed",
        finalText: "",
        finalTextSource: "none" as const,
        transcript: "",
        stderr: "",
      };
      const stdio = captureStdio();
      try {
        runner.handleEvent({ type: "message", sessionId: "session-1", message: { content: "hello" } }, result);
        runner.handleEvent({ type: "text", part: { type: "text", text: " from part" } }, result);
        runner.handleEvent({ type: "tool_use", name: "bash" }, result);
        runner.handleEvent({ type: "tool_result", result: { text: "tool output" } }, result);
        runner.handleEvent({ type: "result", response: "done", stopReason: "completed" }, result);
      } finally {
        stdio.restore();
      }

      expect(result.threadId).toBe("session-1");
      expect(result.finalText).toBe("done");
      expect(result.finalTextSource).toBe("provider_message");
      expect(stdio.stderr).toContain("hello");
      expect(stdio.stderr).toContain(" from part");
      expect(stdio.stderr).toContain("[tool:bash]");
      expect(stdio.stderr).toContain("tool output");
    });
  });

  it("uses current OpenCode text and step finish events as the provider message", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner(runnerOptions(root, "", "opencode"));
      const result = {
        provider: "opencode" as const,
        threadId: "",
        stopReason: "completed",
        finalText: "",
        finalTextSource: "none" as const,
        transcript: "",
        stderr: "",
      };
      const stdio = captureStdio();
      try {
        runner.handleEvent({
          type: "text",
          sessionID: "session-1",
          part: { type: "text", messageID: "message-1", text: "working" },
        }, result);
        runner.handleEvent({
          type: "step_finish",
          sessionID: "session-1",
          part: { type: "step-finish", messageID: "message-1", reason: "tool-calls" },
        }, result);
        expect(result.finalTextSource).toBe("none");
        runner.handleEvent({
          type: "text",
          sessionID: "session-1",
          part: { type: "text", messageID: "message-2", text: "final " },
        }, result);
        runner.handleEvent({
          type: "text",
          sessionID: "session-1",
          part: { type: "text", messageID: "message-2", text: "answer" },
        }, result);
        runner.handleEvent({
          type: "step_finish",
          sessionID: "session-1",
          part: { type: "step-finish", messageID: "message-2", reason: "stop" },
        }, result);
      } finally {
        stdio.restore();
      }

      expect(result).toMatchObject({
        threadId: "session-1",
        stopReason: "stop",
        finalText: "final answer",
        finalTextSource: "provider_message",
      });
      expect(stdio.stderr).toContain("workingfinal answer");
    });
  });

  it("throws OpenCode event errors and rejects structured output", async () => {
    await withTempSession(async (root) => {
      const runner = new OpenCodeRunner(runnerOptions(root, "", "opencode"));
      expect(() => runner.handleEvent({ type: "error", error: { text: "bad" } }, {
        provider: "opencode",
        threadId: "",
        stopReason: "completed",
        finalText: "",
        finalTextSource: "none" as const,
        transcript: "",
        stderr: "",
      })).toThrow("bad");

      const schemaRunner = new OpenCodeRunner({
        ...runnerOptions(root, "", "opencode"),
        outputSchema: { type: "object" },
      });
      await expect(schemaRunner.runPrompt("hello")).rejects.toThrow("structured JSON output is not supported by opencode runner");
    });
  });
});
