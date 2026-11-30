import fs from "node:fs/promises";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { buildPromptRuntimeOptions } from "../src/prompt.js";
import { agentSystemPromptPath } from "../src/system-context.js";
import { withTempSession } from "./helpers.js";

describe("default runtime instructions", () => {
  it.each(["codex", "claude", "opencode", "pi", "dsh"])("includes defaults on every %s invocation", async (provider) => {
    await withTempSession(async (root) => {
      const stateRoot = path.join(root, "state");
      const promptPath = agentSystemPromptPath(stateRoot);
      const options = {
        provider,
        stateRoot,
        workspace: path.join(root, "workspace"),
        home: path.join(root, "home"),
        systemContextPrefix: "Workflow instructions",
      };

      for (const identity of ["", "Custom agent instructions", ""]) {
        await fs.mkdir(path.dirname(promptPath), { recursive: true });
        await fs.writeFile(promptPath, identity);
        const runtime = await buildPromptRuntimeOptions(options);
        expect(runtime.systemContext).toContain("not guaranteed to persist between conversation turns");
        expect(runtime.systemContext).toContain("$WORKSPACE/bin");
        expect(runtime.systemContext).toContain("Workflow instructions");
        expect(runtime.systemContext.match(/## Agent Compose Runtime/g)).toHaveLength(1);
        if (identity) {
          expect(runtime.systemContext).toContain(identity);
        } else {
          expect(runtime.systemContext).not.toContain("## Agent Identity");
        }
      }
    });
  });
});
