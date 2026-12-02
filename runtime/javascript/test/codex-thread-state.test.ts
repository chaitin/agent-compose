import { describe, expect, it } from "vitest";
import {
  CODEX_SYSTEM_CONTEXT_HASH_VERSION,
  codexThreadStateMetadata,
  hashSystemContext,
} from "../src/codex-thread-state.js";

describe("Codex thread context metadata", () => {
  it("hashes the exact system context deterministically", () => {
    expect(hashSystemContext("")).toBe("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855");
    expect(hashSystemContext("context")).toBe(hashSystemContext("context"));
    expect(hashSystemContext("context")).not.toBe(hashSystemContext("context\n"));
  });

  it("builds versioned persistence metadata", () => {
    const systemContextHash = hashSystemContext("context");
    expect(codexThreadStateMetadata(systemContextHash)).toEqual({
      systemContextHash,
      systemContextHashVersion: CODEX_SYSTEM_CONTEXT_HASH_VERSION,
    });
  });
});
