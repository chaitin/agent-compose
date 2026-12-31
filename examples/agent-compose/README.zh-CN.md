# agent-compose 示例

语言：[English](README.md) | 中文

`agent-compose` Docker 与 Kubernetes 部署的可运行示例，按从简单到完整的顺序排列。
源码树中的检查默认使用 Docker 部署模式；Kubernetes 示例面向以
`DEPLOYMENT_MODE=k8s` 部署的 daemon。

| 示例 | 演示内容 | 是否需要 provider 凭证 |
| --- | --- | --- |
| [docker-minimal](docker-minimal/) | 最小的 Docker project：一个 agent，不启用 scheduler。 | `config`/`up`/`ls` 不需要 |
| [docker-scheduler-cron](docker-scheduler-cron/) | managed cron scheduler 的控制面流程。 | `config`/`up`/`ls`/`down` 不需要 |
| [docker-scheduler-script-url](docker-scheduler-script-url/) | 从相对 `file` 来源加载 scheduler 脚本，并给出 HTTP 来源的替代配置。 | `config`/`up`/`ls`/`down` 不需要 |
| [docker-scheduler-timeout](docker-scheduler-timeout/) | 端到端的定时运行：触发、执行 agent 并持久化日志。 | 定时运行需要 |
| [k8s-scheduler-skills-mcp](k8s-scheduler-skills-mcp/) | 在 Kubernetes 部署模式下演示 scheduler、Git 来源 skill、MCP 以及 PVC 支撑的 volume。 | 定时运行需要 |
| [docker-policy-library](docker-policy-library/) | 项目级 `policies` 策略库：按受众拆分的策略块，由各 agent 按名引用，另含内联声明与保留已停止 runtime 的示例。 | `config`/`up`/`ls` 不需要 |

## 前置条件

Docker 示例需要：

- Docker daemon 正在运行。
- `agent-compose` daemon 已经启动。
- 本地存在 `agent-compose-guest:latest` 镜像。

`k8s-scheduler-skills-mcp` 示例改为要求 daemon 运行在 Kubernetes 部署模式下
（`DEPLOYMENT_MODE=k8s`，由 Helm Chart 设置；`RUNTIME_DRIVER` 必须保持未设置）、
集群节点可以拉取 guest 镜像，并提供满足其 `cache` volume 的 StorageClass。
其 agent 省略 `driver`，继承 Kubernetes runtime。

如需构建 guest 镜像，在仓库根目录执行：

```bash
task image:agent-compose-guest
```

每个示例都有自己的 `README.md`，包含完整命令和预期输出。
