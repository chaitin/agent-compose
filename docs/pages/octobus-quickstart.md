# OctoBus Integration Quick Start

## Custom programs and Codex-compatible runners

Existing programs can retain their business logic and Codex event output while
using OB through `runtime.capabilities` in
`@chaitin-ai/agent-compose-runtime-sdk`:

```js
const tools = await runtime.capabilities.list();
const definition = await runtime.capabilities.describe(selectedToolID);
const result = await runtime.capabilities.call(selectedToolID, params, {
  signal: abortController.signal,
});
```

Configure `capset_ids` and capproxy as described below. The SDK reads
`capabilities.json` next to the current execution's Markdown guide. Programs do not
parse Markdown or receive upstream OB credentials. Each tool ID binds a full
method, instance and capset declaration, so identical methods on different
instances remain distinct. `describe()` returns reflected Protobuf text and
`descriptorSetBase64`, a standard FileDescriptorSet with imported types;
`call()` uses the guest's existing `grpcurl` for standard Protobuf encoding.
Requests accept standard Protobuf JSON, including scalar, array and null forms
for well-known types. Catalog and Markdown snapshots are replaced atomically
within the sandbox directory, preventing partial reads and symlink redirection
of host writes.

Discovery is a preparation-time snapshot. Missing, incomplete or foreign-sandbox
catalogs fail SDK discovery. capproxy/OB still enforce every call: the SDK and
catalog are not security boundaries or business approval mechanisms. The first
version supports unary methods and does not implement a model/tool loop.
Request JSON travels over stdin, the CAP credential stays out of argv, and
errors do not expose upstream diagnostic bodies. See
`runtime/agent-compose-runtime-sdk/README.md` in the repository for the full API
and limitations.

Ordinary Node.js scripts use the same API without implementing Codex events or
calling a model. AC supplies discovery, connectivity and authorization; each
program owns its business decisions and any model/tool loop.

This guide walks you through connecting agent-compose to [OctoBus](https://github.com/chaitin/OctoBus) — a local gateway that exposes approved enterprise APIs, tools, and services to AI agents — and verifying that an agent can call a capability from inside its sandbox. It takes about 15 minutes.

For configuration field reference, see the [agent-compose.yml Manual](https://github.com/chaitin/agent-compose/blob/main/docs/pages/agent-compose-yaml-manual.md) (`octobus_servers`, `capset_ids`).

## Concepts in one minute

| Concept | What it is | Who owns it |
| --- | --- | --- |
| **Capability Gateway** | The OctoBus connection configured in the agent-compose settings page (`addr` + `token`). | agent-compose daemon |
| **capset** | A named set of capabilities published by OctoBus, composed of `capset -> service -> instance -> method` bindings. | OctoBus |
| **`capset_ids`** | The agent field that declares which capsets its sandboxes may use. | Your `agent-compose.yml` |
| **capability proxy (capproxy)** | A gRPC proxy inside the daemon. Sandboxes never talk to OctoBus directly; capproxy checks authorization and forwards calls. | agent-compose daemon |
| **`CAP_GRPC_LISTEN`** | Daemon startup variable: where capproxy listens for guest gRPC calls. | Daemon deployment |
| **`CAP_GRPC_TARGET`** | Daemon startup variable: the capproxy address as reachable *from inside sandboxes*; injected into sandboxes as an env var. | Daemon deployment |
| **`CAP_TOKEN`** | A daemon-issued credential for capproxy. An execution with capabilities gets a temporary token in place of the sandbox's base token. | Injected automatically |
| **`AGENT_COMPOSE_MPI_SCOPE`** | The directory name for the current execution's guide and SDK snapshot. | Injected automatically |

The data flow at runtime:

```text
guest agent ──gRPC──▶ capproxy (CAP_GRPC_TARGET) ──gRPC──▶ OctoBus daemon
```

The guest connects to capproxy. The upstream OctoBus address and token stay in the daemon.

## Prerequisites

- A running **agent-compose daemon** (Docker driver is enough; see the repository [Quick start](https://github.com/chaitin/agent-compose)).
- The **`agent-compose` CLI** connected to that daemon (`--host` or the default endpoint).
- **Docker** to run OctoBus (or Node.js 20+ to run it from npm).
- The **web UI** (`with-ui` profile) for the settings-page step. If you run daemon-only, configure the daemon-wide gateway through the Settings API instead.

## Step 1 — Start OctoBus

Run OctoBus on the same Docker network as the agent-compose daemon so the daemon can reach it by container name. The repository's default Compose deployment uses the network created by the root `docker-compose.yml`:

```bash
docker run -d --name octobus \
  --network agent-compose_default \
  -v octobus-data:/var/lib/octobus \
  ghcr.io/chaitin/octobus:latest
```

OctoBus listens on `0.0.0.0:9000` in the container. If you prefer running it directly on the host instead:

```bash
npx @chaitin-ai/octobus serve
```

In that case, note the address the daemon container can use to reach the host (for example `host.docker.internal` on Docker Desktop, or the host's LAN IP on Linux).

## Step 2 — Publish a capset from OctoBus

OctoBus ships a calculator example service. Use the OctoBus CLI inside the container (or your local `octobus` binary) to import it, create an instance, and expose its methods through a capset named `dev`:

```bash
# Import the example service (OctoBus repository checkout shown here).
octobus service import calculator ./examples/calculator-js

# Create and start an instance of it.
octobus instance create calculator-test \
  --service calculator \
  --config-json '{"label":"primary"}'

# Create the "dev" capset and expose the instance's methods in it.
octobus capset create dev --name DevAgent
octobus capset add-instance dev calculator-test

# Confirm the catalog exposes the calculator methods.
octobus catalog dev --all --json
```

If you run OctoBus in Docker, execute these with `docker exec -it octobus octobus <args>` against a checkout of the [OctoBus repository](https://github.com/chaitin/OctoBus). Any other service package works the same way — the only thing agent-compose needs later is the capset id (`dev`).

> Access tokens on the capset are optional. If you add one (`octobus capset add-token dev local --token-stdin`), record it for Step 3 — the daemon sends it as `Authorization: Bearer <token>` on every upstream call.

## Step 3 — Point agent-compose at OctoBus

Two independent things must both be configured:

1. **The Capability Gateway connection** (control plane: how the daemon reads capsets from OctoBus), and
2. **The capability proxy address pair** (data plane: how sandbox guests place calls).

### 3a. Capability Gateway (control plane)

Open the web UI, go to **Settings → Capability Gateway**, and set:

- **Address**: the OctoBus admin API address as reachable from the daemon container, e.g. `http://octobus:9000` (Docker network) or `http://host.docker.internal:9000` (OctoBus on the host).
- **Token**: the capset/daemon token if you configured one in Step 2; leave empty otherwise.

The settings page immediately probes `GET /admin/v1/status` on OctoBus and shows the connection status and the number of published capability sets. A green status with your `dev` capset listed means the control plane is wired correctly.

The token is stored by the daemon only: it is redacted on read-back, never written into sandbox metadata, never injected into guest env, and never logged.

### 3b. Capability proxy (data plane)

Capability calls from inside sandboxes go through capproxy, which is bound at **daemon startup** from two environment variables. Add them to the daemon service in your deployment (for the repository Compose stack, add to the `agent-compose` service environment in `docker-compose.yml` or an override file):

```yaml
services:
  agent-compose:
    environment:
      # Where capproxy listens inside the daemon container.
      CAP_GRPC_LISTEN: 0.0.0.0:7411
      # The same listener as reachable from sandbox containers.
      CAP_GRPC_TARGET: agent-compose:7411
```

| Variable | Meaning | Example |
| --- | --- | --- |
| `CAP_GRPC_LISTEN` | Listen address of the daemon-internal gRPC capability proxy. | `0.0.0.0:7411` |
| `CAP_GRPC_TARGET` | Guest-reachable address of that proxy; injected into sandboxes as env var `CAP_GRPC_TARGET`. | `agent-compose:7411` |

Both must be set when the daemon starts. If either is missing, the settings page still shows OctoBus as connected, but new sandboxes will not receive usable capability connection variables. **Restart the daemon after changing these values**, and create a *new* sandbox to pick them up — existing sandboxes keep the env they were created with.

The listen port only needs to be reachable from sandbox containers; do not publish it to the host unless you have a specific reason.

## Step 4 — Bind capsets in your project

Declare the capset in the agent's `capset_ids` in `agent-compose.yml`:

```yaml
name: octobus-demo

agents:
  coder:
    provider: claude
    image: chaitin/agent-compose-guest:latest
    workspace:
      provider: file
      path: .
    capset_ids:
      - dev
```

Validate and apply:

```bash
agent-compose config --quiet
agent-compose up
```

### Optional: project-scoped OctoBus servers

The unqualified `dev` entry uses the daemon-wide gateway from Step 3a. If different projects need different OctoBus deployments, declare named servers at the top level and qualify the capset id:

```yaml
octobus_servers:
  internal:
    url: http://octobus:9000
    token: ${OCTOBUS_INTERNAL_TOKEN}

agents:
  coder:
    capset_ids:
      - dev              # daemon-wide gateway
      - internal/dev     # project server "internal"
```

A qualified entry `internal/dev` routes through the project server named `internal`, while OctoBus still receives `dev` as the capset id. Mixing qualified and unqualified entries is fine, and declaring `octobus_servers` never changes how unqualified entries resolve. See the [agent-compose.yml Manual](https://github.com/chaitin/agent-compose/blob/main/docs/pages/agent-compose-yaml-manual.md) for the full routing matrix.

### Request context at the gateway

For project executions using the daemon-wide gateway, HTTP requests for the Markdown guide and JSON catalog carry the same context as proxied gRPC calls:

| Header | Source |
| --- | --- |
| `x-octobus-project-id` | The project that owns the sandbox. |
| `x-octobus-execution-type` | `agent` for a direct Agent Run or `scheduler` for a Scheduler Run, including its commands and child Agents. |
| `x-octobus-client-request-id` | The root start request's `client_request_id`, not the daemon's Run ID or a child Agent's key. |
| `x-octobus-ext-*` | Trusted ingress headers with a lowercased suffix, e.g. `x-mpi-role` becomes `x-octobus-ext-role`. Repeated values keep their order. |

The two root execution headers travel together. If the trimmed key is empty, exceeds 256 bytes or contains non-printable or non-ASCII characters, the daemon omits both rather than truncating the key. This limit is for forwarding, not idempotency.

On calls such as `StartSchedulerRun`, put `client_request_id` in the request body. Only a **trusted ingress** should supply `x-mpi-*` HTTP headers. Block direct access to the daemon and strip client-supplied values before injecting verified ones. Suffixes must be non-empty and contain only ASCII letters, digits, `-`, `_` or `.`. Each trimmed value must be 1–256 bytes of printable ASCII. Invalid headers result in HTTP 400. `x-mpi-username` follows the same rules; there is no project-owner fallback.

capproxy strips guest-supplied values for the headers in the table before applying trusted context. For project servers such as `internal/dev`, HTTP directory reads carry none of these headers; gRPC calls carry only the trusted extensions from this table.

## Step 5 — Verify the sandbox injection

First check the sandbox configuration. For `capset_ids: [dev]`, look for the `capset=dev` tag:

```bash
agent-compose sandbox ls
agent-compose inspect <sandbox-id> --json
```

Next check the **running agent's environment**, not just the sandbox configuration. The base `CAP_TOKEN` identifies the sandbox and its capsets, not a user. Each execution gets its own temporary token and a random `AGENT_COMPOSE_MPI_SCOPE`, even when several executions share a `sticky` sandbox. The daemon revokes the token and cleans up that execution's files when it finishes. A detached Agent Run that survives a daemon restart keeps the same token, callback identity, and directory. For that run, the daemon stores the token digest and its authorization binding, never the raw token. The binding is valid only for the original sandbox runtime and expires at the run deadline if one is set.

The agent runtime reads `catalog.md` into system context, including the `x-octobus-capset` and `x-octobus-instance` metadata for each method. The SDK reads `capabilities.json` alongside it. Both use `$RUNTIME_ROOT/mpi/$AGENT_COMPOSE_MPI_SCOPE/`. Only when the scope variable is **unset** do they use `$RUNTIME_ROOT/mpi/`. A missing scoped file never triggers a fallback.

Agent shell commands inherit the execution environment. The managed Codex
configuration sets `shell_environment_policy.inherit = "all"` and
`shell_environment_policy.ignore_default_excludes = true` so names containing
`TOKEN`, `KEY`, or `SECRET` remain available to shell tools. Claude, OpenCode, Pi,
and DSH receive the sandbox environment through their SDK or subprocess launch.
Inside the agent's Bash tool, verify injection without printing the token:

```bash
test -n "$CAP_GRPC_TARGET" && test -n "$CAP_TOKEN" &&
  test -n "$RUNTIME_ROOT" && test -n "$AGENT_COMPOSE_MPI_SCOPE" &&
  test -r "$RUNTIME_ROOT/mpi/$AGENT_COMPOSE_MPI_SCOPE/catalog.md" &&
  test -r "$RUNTIME_ROOT/mpi/$AGENT_COMPOSE_MPI_SCOPE/capabilities.json" &&
  echo 'capability environment ready'
```

For an existing Codex process, update the `[shell_environment_policy]` section in
its `$HOME/.codex/config.toml` and start a new agent process. Update the daemon as
well, because it regenerates managed Codex configuration when preparing a run.

Preparing the guide is **best effort**. If OctoBus is unreachable, the sandbox can still start, but the SDK rejects an incomplete snapshot. Start a new execution after the gateway recovers to get a fresh snapshot.

## Step 6 — Call a capability

Now just ask the agent to use the calculator:

```bash
agent-compose run coder --prompt "Use the calculator capability to add 20 and 22, and tell me the result."
```

Under the hood, the agent:

1. Connects to `$CAP_GRPC_TARGET` (plaintext HTTP/2 gRPC).
2. Sends metadata `x-capability-sandbox-token: $CAP_TOKEN`, plus the per-method `x-octobus-capset: dev` and `x-octobus-instance: calculator-test` from the capability guide.
3. Uses gRPC server reflection with the same capset metadata to discover request/response schemas.

capproxy resolves the token to the sandbox, checks that `dev` is in its authorized capset set, injects the OctoBus token server-side, and forwards the call. The expected outcome is the agent answering `42`.

## Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| Settings shows "not configured" | Gateway address empty | Set the address in Settings → Capability Gateway |
| Settings shows connection error | Address unreachable from the daemon container, or wrong token | `docker exec agent-compose wget -qO- http://octobus:9000/admin/v1/status` to test reachability; re-check the token |
| Control plane green, but sandboxes have no `CAP_GRPC_TARGET` env | `CAP_GRPC_LISTEN` / `CAP_GRPC_TARGET` missing at daemon startup | Set both, restart the daemon, create a new sandbox |
| Agent can't reach the proxy | `CAP_GRPC_TARGET` is a host address the sandbox can't resolve | Use the daemon's container name (Compose network) as the host part of `CAP_GRPC_TARGET` |
| gRPC `FailedPrecondition` on a business call | Missing `x-octobus-instance` metadata | The agent must send the instance id from the capability guide; check `catalog.md` content |
| gRPC permission error mentioning capset | Sandbox called a capset outside its authorized set | Add the capset to the agent's `capset_ids` and create a new sandbox |
| Capability calls fail but everything looks configured | OctoBus down at call time | Check `octobus status`; capability errors at runtime never block the sandbox itself |

## Security notes

- The OctoBus token never leaves the daemon: it is not returned to the frontend in plaintext, not injected into guest env, not written into sandbox metadata, and not logged.
- Use `CAP_TOKEN` only with capproxy. Do not log or reuse it. Separate tokens and directories do not provide OS-level isolation between processes in a shared guest.
- The capset set bound at sandbox creation is the isolation boundary enforced by capproxy; a guest can only choose instances *within* an authorized capset.
- Capabilities are exposed to guests over gRPC only. MCP / Connect RPC / REST endpoints of OctoBus are not proxied into sandboxes.
