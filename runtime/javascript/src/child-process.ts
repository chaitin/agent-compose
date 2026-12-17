import type { ChildProcess } from "node:child_process";

export interface ChildExit {
  exitCode: number;
  spawnError?: Error;
}

export function waitForChildExit(child: ChildProcess, signal?: AbortSignal, event: "close" | "exit" = "close"): Promise<ChildExit> {
  return new Promise((resolve) => {
    let spawnError: Error | undefined;
    child.once("error", (error) => {
      spawnError = error;
      if (!signal?.aborted) {
        resolve({ exitCode: 1, spawnError });
      }
    });
    child.once(event, (code) => resolve({
      exitCode: code ?? (signal?.aborted ? 143 : 1),
      spawnError,
    }));
  });
}

/** Bounded byte capture shared by command output and the entrypoint fallback. */
export function createStreamCapture(limit: number) {
  const chunks: Buffer[] = [];
  let totalBytes = 0;
  return {
    push(chunk: Buffer) {
      const remaining = limit - totalBytes;
      totalBytes += chunk.length;
      if (remaining > 0) chunks.push(Buffer.from(chunk.subarray(0, remaining)));
    },
    finish() {
      return { text: Buffer.concat(chunks).toString("utf8"), truncated: totalBytes > limit, totalBytes };
    },
  };
}
