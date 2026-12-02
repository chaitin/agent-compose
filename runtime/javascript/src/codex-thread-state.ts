import { createHash } from "node:crypto";
import type { StoredThread } from "./types.js";

// Keep writing the existing metadata format for older runtime readers. These
// fingerprints describe configured context; they no longer decide thread identity.
export const CODEX_SYSTEM_CONTEXT_HASH_VERSION = 1;

export type CodexThreadStateMetadata = Required<
  Pick<StoredThread, "systemContextHash" | "systemContextHashVersion">
>;

export function hashSystemContext(systemContext: string): string {
  return createHash("sha256").update(systemContext, "utf8").digest("hex");
}

export function codexThreadStateMetadata(systemContextHash: string): CodexThreadStateMetadata {
  return {
    systemContextHash,
    systemContextHashVersion: CODEX_SYSTEM_CONTEXT_HASH_VERSION,
  };
}
