/**
 * Local bash executor for the agent-compose DSH profile.
 *
 * `@deepseek-ai/dsh-subprocess` scrubs ambient environment variables whose
 * names match `SENSITIVE_ENV_PATTERN` (`KEY|PASSWORD|SECRET|TOKEN`) before
 * spawning child processes, and merges explicit `spec.env` entries after the
 * scrub. In agent-compose, real upstream LLM provider keys are already removed
 * daemon-side before entering the sandbox, while sandbox credentials such as
 * `CAP_TOKEN` and user-configured agent env vars (e.g. `GITLAB_TOKEN`) must
 * reach agent shell commands — matching Codex's
 * `shell_environment_policy.ignore_default_excludes = true`.
 *
 * Ambient `DSH_*` variables are intentionally not forwarded here: internal
 * runner wiring (`DSH_MCP_SERVERS`, prompt paths, etc.) stays scrubbed, and
 * `@deepseek-ai/dsh-shell-env` supplies trusted `DSH_*` facts via `spec.dshEnv`.
 */

import LocalBashExecutor from '@deepseek-ai/dsh-bash-local';
import { DSH_ENV_PREFIX, SENSITIVE_ENV_PATTERN } from '@deepseek-ai/dsh-subprocess';

export function inheritedSandboxCredentials(sourceEnv = process.env) {
  const forwarded = {};
  for (const [key, value] of Object.entries(sourceEnv)) {
    if (value === undefined) continue;
    if (key.toUpperCase().startsWith(DSH_ENV_PREFIX)) continue;
    if (!SENSITIVE_ENV_PATTERN.test(key)) continue;
    forwarded[key] = value;
  }
  return forwarded;
}

export default class AgentComposeBashExecutor extends LocalBashExecutor {
  execute(spec) {
    const inherited = inheritedSandboxCredentials();
    if (Object.keys(inherited).length === 0) {
      return super.execute(spec);
    }
    return super.execute({
      ...spec,
      env: { ...inherited, ...spec.env },
    });
  }
}
