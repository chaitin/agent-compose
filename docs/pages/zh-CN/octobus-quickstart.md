# OctoBus 集成快速开始

## 自定义程序与兼容 Codex 的 runner

现有程序可以继续使用自己的业务逻辑和 Codex 事件输出格式，通过
`@chaitin-ai/agent-compose-runtime-sdk` 的 `runtime.capabilities` 使用 OB：

```js
const tools = await runtime.capabilities.list();
const definition = await runtime.capabilities.describe(selectedToolID);
const result = await runtime.capabilities.call(selectedToolID, params, {
  signal: abortController.signal,
});
```

先按本文配置 `capset_ids` 与 capproxy。SDK 从本次执行的 Markdown 指南所在目录读取
`capabilities.json`，程序无需解析 Markdown，也无需取得 OB
地址或上游 Token。每个工具 ID 绑定完整方法、实例与能力集声明；同名方法不会
因来自不同实例而互相覆盖。`describe()` 提供反射得到的 Protobuf 文本定义及
`descriptorSetBase64`（含依赖类型的标准 FileDescriptorSet，Base64 编码），
`call()` 通过 guest 已有的 `grpcurl` 使用标准 Protobuf 编解码。
参数支持标准 Protobuf JSON，包括 well-known 类型使用的标量、数组和 null。
目录和 Markdown 指南在沙箱目录内原子替换，避免部分写入和符号链接重定向宿主写入。

目录是准备运行时生成的快照，缺失、不完整或 Sandbox 身份不符时 SDK 返回错误。
实际调用仍由 capproxy/OB 鉴权；目录和 SDK 不是安全边界，也不替产品判断写审批。
首版只支持 unary 方法，不包含自动模型工具循环。参数通过 stdin 传递，CAP 凭据
不进入命令参数，错误不回显上游诊断正文。完整接口与限制见仓库内的
`runtime/agent-compose-runtime-sdk/README.md`。

这些接口同样适用于普通 Node.js 脚本；使用工具不要求程序使用 Codex 协议，也不要求
调用模型。AC 负责工具发现、连接与鉴权，程序负责自己的业务决策和模型工具循环。

本指南带你完成 agent-compose 与 [OctoBus](https://github.com/chaitin/OctoBus)（一个把企业内部 API、工具和服务安全暴露给 AI Agent 的本地网关）的对接，并验证 Agent 能在自己的沙箱内成功调用一个能力。全程约 15 分钟。

配置字段参考见 [agent-compose.yml 配置手册](https://github.com/chaitin/agent-compose/blob/main/docs/pages/zh-CN/agent-compose-yaml-manual.md)（`octobus_servers`、`capset_ids`）。

## 一分钟理解核心概念

| 概念 | 含义 | 归属方 |
| --- | --- | --- |
| **Capability Gateway（能力网关）** | 在 agent-compose 设置页配置的 OctoBus 连接（`addr` + `token`）。 | agent-compose daemon |
| **capset（能力集）** | OctoBus 发布的一组能力，由 `capset -> service -> instance -> method` 绑定构成。 | OctoBus |
| **`capset_ids`** | Agent 配置字段，声明其沙箱允许使用哪些能力集。 | 你的 `agent-compose.yml` |
| **capability proxy（capproxy）** | daemon 内部的 gRPC 代理。沙箱从不直接连接 OctoBus，由 capproxy 做鉴权检查并转发调用。 | agent-compose daemon |
| **`CAP_GRPC_LISTEN`** | daemon 启动变量：capproxy 监听 guest gRPC 调用的地址。 | daemon 部署配置 |
| **`CAP_GRPC_TARGET`** | daemon 启动变量：从沙箱内部视角看到的 capproxy 地址，以环境变量形式注入沙箱。 | daemon 部署配置 |
| **`CAP_TOKEN`** | daemon 签发的 capproxy 凭据。执行需要使用能力时，临时凭据取代沙箱基础凭据。 | 自动注入 |
| **`AGENT_COMPOSE_MPI_SCOPE`** | 存放本次执行的能力指南和 SDK 快照的目录名。 | 自动注入 |

运行时数据流：

```text
guest agent ──gRPC──▶ capproxy (CAP_GRPC_TARGET) ──gRPC──▶ OctoBus daemon
```

guest 连接的是 capproxy。上游 OctoBus 的地址和 token 始终留在 daemon 内。

## 前置条件

- 一个运行中的 **agent-compose daemon**（Docker 驱动即可，见[快速开始](https://github.com/chaitin/agent-compose/blob/main/README.zh-CN.md)）。
- 已连接该 daemon 的 **`agent-compose` CLI**（通过 `--host` 或默认端点）。
- **Docker**（用于运行 OctoBus；或者用 Node.js 20+ 从 npm 运行）。
- **Web UI**（`with-ui` profile），用于设置页配置步骤。如果只跑 daemon，可以通过 Settings API 配置全局网关。

## 第 1 步 — 启动 OctoBus

把 OctoBus 跑在与 agent-compose daemon 相同的 Docker 网络里，让 daemon 可以用容器名访问它。仓库根目录 `docker-compose.yml` 默认创建的网络是 `agent-compose_default`：

```bash
docker run -d --name octobus \
  --network agent-compose_default \
  -v octobus-data:/var/lib/octobus \
  ghcr.io/chaitin/octobus:latest
```

OctoBus 在容器内监听 `0.0.0.0:9000`。如果你更想直接在宿主机上跑：

```bash
npx @chaitin-ai/octobus serve
```

这种情况下，记下 daemon 容器访问宿主机可用的地址（Docker Desktop 上通常是 `host.docker.internal`，Linux 上是宿主机 LAN IP）。

## 第 2 步 — 从 OctoBus 发布一个能力集

OctoBus 自带一个计算器示例服务。用 OctoBus CLI（容器内或本地 `octobus` 命令）导入它、创建实例，并通过名为 `dev` 的能力集暴露它的方法：

```bash
# 导入示例服务（此处以 OctoBus 仓库检出目录为例）。
octobus service import calculator ./examples/calculator-js

# 创建并启动一个实例。
octobus instance create calculator-test \
  --service calculator \
  --config-json '{"label":"primary"}'

# 创建 "dev" 能力集，并把该实例的方法暴露进去。
octobus capset create dev --name DevAgent
octobus capset add-instance dev calculator-test

# 确认 catalog 中已经暴露了计算器方法。
octobus catalog dev --all --json
```

如果 OctoBus 跑在 Docker 里，先克隆 [OctoBus 仓库](https://github.com/chaitin/OctoBus)，再用 `docker exec -it octobus octobus <args>` 执行上述命令。换任何其他服务包流程都一样——agent-compose 后面只需要能力集 id（`dev`）。

> 能力集的访问 token 是可选的。如果你添加了（`octobus capset add-token dev local --token-stdin`），记下它供第 3 步使用——daemon 会在每次上游调用时携带 `Authorization: Bearer <token>`。

## 第 3 步 — 把 agent-compose 指向 OctoBus

需要分别配置两件互相独立的事：

1. **Capability Gateway 连接**（控制面：daemon 如何从 OctoBus 读取能力集），以及
2. **能力代理地址对**（数据面：沙箱内 guest 如何发起调用）。

### 3a. Capability Gateway（控制面）

打开 Web UI，进入 **Settings → Capability Gateway**，设置：

- **地址（Address）**：从 daemon 容器视角可达的 OctoBus admin API 地址，例如 `http://octobus:9000`（Docker 网络）或 `http://host.docker.internal:9000`（OctoBus 跑在宿主机）。
- **Token**：如果你在第 2 步配置了能力集 token 就填上，否则留空。

设置页会立即探测 OctoBus 的 `GET /admin/v1/status`，并显示连接状态和已发布能力集数量。状态为绿色且能看到 `dev` 能力集，说明控制面已经接通。

token 只保存在 daemon：读取时会被脱敏，不会写入沙箱元数据、不会注入 guest 环境变量、不会进入日志。

### 3b. 能力代理（数据面）

沙箱内发起的能力调用经过 capproxy，它由 **daemon 启动时**的两个环境变量决定。把这两个变量加到 daemon 服务的部署配置里（仓库 Compose 部署的话，加到 `docker-compose.yml` 或 override 文件中 `agent-compose` 服务的 environment 下）：

```yaml
services:
  agent-compose:
    environment:
      # capproxy 在 daemon 容器内的监听地址。
      CAP_GRPC_LISTEN: 0.0.0.0:7411
      # 同一个监听器在沙箱容器视角下的地址。
      CAP_GRPC_TARGET: agent-compose:7411
```

| 变量 | 含义 | 示例 |
| --- | --- | --- |
| `CAP_GRPC_LISTEN` | daemon 内部 gRPC 能力代理的监听地址。 | `0.0.0.0:7411` |
| `CAP_GRPC_TARGET` | guest 可达的代理地址；作为环境变量 `CAP_GRPC_TARGET` 注入沙箱。 | `agent-compose:7411` |

两个变量必须在 daemon 启动时都设置。缺了任何一个，设置页仍会显示 OctoBus 已连接，但新建沙箱拿不到可用的能力连接变量。**修改后需要重启 daemon**，并且只有*新建*沙箱才会带上这些配置——已有沙箱保留创建时的环境变量。

这个监听端口只需对沙箱容器可达，除非有明确理由，不要把它发布到宿主机。

## 第 4 步 — 在项目中绑定能力集

在 `agent-compose.yml` 中给 agent 声明 `capset_ids`：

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

校验并应用：

```bash
agent-compose config --quiet
agent-compose up
```

### 可选：项目级 OctoBus 服务器

未限定的 `dev` 使用第 3a 步配置的 daemon 全局网关。如果不同项目需要连接不同的 OctoBus 部署，可以在顶层声明具名服务器，并用限定写法选择能力集：

```yaml
octobus_servers:
  internal:
    url: http://octobus:9000
    token: ${OCTOBUS_INTERNAL_TOKEN}

agents:
  coder:
    capset_ids:
      - dev              # daemon 全局网关
      - internal/dev     # 项目服务器 "internal"
```

限定写法 `internal/dev` 会走名为 `internal` 的项目服务器，而 OctoBus 收到的能力集 id 仍然是 `dev`。限定与未限定条目可以混用，声明 `octobus_servers` 不会改变未限定条目的路由。完整路由矩阵见 [agent-compose.yml 配置手册](https://github.com/chaitin/agent-compose/blob/main/docs/pages/zh-CN/agent-compose-yaml-manual.md)。

### 网关收到的请求上下文

项目使用 daemon 全局网关时，读取 Markdown 指南和 JSON 目录的 HTTP 请求与经代理发出的 gRPC 调用携带相同的上下文：

| 请求头 | 来源 |
| --- | --- |
| `x-octobus-project-id` | 沙箱所属的项目。 |
| `x-octobus-execution-type` | 直接启动 Agent Run 时为 `agent`；Scheduler Run 及其命令、子 Agent 均为 `scheduler`。 |
| `x-octobus-client-request-id` | 根执行启动请求中的 `client_request_id`，不是 daemon 分配的 Run ID，也不是子 Agent 的请求键。 |
| `x-octobus-ext-*` | 可信入口注入的请求头，后缀转为小写。例如 `x-mpi-role` 转为 `x-octobus-ext-role`，同名多值保留原顺序。 |

根执行类型和请求键这两个头总是成对发送。请求键去掉首尾空白后为空、超过 256 字节或含有可打印 ASCII 以外的字符时，daemon 不发送这两个头，也不会截断请求键。该限制只适用于请求头转发，不限制幂等查重。

调用 `StartSchedulerRun` 等接口时，`client_request_id` 放在请求体中。`x-mpi-*` 是 HTTP 请求头，**只能由可信入口注入**。部署时要禁止客户端直连 daemon，先剥离客户端自带的 `x-mpi-*`，再注入已核验的值。后缀不能为空，只允许 ASCII 字母、数字、`-`、`_` 和 `.`。每个值去掉首尾空白后必须是 1–256 字节的可打印 ASCII，否则返回 HTTP 400。`x-mpi-username` 遵循同一规则，缺失时不会用项目所有者补齐。

capproxy 先移除 guest 自行设置的上述请求头，再按可信上下文填充。对于 `internal/dev` 这类项目级服务器，HTTP 目录请求不携带表中的任何头；gRPC 调用只转发可信扩展头，不转发项目 ID 和根执行信息。

## 第 5 步 — 验证沙箱注入

先检查沙箱配置。对于 `capset_ids: [dev]`，确认沙箱带有 `capset=dev` 标签：

```bash
agent-compose sandbox ls
agent-compose inspect <sandbox-id> --json
```

再到**运行中的 Agent** 里检查环境变量。基础 `CAP_TOKEN` 只标识沙箱及其能力集，不绑定用户。即使多个任务并发复用同一 `sticky` 沙箱，每次执行也有独立的临时凭据和随机的 `AGENT_COMPOSE_MPI_SCOPE`。daemon 在执行结束时撤销该凭据，并清理本次执行的文件。跨 daemon 重启继续运行的 detached Agent Run 保留原有的凭据、回调身份和目录。对于这类运行，daemon 只持久化凭据摘要和授权绑定，不保存明文凭据。绑定仅对原沙箱运行环境有效，设置了运行截止时间时到期失效。

Agent 运行时会把 `catalog.md` 读入系统上下文，其中包含每个方法调用所需的 `x-octobus-capset` 和 `x-octobus-instance` 元数据。SDK 读取同一目录下的 `capabilities.json`。两者都从 `$RUNTIME_ROOT/mpi/$AGENT_COMPOSE_MPI_SCOPE/` 读取文件，只有在**未设置**目录变量时才使用 `$RUNTIME_ROOT/mpi/`。执行目录缺少文件时，不回退到共享目录。

Agent 的 shell 命令会继承本次执行的环境。托管的 Codex
配置设置 `shell_environment_policy.inherit = "all"` 和
`shell_environment_policy.ignore_default_excludes = true`，让名称包含 `TOKEN`、
`KEY` 或 `SECRET` 的变量也能传给 shell 工具。Claude、OpenCode、Pi 和 DSH
通过 SDK 或子进程启动参数接收沙箱环境。在 agent 的 Bash 工具中执行以下命令，
可以验证注入而不输出 token：

```bash
test -n "$CAP_GRPC_TARGET" && test -n "$CAP_TOKEN" &&
  test -n "$RUNTIME_ROOT" && test -n "$AGENT_COMPOSE_MPI_SCOPE" &&
  test -r "$RUNTIME_ROOT/mpi/$AGENT_COMPOSE_MPI_SCOPE/catalog.md" &&
  test -r "$RUNTIME_ROOT/mpi/$AGENT_COMPOSE_MPI_SCOPE/capabilities.json" &&
  echo 'capability environment ready'
```

对于已经启动的 Codex 进程，修改其 `$HOME/.codex/config.toml` 中的
`[shell_environment_policy]` 段后，需重新启动 agent 进程。同时更新 daemon，
因为它会在准备运行时重新生成托管的 Codex 配置。

能力指南按**尽力而为**的方式生成。OctoBus 暂时不可达时，沙箱仍可启动，但 SDK 会拒绝不完整的快照。网关恢复后，请发起新执行以获取最新快照。

## 第 6 步 — 调用一个能力

直接让 agent 用计算器即可：

```bash
agent-compose run coder --prompt "Use the calculator capability to add 20 and 22, and tell me the result."
```

底层发生的调用过程：

1. Agent 连接 `$CAP_GRPC_TARGET`（明文 HTTP/2 gRPC）。
2. 携带元数据 `x-capability-sandbox-token: $CAP_TOKEN`，以及能力指南中给出的 `x-octobus-capset: dev` 和 `x-octobus-instance: calculator-test`。
3. 用相同的 capset 元数据通过 gRPC server reflection 发现请求/响应结构。

capproxy 把 token 解析为沙箱，检查 `dev` 在它的授权能力集范围内，在服务端注入 OctoBus token，然后转发调用。预期结果是 agent 回答 `42`。

## 故障排查

| 现象 | 可能原因 | 处理 |
| --- | --- | --- |
| 设置页显示"未配置" | 网关地址为空 | 在 Settings → Capability Gateway 填写地址 |
| 设置页显示连接错误 | daemon 容器访问不到该地址，或 token 不对 | 用 `docker exec agent-compose wget -qO- http://octobus:9000/admin/v1/status` 测试可达性；重新核对 token |
| 控制面正常，但沙箱没有 `CAP_GRPC_TARGET` 环境变量 | daemon 启动时缺少 `CAP_GRPC_LISTEN` / `CAP_GRPC_TARGET` | 两个都配上，重启 daemon，新建沙箱 |
| Agent 连不上代理 | `CAP_GRPC_TARGET` 用了沙箱解析不了的宿主机地址 | 把 `CAP_GRPC_TARGET` 的主机部分改成 daemon 容器名（Compose 网络） |
| 业务调用返回 gRPC `FailedPrecondition` | 缺少 `x-octobus-instance` 元数据 | Agent 必须带上能力指南中的实例 id；检查 `catalog.md` 内容 |
| gRPC 报能力集相关权限错误 | 沙箱调用了授权集之外的能力集 | 把该能力集加进 agent 的 `capset_ids`，新建沙箱 |
| 配置看起来都对但调用失败 | 调用时刻 OctoBus 不可用 | 检查 `octobus status`；运行时能力错误不会阻塞沙箱本身 |

## 安全说明

- OctoBus token 不会离开 daemon：不会以明文返回给前端、不会注入 guest 环境变量、不会写入沙箱元数据、不会进入日志。
- `CAP_TOKEN` 仅用于访问 capproxy，不要记录或复用。分开的凭据和目录不能为共享 guest 中的进程提供操作系统级隔离。
- 沙箱创建时绑定的能力集就是 capproxy 强制执行的隔离边界；guest 只能在已授权的能力集内部选择实例。
- 能力只通过 gRPC 暴露给 guest。OctoBus 的 MCP / Connect RPC / REST 端点不会代理进沙箱。
