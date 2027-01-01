export type ExtractedStructuredJSON =
  | { ok: true; value: unknown; json: string }
  | { ok: false; error: unknown };

export function extractStructuredJSON(raw: string): ExtractedStructuredJSON {
  const trimmed = raw.trim();
  let firstError: unknown;
  try {
    const value = JSON.parse(trimmed) as unknown;
    return { ok: true, value, json: trimmed };
  } catch (error) {
    firstError = error;
  }

  for (const candidate of fencedCandidates(trimmed)) {
    const parsed = tryParseCandidate(candidate);
    if (parsed) {
      return parsed;
    }
  }

  for (const candidate of balancedCandidates(trimmed)) {
    const parsed = tryParseCandidate(candidate);
    if (parsed) {
      return parsed;
    }
  }

  return { ok: false, error: firstError };
}

function tryParseCandidate(candidate: string): { ok: true; value: unknown; json: string } | null {
  try {
    const value = JSON.parse(candidate) as unknown;
    return { ok: true, value, json: JSON.stringify(value) };
  } catch {
    return null;
  }
}

function fencedCandidates(input: string): string[] {
  const matches: string[] = [];
  const pattern = /```(?:json)?\s*([\s\S]*?)\s*```/gi;
  let match = pattern.exec(input);
  while (match) {
    const block = match[1].trim();
    if (block) {
      matches.push(block);
    }
    match = pattern.exec(input);
  }
  return matches;
}

function balancedCandidates(input: string): string[] {
  const candidates: string[] = [];
  for (let start = 0; start < input.length; start++) {
    const open = input[start];
    if (open !== "{" && open !== "[") {
      continue;
    }
    const end = findBalancedEnd(input, start);
    if (end > start) {
      candidates.push(input.slice(start, end + 1));
    }
  }
  return candidates;
}

function findBalancedEnd(input: string, start: number): number {
  const stack: string[] = [];
  let inString = false;
  let escaped = false;

  for (let index = start; index < input.length; index++) {
    const ch = input[index];
    if (inString) {
      if (escaped) {
        escaped = false;
      } else if (ch === "\\") {
        escaped = true;
      } else if (ch === "\"") {
        inString = false;
      }
      continue;
    }

    if (ch === "\"") {
      inString = true;
      continue;
    }
    if (ch === "{") {
      stack.push("}");
      continue;
    }
    if (ch === "[") {
      stack.push("]");
      continue;
    }
    if (ch === "}" || ch === "]") {
      if (stack.pop() !== ch) {
        return -1;
      }
      if (stack.length === 0) {
        return index;
      }
    }
  }
  return -1;
}
