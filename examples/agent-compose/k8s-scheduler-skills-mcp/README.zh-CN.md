# agent-compose on Kubernetes：scheduler、skills、MCP 与 volumes

Languages: [English](README.md) | 中文

一个项目里运行在 Kubernetes 部署模式下的四个 agent，分别验证没有共享文件系统时
的几条 guest 同步路径。agent 省略 `driver`，继承部署的 Kubernetes runtime：

- `scheduled`：cron 触发，验证 scheduler 能按计划创建并运行 k8s sandbox。
- `skilled`：git 来源的 skill，验证 daemon 解析后通过 exec 推送到 guest Pod。
- `mcp-enabled`：项目级 MCP server 引用，验证 managed MCP 配置块被推送到 guest
  Pod 的 `~/.codex/config.toml`。
- `volumed`：`driver: k8s` 的项目 volume（Kubernetes 部署模式下省略 volume driver
  也默认使用 `k8s`），验证会创建 PersistentVolumeClaim 并挂载到 guest Pod。

## 前置条件

- 一个运行在 Kubernetes 部署模式下的 `agent-compose` daemon
  （`DEPLOYMENT_MODE=k8s`，由 `charts/agent-compose` 设置；`RUNTIME_DRIVER`
  必须保持未设置），且集群节点上能拉到 `agent-compose-guest:latest`。
- daemon 所在的 guest 镜像需要 `git`（`skilled` agent 用），以及 Node.js（
  `agent-compose-guest:latest` 已自带，供 MCP server 用）。
- 集群需要有能满足 `volumed` agent 的 `cache` volume PVC 的 StorageClass。

Kubernetes 部署模式拒绝本地路径配置：bind mount、file 来源的 workspace 和
skill、本地 Git URL、本地 agent build 以及 local volume。agent 不得声明
`agents.<name>.driver`。

## 应用

```bash
agent-compose --host <daemon-http-endpoint> up
agent-compose --host <daemon-http-endpoint> scheduler trigger scheduled every-minute
agent-compose --host <daemon-http-endpoint> run skilled --command true --keep-running
agent-compose --host <daemon-http-endpoint> run mcp-enabled --command true --keep-running
agent-compose --host <daemon-http-endpoint> run volumed --command "echo hi > /cache/test.txt" --keep-running
```
