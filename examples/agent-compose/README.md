# agent-compose examples

Languages: English | [中文](README.zh-CN.md)

Runnable examples for `agent-compose` Docker and Kubernetes deployments, ordered
from simplest to most complete. Source-tree checks run in the default Docker
deployment mode; the Kubernetes example targets a daemon deployed with
`DEPLOYMENT_MODE=k8s`.

| Example | What it shows | Needs provider auth |
| --- | --- | --- |
| [docker-minimal](docker-minimal/) | Smallest Docker-backed project: one agent, no scheduler. | No, for `config`/`up`/`ls` |
| [docker-scheduler-cron](docker-scheduler-cron/) | Managed cron scheduler control plane. | No, for `config`/`up`/`ls`/`down` |
| [docker-scheduler-script-url](docker-scheduler-script-url/) | A scheduler script loaded from a relative `file` source, with an HTTP source alternative. | No, for `config`/`up`/`ls`/`down` |
| [docker-scheduler-timeout](docker-scheduler-timeout/) | End-to-end scheduled run that fires, executes the agent, and persists logs. | Yes, for the scheduled run |
| [k8s-scheduler-skills-mcp](k8s-scheduler-skills-mcp/) | Scheduler, Git-sourced skills, MCP, and a PVC-backed volume in Kubernetes deployment mode. | Yes, for the scheduled run |
| [docker-policy-library](docker-policy-library/) | Project-level `policies` library: one policy block per audience, selected by name from each agent, plus an inline declaration and a retained stopped runtime. | No, for `config`/`up`/`ls` |

## Prerequisites

For the Docker examples:

- Docker daemon is running.
- The `agent-compose` daemon is already running.
- The `agent-compose-guest:latest` image exists locally.

The `k8s-scheduler-skills-mcp` example instead needs an `agent-compose` daemon
running in Kubernetes deployment mode (`DEPLOYMENT_MODE=k8s`, which the Helm
chart sets; `RUNTIME_DRIVER` must be unset), a guest image the cluster nodes can
pull, and a StorageClass for its `cache` volume. Its agents omit `driver` and
inherit the Kubernetes runtime.

From the repository root, build the guest image if needed:

```bash
task image:agent-compose-guest
```

Each example has its own `README.md` with the exact commands and expected
output.
