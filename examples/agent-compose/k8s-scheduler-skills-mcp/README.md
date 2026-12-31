# agent-compose on Kubernetes: scheduler, skills, MCP, and volumes

Languages: English | [中文](README.zh-CN.md)

Four agents in one project running in Kubernetes deployment mode, each
exercising a different guest-sync path that has no shared filesystem to fall
back on. Agents omit `driver` and inherit the deployment's Kubernetes runtime:

- `scheduled`: a cron trigger, verifying the scheduler creates and runs a k8s
  sandbox on schedule.
- `skilled`: a git-sourced skill, verifying the daemon resolves it and pushes
  it into the guest Pod via exec.
- `mcp-enabled`: a project-level MCP server reference, verifying the managed
  MCP config block is pushed into the guest Pod's `~/.codex/config.toml`.
- `volumed`: a `driver: k8s` project volume (Kubernetes deployment mode also
  defaults an omitted volume driver to `k8s`), verifying it provisions a
  PersistentVolumeClaim and mounts it into the guest Pod.

## Prerequisites

- An `agent-compose` daemon running in Kubernetes deployment mode
  (`DEPLOYMENT_MODE=k8s`, set by `charts/agent-compose`; `RUNTIME_DRIVER` must
  be unset), pointed at a cluster where `agent-compose-guest:latest` is
  available to the nodes.
- The daemon's guest image needs `git` for the `skilled` agent, and Node.js
  (already in `agent-compose-guest:latest`) for the MCP server.
- A StorageClass able to satisfy the `cache` volume's PVC for the `volumed`
  agent.

Kubernetes deployment mode rejects local-only configuration: bind mounts,
file-backed workspaces and skills, local Git URLs, local agent builds, and
local volumes. Agents must not declare `agents.<name>.driver`.

## Apply

```bash
agent-compose --host <daemon-http-endpoint> up
agent-compose --host <daemon-http-endpoint> scheduler trigger scheduled every-minute
agent-compose --host <daemon-http-endpoint> run skilled --command true --keep-running
agent-compose --host <daemon-http-endpoint> run mcp-enabled --command true --keep-running
agent-compose --host <daemon-http-endpoint> run volumed --command "echo hi > /cache/test.txt" --keep-running
```
