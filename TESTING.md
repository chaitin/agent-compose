# Testing Standards

This project measures test coverage through three complementary test shapes:
unit tests, integration tests, and end-to-end tests. Coverage standards apply to
project code across the Go services, runtime components, and frontend/runtime
JavaScript or TypeScript code.

## Test Shapes

### Unit Tests

Unit tests verify isolated functions, types, and small modules without requiring
external services, runtime sandboxes, Docker, network access, or persistent
shared state.

Unit tests should:
- be deterministic and fast
- use fakes, stubs, or in-memory stores where practical
- cover edge cases, validation, serialization, scheduling logic, and error paths
- avoid depending on test execution order

### Integration Tests

Integration tests verify collaboration between multiple project components or
between project code and controlled local dependencies.

Integration tests may use:
- local files, temporary databases, and temporary session roots
- in-process HTTP or Connect handlers
- local runtime-driver adapters when they can be exercised deterministically
- controlled Docker or sandbox dependencies when explicitly marked and isolated

Integration tests should prove that service boundaries, persistence, proxying,
configuration, scheduler execution, and runtime-driver interactions work together.

### E2E Tests

E2E tests verify complete user-facing workflows through the deployed service or
a production-like local service instance.

E2E tests should cover critical workflows such as:
- creating, resuming, stopping, and proxying sessions
- executing notebook or kernel actions through the public API surface
- scheduler trigger and run workflows
- frontend flows that depend on generated protocol clients
- authentication and configuration workflows where applicable

E2E tests should be isolated, repeatable, and explicit about required runtime
dependencies.

The real host-daemon Docker Jupyter lifecycle E2E is opt-in because it requires
a local Docker Engine and a guest image containing JupyterLab. Run it with:

```bash
task test:e2e:docker-jupyter
```

The task uses `agent-compose-guest:latest` by default. Set
`AGENT_COMPOSE_E2E_DOCKER_JUPYTER_IMAGE` to test another compatible image. The
test starts an isolated host daemon, creates a Docker sandbox through the public
API, verifies the unified Jupyter endpoint, then stops and resumes the sandbox
with deliberately stale persisted port state to verify inspect-based recovery.

The declared-network-policy execution matrix is opt-in because it needs a local
Docker Engine, outbound network access, and a guest image with `curl`. It starts
an isolated host daemon whose proxy listener is reachable from a sandbox, applies
a project that declares `policy.network`, and asserts the enforcement a driver
must show, row by row: an agent that declares nothing keeps unrestricted egress
with no proxy in its environment, a declared allowance succeeds, an unlisted host
is refused before a connection is opened, the declared host on a control-plane
port is refused, an address named by the declaration is an entry of its own, an
`allowed_ips` range that does not cover the destination is refused, the metadata
address is refused even when the declaration names it, an allow list without a
declared default restricts nothing, and an edit reaches a sandbox that is already
running. The rows that name an address use a host-local fixture, because a
fixture on the proxy's own address never reaches the proxy and would report the
driver's behavior instead of the declaration's.

The same rows run against any driver that starts sandboxes in the environment:
`AGENT_COMPOSE_E2E_NETWORK_POLICY_DRIVER` selects the driver. `k8s` starts the
daemon in Kubernetes deployment mode (`DEPLOYMENT_MODE=k8s`, with no
`RUNTIME_DRIVER` and no agent `driver` configuration); every other driver runs
in the default Docker deployment and declares the driver on each agent. A driver
that cannot start a sandbox there is not covered by this matrix; its enforcement
declaration and the mechanism that would carry it stay pinned by
`TestSandboxNetworkEnforcementFor` and
`TestBoxliteEnsureSandboxRefusesDeclaredDefaultDeny` in `pkg/driver`. A
*declared* policy this deployment cannot enforce (no guest-reachable proxy
address) is not part of this matrix either: it is pinned at the adapter boundary
by `TestDriverSandboxMediatesOnlyWhenTheProxyIsAvailable` in
`pkg/agentcompose/adapters/egress_proxy_sandbox_test.go`, which asserts that such
a start receives no proxy environment and is recorded as declared but unenforced.
Run it with:

```bash
task test:e2e:network-policy
```

Set `AGENT_COMPOSE_E2E_NETWORK_POLICY_IMAGE` to a guest image with `curl`,
`AGENT_COMPOSE_E2E_NETWORK_POLICY_DRIVER` to another driver, and
`AGENT_COMPOSE_E2E_NETWORK_POLICY_HOST_ADDRESS` when the address a sandbox uses
to reach the host is not the Docker bridge gateway. The address rows also need
`AGENT_COMPOSE_E2E_NETWORK_POLICY_FIXTURE_HOST`, a host address the sandbox
reaches that the daemon's proxy bypass list does not cover; the task defaults it
to the host's first address and the test skips with the observed bypass list when
that address is the proxy's own.

The real host-daemon Docker file-workspace restart/resume E2E is also opt-in. It
requires a reachable local Docker Engine, the Docker CLI, and a compatible local
guest image. Build the default image and run it with:

```bash
task image:agent-compose-guest
task test:e2e:docker-workspace-resume
```

The task uses `agent-compose-guest:latest` by default. To use another existing
local image, run:

```bash
AGENT_COMPOSE_E2E_DOCKER_WORKSPACE_IMAGE=example/agent-compose-guest:tag \
  task test:e2e:docker-workspace-resume
```

The test uses public APIs and a real Docker runtime to verify that a daemon
restart preserves an existing sandbox's workspace and container identity, while
a new sandbox receives the latest Workspace Source without state leaking back
to that source. It also checks resource cleanup. Inspect verbose test output and
daemon logs when it fails.

Workspace mount has a separate opt-in Docker E2E. A small dedicated guest image
builds the real JavaScript runtime from the checked-out sources and lockfile,
with Node and standard filesystem tools but no provider CLIs or model calls:

```bash
task image:workspace-test
AGENT_COMPOSE_E2E_DOCKER_WORKSPACE_IMAGE=agent-compose-guest:workspace-test \
  AGENT_COMPOSE_E2E_WORKSPACE_FILES=10000 task test:e2e:docker-workspace-mount
```

The image task builds `linux/amd64` and runs the runtime CLI as a smoke check.
This image is for file-delivery tests, not provider or Jupyter conformance.
It can be passed to another driver's existing file/lifecycle test through that
test's image option, provided the driver and host support this architecture.
An installed native VM CLI alone does not validate agent-compose's Go driver;
a compiled driver and a usable hypervisor are both required. Kubernetes transfer
unit tests do not substitute for a real-cluster run.

To use the full guest image instead:

```bash
AGENT_COMPOSE_E2E_DOCKER_WORKSPACE_IMAGE=agent-compose-guest:latest \
  task test:e2e:docker-workspace-mount
```

It applies real YAML with the CLI, runs `true` through the public run API, and
uses public Exec requests without calling a model. Cases cover the default copy,
root/subdirectory mounts, read-write/read-only access, host-to-guest visibility,
guest create/modify/delete/rename, retained runtime restart across a daemon
restart, removed runtime recreation, and sandbox/project deletion preserving
external source files. Complete source-tree hashes are checked before and after
lifecycle operations; read-only cases also verify writable sandbox-owned
state/logs. Docker inspection verifies the declared mount target occurs once;
public sandbox details preserve safe delivery metadata across resume. Moving a
running sandbox's source away must still allow inspect, stop, and removal;
resume must reject the missing source and succeed after it is restored.

Each case reports source file count/bytes, daemon-owned file count, duplicate
source files, and run preparation milliseconds as `workspace_measurement` log
lines. After Ready, copy mode must retain one private copy of every source fixture
file and no transient run snapshot; mount cases must have none. This is an observable file-count contract, not a
fixed timing threshold. Sources live outside the daemon data root, and scanning
does not follow symlinks. The default fixture has 128 small payload files plus
three control files. Set `AGENT_COMPOSE_E2E_WORKSPACE_FILES=10000` (range
1–100000) to measure a larger tree. Keep verbose output when comparing runs.
Direct `go test` skips this E2E unless the image variable is set; the task checks
that the selected local image exists and builds the daemon first.

Skills reuse has a separate opt-in Docker E2E using the same dedicated guest:

```bash
task image:workspace-test
AGENT_COMPOSE_E2E_DOCKER_WORKSPACE_IMAGE=agent-compose-guest:workspace-test \
  AGENT_COMPOSE_E2E_SKILL_FILES=257 \
  go test -count=1 -timeout=15m -run '^TestE2EDockerSkillsReuse$' -v ./test/e2e
```

Set `AGENT_COMPOSE_E2E_BINARY` to an already-built daemon to skip the test's
native build. The test creates two sandboxes with the public command API, installs
a test-owned Codex CLI fixture through public Exec, then executes real prompt
runs through the runtime and Codex SDK subprocess path. The fixture emits local
NDJSON; it does not contact a model or change the production guest image.
On Linux, run this complete prompt-and-removal scenario with the daemon's
shipped root identity, or with compatible guest/daemon filesystem ownership.
A root guest creates provider thread state; an unprivileged native daemon can
hit an existing `RemoveSandbox` permission failure in `state/agents/providers`.
That mixed-UID limitation is recorded separately from skills reconciliation.

Three unchanged prompt runs must preserve every canonical skills inode, complete
tree digest, and Claude alias inode. Further runs restore guest additions,
deletions, edits, directories, and executable permissions; publish changed source
content; and demonstrate isolation in both directions between source and both
sandboxes. Sandbox deletion must preserve the source.

`skills_measurement` logs separately report immutable cache generations, their
content-file count, and sandbox-private skill file counts. A source revision
leaves a cache generation eligible for ordinary cache GC, so the test does not
claim cross-sandbox zero-copy sharing. The default fixture has 257 files,
including `SKILL.md`; `AGENT_COMPOSE_E2E_SKILL_FILES` accepts 3–100000. The complete
skills tree includes a bookkeeping manifest in addition to these source files.

Graceful sandbox stop has an opt-in host-daemon E2E that exercises the public
project, run, exec, and sandbox APIs against real runtimes:

```bash
task image:agent-compose-guest
task test:e2e:graceful-stop
```

By default it verifies successful guest cleanup on Docker, BoxLite, and
Microsandbox, plus timeout escalation and explicit force stop on Docker. Set
`AGENT_COMPOSE_E2E_GRACEFUL_STOP_IMAGE` to select another compatible local
guest image or `AGENT_COMPOSE_E2E_GRACEFUL_STOP_DRIVERS` to run a comma-separated
subset. BoxLite and Microsandbox require a prepared Linux/KVM host. The success
cases prove that the guest TERM hook, partial output, and command result artifact
are persisted before the sandbox reaches `STOPPED`.

Set `AGENT_COMPOSE_E2E_GRACEFUL_STOP_LEGACY_IMAGE` to an older guest image that
does not publish runtime signal readiness. The Docker compatibility case verifies
that it safely escalates after the grace timeout and still reaches `STOPPED`.

To exercise an upgrade boundary, build a baseline binary and the candidate
binary separately, then run the same test directly with the baseline in
`AGENT_COMPOSE_E2E_BINARY` and the candidate in
`AGENT_COMPOSE_E2E_RESTART_BINARY`. The first daemon creates the persisted
sandbox; the restarted candidate must discover, resume, execute in, and remove
it before creating and validating a date-partitioned sandbox of its own.

This focused task is intentionally absent from `task test` and GitHub Actions
because GitHub-hosted CI does not provide its prebuilt guest-image prerequisite.

Interrupted run cleanup has an opt-in hard-restart Docker E2E:

```bash
task image:agent-compose-guest
task test:e2e:docker-run-completion-recovery
```

Set `AGENT_COMPOSE_E2E_RUN_COMPLETION_IMAGE` to use another compatible local
guest image. The test starts a long-running command through the public API,
hard-kills the host daemon, restarts it against the same data root, and verifies
that the interrupted run becomes `FAILED` only after its Docker sandbox no
longer consumes active compute resources.

The daemon retention cleanup has a separate opt-in real Docker E2E:

```bash
task image:agent-compose-guest
task test:e2e:docker-retention
```

Set `AGENT_COMPOSE_E2E_RETENTION_IMAGE` to use another compatible local guest
image. The test starts the built host daemon with short cleanup intervals,
removes an expired materialization from an isolated `IMAGE_CACHE_ROOT`, creates
and stops a real Docker sandbox, waits for automatic workspace deletion and
full archival of the remaining sandbox, then verifies that the original
sandbox record, directory, and Docker resources are removed. All daemon data
and Docker resources are fixture-scoped and cleaned afterward.

A focused archive-content variant is also available:

```bash
task image:agent-compose-guest
task test:e2e:docker-retention-archive
```

Set `AGENT_COMPOSE_E2E_DOCKER_RETENTION_IMAGE` to use another compatible local
guest image. It verifies that state, home, logs, context, runtime, metadata,
VM/proxy state, and the lifecycle ownership record enter the archive, while
workspace does not and no original sandbox data or Docker container remains.

The real Docker scheduler script E2E is also opt-in because it starts a Docker
sandbox and waits for a scheduler trigger. Run it with:

```bash
task test:e2e:docker-scheduler
```

The task uses `agent-compose-guest:latest` by default. Set
`AGENT_COMPOSE_E2E_GUEST_IMAGE` to use another compatible image. The test is
compiled only with the `docker_e2e` build tag, so the ordinary `task test`
coverage gate does not include this scheduler Docker E2E or create its runtime
containers.

The full daemon image Docker lifecycle E2E is opt-in because it starts the
daemon image and Docker sandbox containers through a local Docker socket. Run
it after building both local images:

```bash
task image:agent-compose
task image:agent-compose-guest
task test:e2e:image-docker
```

The task uses `agent-compose:latest`, `agent-compose-guest:latest`, and
`/var/run/docker.sock` by default. Override them with
`AGENT_COMPOSE_E2E_DAEMON_IMAGE`, `AGENT_COMPOSE_E2E_GUEST_IMAGE`, and
`AGENT_COMPOSE_E2E_DOCKER_SOCKET`. The startup case runs the shipped daemon
image with no Docker socket, privilege, device, or `/dev/kvm` and verifies
`/api/version`. The lifecycle case mounts the selected socket, then uses the
public APIs to create, exec, stop, resume, exec, and remove a Docker sandbox.
The network-placement case dual-homes the daemon on a dedicated network with
`DOCKER_SANDBOX_NETWORK` and verifies via `docker inspect` that the sandbox
lands there and the daemon still reaches it.
Both cases use isolated resources and fail if their labeled containers,
network, or volumes remain after cleanup. The task also installs a
fixture-scoped interrupt/exit cleanup trap; a hard-killed run reports any stale
resource IDs on the next invocation instead of touching unrelated containers.
Ordinary `task test` runs only the deterministic task contract and compiles the
environment-gated runtime cases without contacting the Docker daemon.

Run-log recovery has an opt-in host-daemon matrix against real Docker, BoxLite,
Microsandbox, and Kubernetes deployments. Build the daemon and a guest
containing the JavaScript runtime from the same checkout (the
`image:workspace-test` guest also ships the deterministic provider fixture at
`/opt/agent-compose-e2e/runlog-codex.cjs` for the Kubernetes case), then run:

```bash
task image:workspace-test
AGENT_COMPOSE_E2E_BINARY="$PWD/build/agent-compose" \
  AGENT_COMPOSE_E2E_RUN_LOG_IMAGE=agent-compose-guest:workspace-test \
  AGENT_COMPOSE_E2E_RUN_LOG_DRIVERS=docker \
  go test -count=1 -timeout=90m -run '^TestE2ERunLogHostDaemon$' -v ./test/e2e
```

`AGENT_COMPOSE_E2E_RUN_LOG_DRIVERS` accepts a comma-separated subset of
`docker,boxlite,microsandbox,k8s`. Docker, BoxLite, and Microsandbox cases run
in the default Docker deployment and use a local file workspace. The `k8s` case
starts the daemon with `DEPLOYMENT_MODE=k8s` and no `RUNTIME_DRIVER`, declares
no agent driver or workspace, and reads the fixture from the guest image. VM
cases require the full Linux daemon build, its native runtime artifacts, and
usable KVM. Kubernetes requires a reachable cluster with the selected guest
image available to its nodes; set `AGENT_COMPOSE_E2E_RUN_LOG_KUBECONFIG` and
optionally `AGENT_COMPOSE_E2E_RUN_LOG_NAMESPACE` to select an isolated
cluster/namespace. These are deployment settings; agents do not carry per-agent
Kubernetes context or namespace. The tests own the VM sandbox-host process
independently of daemon restarts and stop it before removing fixture data. All
cases remove their sandboxes.

The matrix verifies ordinary completion, hard daemon restart during streamed
output, injected log-checkpoint failure followed by restart, interactive
reattachment with a second turn, and the same interaction after log failure.
Assertions cover successful execution despite observability failure, durable
`log_incomplete`, complete conversation history without duplicate messages or
agent notebook cells, structured/text log cursors, and history after sandbox
removal. The scheduler case checks shell/exec cell logs and the child agent run.
Kubernetes currently rejects interactive command transport, so its two
interactive cases explicitly skip; its other four cases run normally.

Only the provider subprocess is a deterministic fixture. The provider SDK,
guest runtime, sandbox driver, daemon, persistence, and public APIs are real;
these tests require no provider credentials and do not verify real model calls.

On a prepared Linux/KVM host, `task test:runtime-smoke` runs the real BoxLite
and Microsandbox retention-and-release cases. Each case verifies that a normal
stop/resume preserves the private writable layer, intentional runtime removal
prevents a stale resume, and recreation starts with a fresh private layer while
preserving declared durable workspace data.

## Quality Gate

`task test` is the project quality gate for tests.

Before coverage collection, it runs `task test:deploy` to validate the Go
installer workflows, bootstrap architecture selection, base and KVM Compose
rendering, deployment bundles, and the exact standalone-installer asset set.
These deterministic checks require the Docker CLI with Compose v2, `jq`, Go,
and `readelf`, but do not require a running Docker daemon, KVM, network access,
or runtime sandboxes. They do not change or contribute to the coverage
baselines below.

The `test` task in `Taskfile.yml` must calculate and print:
- unit-test coverage
- integration-test coverage
- E2E-test coverage
- total combined coverage

Coverage output must be visible in normal task output and suitable for CI logs.
The task should fail when any required coverage baseline is not met.

Combined coverage is the merged coverage achieved by all three test shapes over
the same project coverage scope. It must not be calculated as a simple average
of unit, integration, and E2E percentages. When a line, branch, function, or
statement is covered by more than one test shape, it should count once in the
combined coverage result.

Go coverage uses the native coverage data emitted by Go 1.26. Each test shape
writes to an independent coverage-data directory, and `go tool covdata textfmt`
produces the shape profiles. The combined Go profile is generated directly from
all three native data directories, so matching source statements keep one
denominator entry and coverage from different shapes is unioned. Every filtered
profile is validated with `go tool cover -func`; malformed overlapping ranges or
inconsistent statement counts fail the gate.

The guest JavaScript runtime and runtime SDK contribute statement counts to the
same four project metrics. Both Vitest projects use a fixed source include for
unit, integration, E2E, and combined runs. A shape with no SDK tests still emits
the complete SDK source denominator with zero covered statements; the combined
SDK result comes from an `all` run rather than adding shape summaries.

Tests in the Go packages under `cmd`, `pkg`, and the maintained protobuf package
set are classified by the `Integration` and `E2E` markers in top-level test
names. The dedicated `test/e2e` package is classified as E2E at package level,
so every ordinary `Test*` in that package runs in the E2E shape even when its
name does not repeat the `E2E` marker. Environment-gated daemon and Docker tests
may still skip when their documented opt-in variables are absent.

PostgreSQL integration tests are gated by
`AGENT_COMPOSE_TEST_POSTGRES_DSN=postgres://...` and skip when it is unset, so
the default `task test` stays free of external services. Run them locally with
`task test:postgres`; CI runs the same selection in a dedicated job with a
PostgreSQL service container. The tests create a unique schema per test and drop
it afterward, so one server can serve the whole suite.

Generated protocol clients, vendored code, build artifacts, and test fixtures
should be excluded from coverage calculations unless the project intentionally
treats them as maintained source code. Any exclusions must be documented in the
coverage tooling or the `test` task implementation.

## Coverage Baselines

Minimum required coverage:
- unit tests: at least 60%
- integration tests: at least 60%
- E2E tests: at least 60%
- total combined coverage: at least 70%

Recommended coverage targets:
- unit tests: at least 80%
- integration tests: at least 70%
- E2E tests: at least 60%
- total combined coverage: at least 70%

The required baselines are release-blocking. The recommended targets are the
preferred engineering standard for new and substantially changed code.

## Reporting Expectations

Coverage reports should make it clear which test shape produced each coverage
number and which source-code scope was measured. When coverage cannot be
calculated for a test shape, `task test` should fail rather than silently omit
that number.

When adding a feature or fixing a bug, choose the narrowest test shape that
proves the behavior, then add broader integration or E2E coverage when the
change crosses service boundaries, persistence boundaries, runtime-driver
behavior, or user-facing workflows.

Within each shape, run each scenario once. Before adding a workflow suite,
check whether its callbacks already run as standalone tests or through another
suite in that shape. Reusing the same fixture and assertions under a different
top-level name does not add integration or E2E validation. New broader tests
must exercise the additional boundary they claim to cover.

When removing duplicate tests, compare covered statement blocks before and
after the change for each shape and for the combined run, using the same
production sources, coverage scope, build tags, and environment. Preserve unique
assertions and failure cases; equal coverage percentages alone do not prove
equivalent tests. Do not lower baselines or expand coverage exclusions to make
a cleanup pass. Existing cross-shape aliases need boundary-specific
replacements before removal if they still contribute to a required baseline.
