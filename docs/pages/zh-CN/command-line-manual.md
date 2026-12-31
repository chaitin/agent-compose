# agent-compose 命令行使用手册

agent-compose 命令行用于连接 agent-compose daemon，管理 project、agent、sandbox、日志和镜像。它的使用模型接近 Docker Compose：配置文件定义 project，daemon 负责长期状态和运行时生命周期，CLI 负责发起操作和展示结果。

## 核心概念

- `project`：一个 `agent-compose.yml` 或 `agent-compose.yaml` 对应一个 project。配置文件所在目录是 project root。
- `agent`：project 中定义的 agent 配置。一个 project 可以包含多个 agent。
- `sandbox`：agent 的一个运行态隔离环境。一个 agent 可以创建多个 sandbox；无论底层 runtime 是 Docker、BoxLite、Microsandbox 还是 Kubernetes，命令行都统一使用 sandbox 概念。
- `daemon`：agent-compose 的服务端进程，负责 project 状态、scheduler、sandbox 生命周期、日志、镜像和 API。

### 部署模式与 runtime driver

daemon 运行在 `DEPLOYMENT_MODE=docker`（默认）或 `DEPLOYMENT_MODE=k8s` 下；
Helm Chart 会设置 `k8s`。Docker 部署模式使用可选的本地 runtime driver 运行
sandbox，`RUNTIME_DRIVER` 设置 daemon 默认 driver（默认 `docker`，也可设为
`boxlite` 或 `microsandbox`）。Kubernetes 部署模式把 runtime 固定为 Kubernetes，
要求 `RUNTIME_DRIVER` 保持未设置，并拒绝 agent/run 的 driver 选择以及本地路径，
例如 bind mount、file 来源的 workspace 和 skill、本地 agent build 和 `local`
volume driver。`k8s` 不是 `RUNTIME_DRIVER` 的取值，也不是合法的 agent driver。

agent 可以省略 `driver` 以继承 daemon 默认 driver。`agent ls` 等文本输出会把空的
driver 显示为 `inherit`；JSON 保持为空（省略）。运行记录和 sandbox 记录返回实际
解析出的 driver，在 Kubernetes 部署模式下可以是 `k8s`。

迁移到 Kubernetes 部署模式时请同步升级 CLI 与 daemon：旧 CLI 仍会为省略 `driver`
的 agent 填入默认 `docker`，Kubernetes daemon 会拒绝这个显式 driver。

## 命令格式

```bash
agent-compose [global options] <command> [command options] [arguments]
```

全局参数位于 `agent-compose` 和子命令之间，适用于所有 project 相关命令。

| 参数 | 说明 |
| --- | --- |
| `-f, --file <path>` | 指定 project 配置文件。支持 `agent-compose.yml` 和 `agent-compose.yaml`。使用该参数后，可以在任意目录操作该 project，project root 为配置文件所在目录。 |
| `--host <endpoint>` | 指定 daemon 地址。可以连接本机 daemon，也可以连接远程 daemon。 |
| `-p, --project-name <name>` | 按名称选择 daemon 中已部署的 project；`up` 和 `project up` 不支持该参数，且它不会修改 compose 文件声明的项目名称。 |
| `--json` | 使用 JSON 输出，供脚本、AI 和自动化系统解析。 |
| `--timeout <duration>` | 每个 CLI→daemon RPC 的最大总时长，包括读取流式响应；默认值 `0` 表示不设置 RPC 总超时。 |

示例：

```bash
agent-compose -f /path/to/project/agent-compose.yml up
agent-compose -f /path/to/project/agent-compose.yaml ps --all
agent-compose --host http://10.0.0.12:7410 ls --json
```

使用规则：

- 未指定 `-f` 和 `--project-name` 时，project 范围的命令在当前目录查找 `agent-compose.yml` 或 `agent-compose.yaml`。
- 指定 `--project-name` 时，已部署项目命令直接选择 daemon project，不读取 compose 文件；即使同时指定 `-f` 也是如此。
- 本地编排命令始终使用 compose 文件声明的项目名称（或根据其目录推导）。`up` 和 `project up` 会拒绝 `--project-name`，不再静默忽略；`config` 也不会用它覆盖 compose project 名称。
- 使用 `-f` 时，不需要切换到 project root。
- `--host` 只决定 CLI 连接哪个 daemon；sandbox 实际运行在 daemon 所在环境中。
- `--timeout` 接受 `30s`、`15m`、`2h` 等 Go duration。它分别作用于每个 unary、server-streaming 或双向流 RPC；设置为 `0` 时会等待 RPC 完成或用户主动取消。
- 即使 `--timeout` 为 `0`，连接建立和显式健康检查仍保留各自的有限超时。
- `--timeout` 只控制 CLI 请求；`AGENT_TIMEOUT`、`SANDBOX_START_TIMEOUT`、`SANDBOX_STOP_TIMEOUT` 等 daemon 侧限制保持独立。
- `JUPYTER_READY_TIMEOUT` 控制 daemon 等待 guest Jupyter 就绪的时间，默认 `120s`，为冷启动留出余量；Jupyter 一旦就绪便立即继续启动。可用正数 Go duration 覆盖；未设置、格式无效或非正数时使用默认值。
- daemon 不再消费浏览器登录用的 `AUTH_*` / `OAUTH_*` 配置；UI 浏览器认证由 agent-compose-ui server 处理。
- 自动化场景应使用 `--json`，不要解析人类可读表格。

### Daemon 认证

在 daemon 环境中设置 `AGENT_COMPOSE_AUTH_TOKEN` 后，HTTP(S) 控制面请求必须
携带共享 Bearer Token；配置为空时认证默认关闭。受信任的本地 Unix Socket
连接不走此认证路径。

为 daemon 站点验证并保存 Token：

```bash
agent-compose --host https://compose.example.com auth login --token '<token>'
agent-compose --host https://compose.example.com status
```

第一条命令会先向 daemon 验证 Token，成功后写入
`~/.config/agent-compose/config.yml`（或当前平台的用户配置目录）。后续命令会
根据规范化后的 `--host` 或 `AGENT_COMPOSE_HOST` 自动加载对应 Token。配置文件
仅允许当前用户读写。可通过 `agent-compose auth ls` 查看已保存的站点，通过
`agent-compose --host <site> auth logout` 删除站点凭据。

当前仍支持 HTTP，包括宿主机访问容器回环映射的场景；但明文 HTTP 中的 Bearer
Token 可能被监听并重放。CLI 与 daemon 位于不同机器时，应使用 HTTPS、SSH
隧道、VPN 或其他受保护网络。

Health RPC、runtime LLM facade、Jupyter proxy 和 webhook ingestion 继续使用各自
已有的认证或信任边界，不消费 daemon Token。

#### 独立的工作负载监听端口

运行时 LLM 接口、沙箱出站代理和管理 API 默认共用 `HTTP_LISTEN`。
Docker Compose 默认注入的回调地址为 `http://agent-compose:7410`，因此请在
`.env` 中**同时设置以下两项**，再运行 `docker compose up -d` 使配置生效。

```dotenv
AGENT_COMPOSE_RUNTIME_LISTEN_ADDR=0.0.0.0:7412
AGENT_COMPOSE_RUNTIME_BASE_URL=http://agent-compose:7412
```

请使用与 `HTTP_LISTEN` 不同的固定端口。示例选用 7412，避开 Octobus
快速入门中 `CAP_GRPC_LISTEN` 使用的 7411。单独设置 URL 不会启动新监听器。

- 原生运行 daemon 且未预设回调 URL 时，可以从具体监听地址推导 URL。
  监听所有网卡时必须显式设置。请使用工作负载端口上的纯 HTTP 源地址，
  不含凭据、路径、查询或片段。回环地址指向沙箱自身，启动时会被拒绝。
  请从沙箱网络验证可达性，地址不可达可能导致回调或代理策略静默失效。
- 使用 Helm 时，设置 `runtime.listenerPort=7412` 即可为 Pod 和 Service
  增加工作负载端口。通过 `K8S_RUNTIME_BASE_URL` 覆盖地址时也须遵守相同的
  URL 规则。Pod 回调、代理配置和引擎网络放行规则会同步使用该地址。

工作负载端口只提供需要认证的 LLM 接口和出站代理。代理拒绝转发到**任何主机**
的管理 TCP 端口。请另行通过网络访问控制限制对管理 API 的直连。能力代理
gRPC 和 OTLP 仍使用各自的端点。仍保留旧环境变量的沙箱需要重建。

**升级提示**　启用独立监听，或仅配置了端口与 `HTTP_LISTEN` 不同的外部回调
URL 时，`NO_PROXY` 中的运行时和遥测地址使用 `host:port` 格式。同一主机的
其他端口将受代理策略约束。忽略带端口条目的客户端可能通过代理访问 LLM
接口，代理会在收到 SSE 数据时立即转发。

#### GitHub Webhook

通过 `PUT /api/webhook-sources/<source-id>` 创建启用的 webhook source：将
`provider` 设为 `github`，将 `topic_prefix` 设为 `webhook.github.`，将
`signature_type` 设为 `github_sha256`，并在 `signature_secret` 中填写准备配置到
GitHub 的同一个 secret。API 响应不会返回 secret 明文。

GitHub 也允许 webhook 的 Secret 留空。若要直接接收这类无签名投递，需要显式将
`signature_type` 保持为 `github_sha256`，并同时将 `signature_secret` 和 source
token 留空。未配置 signature secret 时，daemon 会跳过签名校验。该模式不会认证
发送者：任何能够访问此 endpoint 的客户端都可以伪造 GitHub 事件，因此只能在受信任
的反向代理或网络访问控制之后使用。若 source 配置了 token，daemon 仍会要求该
token，便于代理完成认证后注入。无 token 的 unsigned source 不能与另一个启用的
source 共用 webhook URL，否则无法唯一选择 source。

由于 signature secret 是 write-only，更新已有 source 时省略
`signature_secret` 或传入空值会保留当前 secret。若要将已有的 signed source 切换为
unsigned delivery，必须显式设置 `clear_signature=true`。

在 GitHub 仓库或组织设置中添加 webhook，并使用以下配置：

- Payload URL：`https://<agent-compose-host>/api/webhooks/webhook.github`
- Content type：`application/json` 或 `application/x-www-form-urlencoded`
- Secret：webhook source 中配置的 signature secret；仅当 source 明确使用无签名
  模式时留空
- Events：选择 scheduler 需要消费的事件

daemon 支持 GitHub 的 JSON 请求体，也支持 form 编码的 `payload` 字段。两种格式都
会先针对未经解码的原始请求体校验 `X-Hub-Signature-256`，然后根据
`X-GitHub-Event` 发布 `webhook.github.push`、`webhook.github.pull_request` 和
`webhook.github.ping` 等 topic。GitHub 的 `X-GitHub-Delivery` 同时作为 delivery
ID 和幂等键，因此相同 payload 的 redelivery 会返回成功，但不会创建重复事件。配置
signature secret 后，即使 source 同时保留了旧的静态 token，缺失或无效的签名仍会
被拒绝。未配置 signature secret 时，GitHub source 使用相同的事件路由，但不校验
签名。通用 webhook source（包括 signature type 为空的旧 source）继续使用 URL
topic，以及 Bearer、`X-WEBHOOK-TOKEN` 或自定义 header token。

该 Token 保护的是 daemon 控制面，并非只识别 CLI 程序。任何调用相同控制面 API
的 UI server 或反向代理，也必须先配置注入 `Authorization: Bearer <token>`，再
开启 daemon 认证。

#### 通过 API 关联运行

在 `StartSchedulerRunRequest` 或 `RunAgentRequest` 中设置 `correlation_id`，
可以将新运行加入当前 Engine 的关联组。去除首尾空白后，非空值必须匹配
`^[A-Za-z0-9._:@/-]{1,128}$`。省略或留空时由守护进程生成。调度器启动的子 Agent
和发布的持久化主题事件继承该关联 ID，`payload_json` 中的同名字段不能覆盖它。

重试时另用 `client_request_id` 作为幂等键。不同请求可以共享关联 ID；重放同一幂等键或
重新连接已有运行时，保留原运行的关联 ID。请为不同业务组选择不同的 ID，原生 Webhook
停止操作可能覆盖其他来源中共享该 ID 的事件。

#### Webhook 关联 ID

接收原生 webhook 事件时，daemon 按 `X-Correlation-ID` 请求头优先的顺序解析
`correlation_id`：

- `X-Correlation-ID` 请求头（严格校验）：去除首尾空白后，非空值长度必须为
  `1..128` 字节且满足字符集 `^[A-Za-z0-9._:@/-]{1,128}$`。如果请求头的值格式
  非法，或传入了多个非空的 `X-Correlation-ID` 请求头值，daemon 会直接返回
  `400 Bad Request`。
- 顶层 JSON 请求体回退：仅当 `X-Correlation-ID` 请求头缺失或全空白时，daemon
  依次检查顶层 JSON 请求体中的 `correlation_id` 与 `correlationId` 字段。若其
  为字符串且满足相同的 `1..128` 字节及字符集规则，则采用该值；非字符串或格式
  非法的 body 值会被静默忽略而不拒绝请求，daemon 将回退使用生成的 `event_id`
  作为 `correlation_id`。

#### 查看事件 Trace

`GET /api/events/{event_id}/trace` 返回事件、关联的 scheduler run 和事件，以及
sandbox 关联记录和可选摘要。查询范围包含后代事件及相同 correlation ID 的事件，
总计最多 1,000 个事件。

Sandbox 摘要采用尽力补充策略，查询使用两秒的 context 预算；补充失败或超时时，
响应保留 trace 和已获取的摘要，并设置 `sandbox_summaries_incomplete: true`。
请求本身被取消时仍会取消整个请求。文件系统回退成功时，不会仅因缓存查询失败
就设置不完整标志。已不存在的 sandbox 可以没有摘要。

Sandbox 缓存更新失败时，只将该 sandbox 加入后台修复队列，重试退避从一秒递增到
最多 30 秒。无效 metadata（JSON 格式错误、ID 缺失或不匹配、driver 非法）会被
排除出缓存，成功清除旧缓存行后结束对应重试。metadata 文件保持不变，后续有效
更新或启动校准可以重新建立缓存。文件系统读取错误和数据库错误仍保留重试。
Trace 对待修复的 sandbox 按 ID 直接读取 metadata 文件，不会触发
全量缓存重建。修复期间，sandbox 列表的筛选和总数可能暂时滞后；正常成功的更新
仍然同步完成。启动时仍会根据文件系统 metadata 校准全部缓存。缓存失败日志包含
各阶段耗时和共享数据库连接池统计，用于区分归属查询、更新排队和存储延迟；
连接池等待增量包含同期其他请求的等待。

#### 停止 Webhook 事件触发的运行

提交 webhook 的客户端可以在之后请求取消该事件、其后代事件，以及与该请求事件共享
`correlation_id` 的全部事件所关联的活跃 run。`correlation_id` 的停止范围是整个关联
组，而不只是因果后代：同组中更早、更晚和同级的事件都会纳入，即使它们由不同的
webhook source 提交。

```http
POST /api/webhooks/events/<event-id>/stop
Authorization: Bearer <webhook-source-token>
Content-Type: application/json

{"reason":"business canceled"}
```

JSON 请求体可以省略。该 endpoint 只接受请求事件所属 webhook source 配置的静态
token；source 配置了自定义 token header 时也沿用该 header。停止范围内的后代或
关联事件即使属于其他 source，也不会再分别校验其 source token。GitHub 请求签名只能
证明单次 delivery 的真实性，不是可复用的控制凭据。因此，没有配置静态 source
token 的 signed 或 unsigned GitHub source 可以接收事件，但不能调用此停止
endpoint。若这些事件需要支持停止，应另外配置 source token，不能把 GitHub
signature secret 当作 token 使用。

由于原生 webhook source 与跨 source 的 `/stop` 关联取消作用于 daemon 全局范围，
agent-compose 原生 webhook 仅适用于单一信任域 Engine。禁止在多租户共享 Engine 上
向互不信任的租户分别开放独立的原生 `WebhookSource`。

对于停止范围内的每个后代或关联事件，该请求同时覆盖已经启动的 run 和尚未启动的
投递。仍在投递队列中等待的事件——包括 delivery 认领已经过期的事件——会被撤回，
不会再启动 run，数量记在 `canceled_events`；已经活跃的 run 会收到异步取消请求，
数量记在 `requested_runs`。

```json
{"event_id":"evt_123","dispatch_status":"canceled","cancel_status":"canceled",
 "stop_requested":true,"requested_runs":2,"pending_runs":0,
 "canceled_events":1,"pending_events":0,"stale_events":0,"failed_runs":0}
```

`pending_runs` 表示记录为活跃、但未在本进程注册，因而本次停不掉的 run。run 写入存储
并把 run ID 盖到 delivery 上，略早于 daemon 接管它，所以调用方读到 run ID 后立即停止
就可能落在这个间隙里，重复调用即可停掉。若某个 run 是崩溃的 daemon 遗留的，它会保持
这个状态直到启动对账把它改成 `failed`，此时重复调用不会停掉它，也没有 run 仍在执行。
这种情况返回 `200`，不按失败处理。

`pending_events` 表示请求到达时已经被领取投递、且认领仍然有效的事件，本次请求停不
掉它们：worker 正在投递，run 马上就会出现。稍后重复调用一次即可停掉。认领已过期则
属于被放弃的投递，下一轮派发会重新领取它，所以本次请求会把这类事件一并撤回并记入
`canceled_events`，它们不会再启动 run。

`stale_events` 表示撤回之后仍处于认领过期状态的 publishing 事件：本次请求没能撤回
它们，是因为另一轮派发刚把它们重新置为 publishing，而那次认领本身也已经过期。并发
重领得到有效认领的事件记在 `pending_events`，不记在这里。正常情况下它是 `0`；不为
`0` 时重复调用，响应会说明该事件仍在投递或者已经派发完成。

`cancel_status` 概括本次请求留下的状态，`dispatch_status` 是请求事件自身在请求之后的
派发状态：

- `canceled`：投递队列中仍在等待的事件都已被撤回，重复调用不会再改变任何状态。
- `cancel_pending`：至少还有一个事件处于已领取投递状态，本次请求无法全部撤回；等该
  认领过期后再重复调用。
- `dispatch_finalized`：请求事件在请求到达前就已经交给 run 调度器或已进入 dead
  letter，没有可撤回的派发；已经存在的 run 仍会照常停止。
- `unknown`：daemon 无法确定请求事件的派发状态（例如重读失败），因此不会声称已无
  可撤回的派发；在确认停止完成之前应先再次查询该事件。

重复调用始终是安全的：已撤回的事件和不再活跃的 run 都不会发生变化。

取消是异步的，因此 `stop_requested=true` 并不表示所有 run 已经进入最终状态或取消状
态已经持久化；这与同步停止确认的语义不同。需要确认停止完成的调用方必须针对已知
run ID 轮询 `GetSchedulerRun`，或轮询 `ListSchedulerRuns`（CLI 命令
`agent-compose scheduler runs`），直到受影响的 run 报告终态 `succeeded`、`failed`、
`canceled` 或 `skipped`。

daemon 单次最多处理后代事件树和 correlation group 合并后的 1,000 个不同事件。合并
范围更大时，会在停止任何 run 之前返回 `409` 和 `max_event_count`，不会把被截断的
结果当作成功。如果个别停止操作失败，daemon 仍会继续处理其余 run，并返回 `500`；
响应中的 `requested_runs` 记录成功请求取消的数量，`failed_runs` 和
`failed_run_ids` 记录失败项。重新对整个事件发起请求是安全的，只会重试仍然活跃的
run。Token 缺失或无效时返回 `401`，非 webhook 事件返回 `403`，事件不存在时返回
`404`。

#### 事件派发最大跳数

`EVENT_DISPATCH_MAX_HOP_DEPTH` 设置 daemon 级事件触发的最大跳数（默认 `32`，
最小 `1`）。由事件触发的 scheduler run 再次发布事件时，新事件的 `hop_depth` 在
触发事件的基础上加 `1`；并行扇出给多个订阅者时共享同一跳数。当待派发事件的
`hop_depth` 超过上限时，daemon 会直接将其置为 `dead_letter` 并将
`dispatch_reason` 记为 `max_hop_depth_exceeded`，不再重试也不会启动下游 run。
该上限仅约束持久化的 `scheduler.event.publish` 事件链，不计入内存中的
`agent-compose.*` 生命周期通知。

### Project 环境文件

配置可以显式指定一个或多个 dotenv 文件；相对路径以 project 配置文件所在目录为基准：

```yaml
env_file:
  - .env
  - .env.local
```

未声明 `env_file` 时，CLI 优先自动加载 project 目录下的 `.env`；该文件不存在时，再尝试当前工作目录的 `.env`。显式声明 `env_file` 后不再自动加载这两个文件。

变量冲突时，后声明的 env 文件覆盖先声明的文件，启动 CLI 时已有的进程环境覆盖所有 env 文件。Project 环境文件只参与 `agent-compose.yml` 渲染，不会改变 `--host`、认证等 CLI 连接配置。

### Daemon 数据库并发

在 SQLite 模式下，daemon 在启动 migration 期间只使用一个连接。migration 成功后，文件型
数据库默认最多使用四个运行期连接，使 WAL reader 可以和 writer 并发推进。可以将
`SQLITE_MAX_OPEN_CONNS` 设置为 `1` 到 `32` 之间的整数来覆盖该限制。无论配置值
是多少，内存 SQLite 数据库始终限制为一个连接。

增大连接数可以允许更多数据库操作并发执行，但不会增加 SQLite writer 数量：WAL
仍然只允许一个活跃 writer。因此，只有在连接等待指标表明确有需要，并且已经用部署
环境的写入负载验证后，才应设置高于默认值的连接数。`DB_DRIVER=postgres` 时这些
限制不适用。

### PostgreSQL 后端（单实例）

未设置 `DB_DRIVER` 时，SQLite 仍是默认后端，daemon 继续使用
`DATA_ROOT/data.db`。要使用外置 PostgreSQL，请同时设置：

```dotenv
DB_DRIVER=postgres
DB_URL=postgres://user:password@db.example.com:5432/agent_compose?sslmode=verify-full
```

`DB_URL` 只在 PostgreSQL 模式下读取，必须是 `postgres://` 或
`postgresql://` URL；`sslmode` 等 TLS 参数直接写在 URL 中。连接池由
`DB_MAX_OPEN_CONNS`（默认 10，最小 2）、`DB_MAX_IDLE_CONNS`（默认 5）、
`DB_CONN_MAX_LIFETIME`（默认 30m）和 `DB_CONNECT_TIMEOUT`（默认 10s）控制。
其中一条连接专门用于持有单实例锁。
daemon 不会把 URL 或密码写入日志或错误信息。PostgreSQL 模式下
`SQLITE_MAX_OPEN_CONNS` 不生效。

当前测试的 PostgreSQL 服务端版本为 17。PostgreSQL 模式目前明确只支持单实例。
daemon 启动时会在数据库上持有会话级
advisory lock；同一数据库上的第二个 daemon 会直接报错退出，而不是继续运行。
如果 PostgreSQL 重启，daemon 会在最多 30 秒内尝试重新获取该锁；如果锁被其他
实例拿走，或故障时间超过该窗口，daemon 会停止，而不是在没有锁的情况下继续服务。
这是为了保护当前的 scheduler、run 恢复、sandbox 投影、runtime 回调和流式模型：
它们仍假设只有一个 daemon 进程和一个节点本地 `DATA_ROOT`。PostgreSQL 不会让
这些能力变成集群安全；多副本部署仍不受支持。

daemon 会在事务级 advisory lock 下自动执行 PostgreSQL migration，因此并发启动
是安全的。运维也可以显式检查和执行：

```bash
agent-compose db status
agent-compose db migrate
```

如需迁移已有数据，请先停止 daemon，再把 SQLite 数据库拷贝到一个已迁移且为空的
PostgreSQL 目标库：

```bash
agent-compose db copy --source /data/data.db --to 'postgres://.../agent_compose?sslmode=require'
```

`db copy` 以只读方式打开 SQLite 源，要求源 schema 已是最新版本，拒绝非空目标库，
并逐表校验行数。SQLite 文件不会被修改，因此回退方式是停止 daemon 并移除
`DB_DRIVER`/`DB_URL`；切换后写入 PostgreSQL 的数据不会自动回到 SQLite。即使在
PostgreSQL 模式下，`DATA_ROOT` 仍需保留在节点上：sandbox、workspace、run 输入、
镜像缓存和 scheduler 产物仍存放在这里。

## 常见工作流

本地开发：

```bash
agent-compose up
agent-compose ps
agent-compose run reviewer --prompt "Review the current diff"
agent-compose logs reviewer --follow
agent-compose down
```

后台部署：

```bash
agent-compose -f /path/to/project/agent-compose.yml up
agent-compose -f /path/to/project/agent-compose.yml ps --all
agent-compose -f /path/to/project/agent-compose.yml logs --follow
```

远程 daemon：

```bash
agent-compose --host http://10.0.0.12:7410 project ls
agent-compose --host http://10.0.0.12:7410 -f /path/to/project/agent-compose.yml up
agent-compose --host http://10.0.0.12:7410 -f /path/to/project/agent-compose.yml logs --follow
```

## `project ls`：查看 project

查看当前 daemon 管理的所有 project。

```bash
agent-compose project ls
agent-compose project ls --limit 20 --offset 40
agent-compose project ls --verbose
agent-compose project ls --json
```

默认输出字段：

- `PROJECT`：project name。
- `CONFIG FILE`：配置文件路径。
- `REVISION`：当前 project revision。每次应用新的 spec 变更都会递增；连续重复
  apply 当前 spec 时保持同一个 revision。
- `AGENTS`：agent 数量。
- `SCHEDULERS`：scheduler 数量。
- `SERVICES`：project 关联服务数量。当前 project spec 尚未定义 service 模型，因此该列显示为 `-`。

`--verbose` 显示更多 daemon 已记录的信息，包括 project id、project root、spec hash、创建时间、更新时间和状态摘要。

选项：

| 参数 | 说明 |
| --- | --- |
| `--limit <n>` | 最多返回 n 个 project。未指定时 CLI 会自动翻页并读取完整列表。 |
| `--offset <n>` | 从指定 offset 开始读取 project。通常与 `--limit` 一起用于分页。 |
| `--verbose` | 显示更多列。 |

## `agent ls`：查看当前 project 的 agents

查看当前已应用 project 下的所有 agents。顶级 `ls` 是 `agent ls` 的别名。

```bash
agent-compose agent ls
agent-compose ls
agent-compose agent ls --json
```

`MODEL` 显示在没有请求级或 Session 级覆盖时，新一次运行将选择的模型。`MODEL SOURCE` 用于区分项目声明（`project`）、Agent 环境值（`agent_env`）、daemon 默认值（`daemon_default`）、provider 自身默认值（`provider_default`）和缺少必填模型（`unresolved`）。JSON 输出继续用 `model` 表示项目声明值，并新增 `resolved_model` 和 `model_source`；daemon 默认值不会写回项目配置。

`DRIVER` 显示 agent 声明的 runtime driver。省略 `driver` 的 agent 继承 daemon 默认值，文本中显示为 `inherit`；JSON 中该字段保持为空（省略）。运行记录和 sandbox 记录显示对应 runtime 实际解析出的 driver，在 Kubernetes 部署模式下可以是 `k8s`。

## `project up`：启动或更新 project

读取配置文件，将 project 应用到 daemon，并启动或更新 project 中的 scheduler 和服务。

```bash
agent-compose up
agent-compose project up
agent-compose -f /path/to/project/agent-compose.yml up
```

当前 `up` 的行为是将 project 应用到 daemon 后返回，project 后续由 daemon 管理。它不会 attach project 日志，也不提供 `-d/--detach` 参数。

省略 `driver` 的 agent 不再被规范化出合成的 `driver: docker` 默认值，因此升级后首次对这类项目执行 `up` 时，spec hash 会变化并产生一次新的 revision。显式声明 `driver` 的项目保持原有 hash。

Project 应用通过规范化后的 project name 解析，不再由 compose 文件路径决定。同名 compose 文件移动后再次执行 `up`，会更新 daemon 中原有 project，并保留其持久 ID 和历史。

如果升级时数据库中已有多个同名 project，系统会保留每个 project，并把其余记录确定性地改为可用的 `<name>-N`。操作这些 project 前应先查看 `project ls`，并在对应 compose 文件中使用迁移后分配的名称。

顶级 `up` 是 `project up` 的别名。

## `project down`：关闭 project

关闭当前 project，停止 scheduler、服务和运行中的 sandbox。

```bash
agent-compose down
agent-compose project down
agent-compose -f /path/to/project/agent-compose.yml down
```

顶级 `down` 是 `project down` 的别名。

注意事项：

- `down` 只影响当前 project。
- 使用 `-f` 或 `--project-name` 时，应确认定位到的是预期 project。
- 如果部分 sandbox 停止失败，命令返回非零退出码并说明失败项，同时保持 project 为 active，以便再次执行 `down`。

## `run`：运行 sandbox

为指定 agent 启动一个 sandbox，或在已有 sandbox 中继续运行。

```bash
agent-compose run <agent> --prompt "..."
agent-compose run <agent> --command "..."
agent-compose run <agent> --sandbox <sandbox> --prompt "..."
```

输入模式：

| 模式 | 用法 | 说明 |
| --- | --- | --- |
| prompt | `run <agent> --prompt "..."` | 向 agent provider 发送 prompt。 |
| command | `run <agent> --command "..."` | 启动或复用该 agent 的 sandbox 后通过 guest `agent-compose-runtime exec` 执行 shell 命令；命令 transcript 会实时输出，并写入该次 run 记录。 |
| prompt REPL | `run <agent> -i --prompt` | 从 stdin 逐行读取 prompt；每条非空输入创建一次 run，并复用同一个 sandbox。 |
| command REPL | `run <agent> -i --command` | 从 stdin 逐行读取 command；每条非空输入创建一次 run，并复用同一个 sandbox。 |
| sandbox 复用 | `run <agent> --sandbox <sandbox> --prompt "..."` | 在指定 sandbox 中继续运行。 |

prompt 输入必须使用 `--prompt`；非交互 run 必须选择 `--prompt` 或 `--command`。不再支持 positional prompt 参数。
不支持额外的位置参数。

选项：

| 参数 | 说明 |
| --- | --- |
| `--keep-running` | 运行结束后保留 sandbox runtime。 |
| `--sandbox <sandbox>` | 指定已有 sandbox。 |
| `--driver <name>` | 为新 sandbox 覆盖 runtime driver：`docker`、`boxlite` 或 `microsandbox`。省略时继承 daemon 默认值。`k8s` 和 `firecracker` 作为用法错误被拒绝；Kubernetes 部署模式会在 daemon 侧拒绝任何显式 driver。 |
| `--rm` | 运行结束后删除 sandbox。 |
| `--jupyter` | 为本次 run 启用 Jupyter；未设置时使用 agent YAML 默认，YAML 未设置时默认关闭。 |
| `--jupyter-expose` | 标记本次 run 的 Jupyter agent-compose proxy 入口为显式暴露意图；该参数不请求 runtime driver 暴露 host port，并会同时启用 Jupyter。 |
| `-d, --detach` | 将 run 提交给 daemon 后立即返回；输出 run id、初始状态和 `logs --follow` 查看命令。 |
| `-i, --interactive` | 进入 prompt 或 command REPL；必须与 `--prompt` 或 `--command` 组合。 |
| `-t, --tty` | 为交互式 command run 分配 TTY。 |
| `--label <key=value>` | 为该 run 附加 label；可重复。 |

示例：

```bash
agent-compose run reviewer --prompt "Review the staged changes"
agent-compose run builder --command "task build"
agent-compose run tester --command "task test" --keep-running
agent-compose run tester --command "task test" -d
agent-compose run reviewer -i --prompt
agent-compose run tester -i --command
agent-compose run reviewer --sandbox sandbox_123 --prompt "Continue the review"
agent-compose run reviewer --jupyter --jupyter-expose --prompt "Inspect the notebook state"
```

互斥规则：

- prompt、command 一次只能选择一种。
- 使用 `--prompt` 或 `--command` 时，不能再传额外位置参数。
- `run -d/--detach` 和 `run -i/--interactive` 互斥。
- `run -i/--interactive` 必须选择 `--prompt` 或 `--command`，不能与 `--json` 组合。
- REPL 中空行不会创建 run；输入 `/exit` 或 Ctrl+D 退出。
- REPL 不是 TTY/PTY 或运行中 stdin 透传；每条输入都是一次独立 `StreamAgentRun`，但复用同一个 sandbox。
- `--sandbox` 只能复用属于当前 project 和所选 agent 的 sandbox；跨 project 或跨 agent 复用会被拒绝，且不会修改或停止原 sandbox。
- `--driver` 只接受可选 driver（`docker`、`boxlite` 或 `microsandbox`）；`k8s` 是部署模式，`firecracker` 不可用，因此两者都会在发起任何 daemon 调用前失败。
- `--driver` 会为新建 sandbox 覆盖 agent 声明的 driver 和 daemon 默认值；省略时由 agent 定义或 daemon 默认值决定。
- detached run 可通过输出的 `agent-compose logs --run <run-id> --follow` 命令观察输出，也可继续使用 `stop`/`logs` 操作该 run。
- `run -i --prompt` 仅支持可复用 provider conversation 的 Codex、Claude、OpenCode、Pi 和 DSH（`dsh`、`deepseek`、`deepseek-harness`、`deepseek_harness`）。
- run 通常只有在 completion cleanup 成功后才进入终态。默认策略停止 sandbox；remove-on-completion 会完整删除由本 run 新建的 sandbox，但复用的 sandbox 只会停止；keep-running 是不执行清理的显式例外。
- cleanup 失败时 run 保持 `running` 并写入 `cleanup_error`，daemon 会立即重试并采用有上限的退避，重启后也会继续。重试有上限：达到次数上限后，run 会以首个 completion 写入者选定的终态落终态（成功执行或正常关闭 prompt 会话为 `succeeded`，中断执行中的 turn 为 `canceled`）并保留 `cleanup_error`，未完成的 completion 被放弃而不再无限重试。前台与流式调用在自身的完成等待 deadline 到达后停止等待并返回错误，错误中给出 run 停留的状态；run 本身仍由这些后台重试收敛。detached start 仍立即返回。
- daemon 无法持久化 run 的最终结果时，会以有上限的退避重试（即使调用方已退出仍会继续），且不会重新执行 agent 或 command。后续 stop 或中断请求不能替换完成处理器已接管的结果。重试耗尽后，run 被留在 `running` 且无归属的状态：此时 `StopRun` 返回 `failed_precondition`，重启则把 run 标记为 `failed`。结果在持久化之前只保存在内存中，因此 daemon 若在此之前崩溃仍会丢失它，恢复只能回落到现有的执行记录。关闭 daemon 时会报告仍未持久化的结果。
- `StopRun` 可能返回 `stop_requested=true` 而 run 仍为 `running`。对于 prompt interactive session，Engine 根据自身 turn 状态决定终态：turn 已完成后的空闲会话正常关闭并提交 `succeeded`；执行中的 turn 被中断并提交 `canceled`；执行自身报错则提交 `failed`。请求中的 reason 只用于审计，不参与状态选择。command 与非交互 run 保持原有取消语义。配置的 cleanup 完成后才提交终态；daemon 重启后遗留的 running/pending run 也通过同一路径在清理后变为 `failed`，错误为 `daemon interrupted`。
- `StopRun` 发现非终态 run 既没有活跃执行者，也没有待处理的完成结果时，会返回 `failed_precondition`，明确提示缺少恢复责任方。完成处理器已接管的 run 会保留原结果并继续收尾。
- 卡住的 cleanup 也可以显式放弃，见 `abandon-completion`。

## `abandon-completion`：结束 cleanup 无法收敛的 run

结束一条已进入 cleanup 阶段但无法成功的 run，例如集群或 runtime 已永久不可达。当后台 cleanup 重试有上限仍无法完成时，这是操作者的退出路径。

```bash
agent-compose abandon-completion <run>
agent-compose abandon-completion <run> --reason "kubeconfig points at a deleted cluster"
```

| 参数 | 说明 |
| --- | --- |
| `--reason <text>` | 随被放弃的 cleanup 一起记录的说明。 |

规则：

- run 会以首个 completion 写入者选定的终态落终态（`succeeded`、`failed` 或 `canceled`），不再停在 `running`，同时释放未完成的 completion。
- 记录的 `cleanup_error` 会说明 cleanup 被操作者放弃、sandbox runtime 可能仍然存在；其中也会保留重试循环最后记录的 cleanup 错误，因为被释放的 completion 不再持有它。
- 该命令不会停止或删除 sandbox runtime。请另行清理，例如 `sandbox stop`、`sandbox rm` 或 driver 自带工具。
- 如果该 run 已有一次 cleanup 尝试在进行中，命令会等它返回后再落终态；也就是说响应时间由这次尝试决定，而不是由重试计划决定。
- 仍在执行的 run 请使用 `stop`，该路径仍会清理 runtime；对这类 run 执行放弃会返回 `failed_precondition`。
- run 已是终态时命令退出码为 0，并输出 `already terminal; nothing was abandoned`，因此在响应丢失后重试是安全的。
- 放弃是操作者的决定，而不是修复：runtime 保持原状，run 记录是「它可能仍然存在」的唯一说明。

示例：

```bash
agent-compose abandon-completion run_123
agent-compose abandon-completion run_123 --reason "cluster deleted during incident"
agent-compose abandon-completion run_123 --json
```

## `scheduler`：调用、查看和操作 project scheduler

```bash
agent-compose scheduler ls [agent]
agent-compose scheduler invoke <scheduler-ref> [--payload <json>]
agent-compose scheduler trigger <scheduler-ref> <trigger-ref> [--payload <json>] [--detach]
agent-compose scheduler runs [scheduler-ref] [--trigger <trigger-ref>] [--status <status>] [--limit <n>]
agent-compose scheduler logs [run-ref] [--run <run-ref>] [--scheduler <scheduler-ref>] [--trigger <trigger-ref>] [--tail <n>]
agent-compose scheduler prune [--scheduler <scheduler-ref>] [--trigger <trigger-ref>] [--status <terminal-statuses>] [--older-than <duration>] [--force]
agent-compose scheduler inspect <scheduler-or-trigger-or-run-ref> [--scheduler <scheduler-ref>]
```

- `scheduler ls` 同时列出声明式 scheduler 配置的 trigger 和 scheduler script 注册到系统中的 trigger。
- `scheduler invoke` 在前台调用显式脚本型 scheduler 的默认执行入口；它不创建 trigger run 历史、持久化外层日志或 artifacts。原有 `scheduler run` 命令已直接移除。
- `scheduler trigger` 手动执行指定 trigger；使用 `--detach` 时会返回一个可继续 inspect 或 stop 的持久化 trigger run。
- `scheduler trigger --payload '{"key":"value"}'` 将 JSON payload 传给 scheduler trigger handler。
- `scheduler runs` 只列出外层 trigger run；`scheduler.agent()` 创建的内层 agent run 仍由普通 run 命令管理。默认返回全部匹配记录，只有显式设置 `--limit` 才限制最终数量；status 可选 `running`、`succeeded`、`failed`、`canceled`、`skipped`。
- `scheduler runs` 的 TRIGGER 列会显示声明式 trigger 的名称并附带短 trigger id（`hourly-status (8fdd8df0d707)`）。脚本式 trigger 仍显示其注册 trigger id（该 id 本身即可读）；trigger 已从当前定义中删除的历史 run 回退显示完整 trigger id。`scheduler runs --json` 用 `trigger_name` 输出同一个名称，`trigger_id` 保持原值不变。
- `scheduler logs` 默认输出当前所有 scheduler 的全部 trigger run 外层结构化事件。`--tail N` 选择全局最新 N 条匹配事件并按从旧到新输出；`--tail -1` 表示全部，`--tail 0` 表示不输出。这里不包含 Invocation 日志或内层 agent transcript。
- 命令完成事件的 message 只提供最多 16 KiB 的尾部预览（含截断提示）。`scheduler logs --tail` 限制事件条数，不会展开预览；完整命令 cell 输出使用 `logs --sandbox` 或 `FollowRunLogs(scheduler_run_id, cell_id)` 读取。
- 命令输出中不是合法 UTF-8 的字节，在 `scheduler logs` 的事件 message 以及持久化的 message 文本中都会以 U+FFFD（`�`）替换字符呈现。单个坏字节不会导致整条响应失败；run artifacts 仍保留原始字节。
- `scheduler runs/logs --trigger` 会优先按当前定义解析名称和短 ID。Trigger 被删除或改名后，只要仍有持久化的 trigger run 历史，就可以继续用其精确 ID 查询；同一历史 ID 属于多个 Scheduler 时，`runs` 需要增加 Scheduler 位置参数，`logs` 需要增加 `--scheduler`。
- `scheduler prune` 清理外层 trigger run 历史及其直属 scheduler event、event delivery/link 和规范 run artifacts。默认匹配当前 project 中全部 `succeeded`、`failed`、`canceled`、`skipped` 终态 trigger run；可用 `--scheduler`、`--trigger`、`--status`、`--older-than` 缩小范围。命令默认只 dry-run，只有 `--force` 才真正删除。running run、Invocation、内层 agent run、topic event、sandbox、scheduler state 和 sticky binding 都会保留。历史 Trigger ID 与 `runs`/`logs` 使用相同的“当前定义优先”解析规则。
- daemon 启动时会先把上一次进程中断后遗留的外层 `running` trigger run 收敛为 `failed`，并记录 daemon-interrupted scheduler event；之后它才能按普通终态历史参与 prune。
- 启动对账的每个阶段使用独立的 30 秒预算，并响应 daemon 取消。中断的 Scheduler Run 无法恢复时，启动会在 Scheduler 和事件派发开始前失败；应处理日志中的存储或超时错误后重启，避免无执行归属的 Run 持续占用调度名额。
- 控制面另提供 `ProjectService.RemoveRunHistory`，以完整 Project/Run 身份精确删除终态历史及其专属材料；它不是新的 CLI 子命令。必须先删除关联沙箱；仍有沙箱材料、审计归档、运行/收尾或共享引用时拒绝。共用同一沙箱（包括默认 sticky 沙箱策略）的 Run 历史目前无法通过该接口删除。材料清理失败可用同一身份重试，不能将任意 `NotFound` 当作成功。它不改变 `scheduler prune` 的批量范围与保留规则。
- 精确历史删除先将 Scheduler 材料原子改名至同级保留目录 `.history-removing-<run_id>`，再递归清理。目录扫描和递归清理不持有数据库写锁，递归清理也不占用数据库连接。同一历史的范围被并发修改时需要以同一身份重试，无关的数据库提交不受影响；清理和最终校验成功前始终保留历史，daemon 重启后也能继续重试。
- `scheduler inspect` 只接受一个 scheduler 名称/ID、trigger 名称/ID 或外层 trigger run ID。多个 scheduler 存在相同 trigger reference 时，使用 `--scheduler <scheduler-ref>` 消歧；旧双位置参数形式不再支持。
- 当前 `scheduler runs` 和 `scheduler logs` 会收齐 unary cursor pages 后一次性渲染；streaming/follow 能力留到单独修改中实现。

## `ps`：查看 sandbox

查看当前 project 下的 sandbox。默认只显示运行中的 sandbox。使用 `--all` 时仍限定当前 project，但会包含所有状态。
该 project 必须已经存在于 daemon 中；执行 `agent-compose down` 后，需要先重新执行 `agent-compose up`，再使用 `ps`。
使用 `--project-name <name>` 时，会直接选择 daemon 中已有的 project；即使同时指定 `--file`，已部署项目选择也不会读取 compose 文件。本地编排命令仍要求 compose 文件；`up` 和 `project up` 会拒绝 `--project-name`，`config` 也不会用它修改 compose project 名称。

```bash
agent-compose ps
agent-compose ps -a
agent-compose ps --all
agent-compose ps --status running
agent-compose ps --status stopped,failed
agent-compose ps --verbose
agent-compose ps --json
```

选项：

| 参数 | 说明 |
| --- | --- |
| `-a, --all` | 显示当前 project 中所有状态的 sandbox。 |
| `--verbose` | 显示更多列。 |
| `--status <status>[,<status>...]` | 按 `pending`、`running`、`stopped`、`failed` 或 `deleting` 过滤；逗号分隔的每个非空值都必须合法。 |
| `--label <key=value>` | 按 run label 过滤；可重复，多个 label 之间为 AND 关系。 |

默认输出字段：

- `SANDBOX`
- `AGENT`
- `STATUS`
- `RUN`
- `CREATED`
- `UPDATED`

`--verbose` 增加 project、driver、image、Jupyter、workspace 和错误摘要等信息。
其中显示的 driver 是该 sandbox 实际解析出的 runtime driver；Kubernetes 部署模式下为 `k8s`。

## `sandbox`：管理 sandbox

使用 `sandbox` 命令组可以在同一个命名空间下管理当前 project 的 sandbox。兼容入口 `ps`、`stop`、`resume` 和 `rm` 仍然可用。

```bash
agent-compose sandbox ls
agent-compose sandbox ls --all --json
agent-compose sandbox stop <sandbox>
agent-compose sandbox stop --graceful --grace-period 10s <sandbox>
agent-compose sandbox resume <sandbox>
agent-compose sandbox rm <sandbox>
agent-compose sandbox rm --force <sandbox>
agent-compose sandbox prune
agent-compose sandbox prune --older-than 7d
agent-compose sandbox prune --status failed --json
agent-compose sandbox prune --agent worker --driver microsandbox --force
agent-compose sandbox prune --include-orphans
```

子命令：

| 命令 | 说明 |
| --- | --- |
| `sandbox ls` | 等价于 `ps`；支持 `--all/-a`、`--status`、`--label`、`--verbose` 和 `--json`。 |
| `sandbox stop <sandbox...>` | 等价于 `stop`；停止一个或多个 sandbox。默认仍为 force；使用 `--graceful` 时会先终止 active guest JS runtime execution。 |
| `sandbox resume <sandbox...>` | 等价于 `resume`；恢复一个或多个 stopped sandbox。 |
| `sandbox rm <sandbox...>` | 等价于 `rm`；删除一个或多个 sandbox。仅在确认要删除 running sandbox 时使用 `--force`。 |
| `sandbox prune` | 对当前 project 中 stopped 或 failed sandbox 做 dry-run 清理预览；使用 `--force` 才会删除匹配项。 |

`sandbox prune` 参数：

| 参数 | 说明 |
| --- | --- |
| `--status <status>[,<status>...]` | 覆盖默认的 `stopped,failed` 状态过滤。`deleting` 也被接受，用于清理删除过程被中断后停在该中间态的记录；`running` 和 `pending` 会被拒绝，running sandbox 请使用 `sandbox rm --force <sandbox>`。 |
| `--agent <agent>` | 只匹配指定 agent name 的 sandbox。 |
| `--driver <docker|boxlite|microsandbox|k8s>` | 只匹配指定 runtime driver 的 sandbox（Kubernetes 部署模式下使用 `k8s`）。省略时匹配所有 sandbox。 |
| `--older-than <duration>` | 匹配 `updated_at` 早于指定时长的 sandbox；缺少 `updated_at` 时回退使用 `created_at`。时长示例：`7d`、`168h`。 |
| `--include-orphans` | 同时扫描 daemon 全局、在任何 project 中都已无 sandbox 记录的受管 runtime 残留。 |
| `--force` | 实际删除匹配的 sandbox。不带该参数时，`sandbox prune` 只做 dry-run。 |

行为规则：

- 不带 `--include-orphans` 时，`sandbox prune` 只处理当前 compose project 的 stopped/failed sandbox 记录，且不会扫描 driver 残留。
- 带 `--include-orphans` 时，`--driver`、`--older-than` 同时过滤记录和残留；`--status`、`--agent` 只过滤记录。任何仍关联已知 sandbox 记录的 runtime 资源都不会成为 orphan。
- ownership 不完整、manifest 损坏、路径越界、仍 active 或 schema 未知的残留会显示为不可删除；即使 `--force` 也只会 skipped。
- `sandbox prune` 调用 daemon 的 `SandboxService.PruneSandboxes` use case，删除 sandbox 自有 runtime/data，不删除共享 cache artifact；cache inventory 仍由 `cache prune` 或 `cache rm` 管理。
- forced prune 中某个 sandbox 删除失败时，命令会继续处理后续匹配项，输出 skipped 项，并以非零退出码结束。失败的记录会回滚到删除尝试之前的状态，从而保持可见、可重试，而不是停在 `deleting`；skipped 原因里带有 runtime 报错，因为运行时对象可能仍然存在。

`sandbox stop` 会应用 sandbox 创建时快照的 stopped-runtime 策略：`retain` 保留可恢复的 driver state；`remove` 先确认最近一次启动已经停止，再释放私有 runtime，同时保留 sandbox 的持久数据。为保持兼容，默认行为是立即 force stop。使用 `--graceful` 时，daemon 会拒绝新的 execution，向每个 active `agent-compose-runtime` 进程发送 `SIGTERM`，等待 JS runtime 取消 provider、执行已有的 `finally` 清理、持久化部分输出并退出。默认 grace period 为 10 秒，可通过 `SANDBOX_GRACEFUL_STOP_TIMEOUT` 修改；单次请求可用 `--grace-period` 覆盖，最大 5 分钟。等待超时或发送信号失败时，daemon 会先强制终止已跟踪 execution，再停止 sandbox。文本与 JSON 输出会给出 `graceful`、`forced-after-grace-timeout` 或 `forced-after-grace-error`。只要 sandbox 最终成功停止，升级为 force 仍属于成功的停止操作，因此 API 和 CLI 都返回成功，并保留 outcome 用于观测；只有 sandbox 本身无法停止时才返回错误。

Graceful stop 只覆盖由当前 daemon 进程启动并跟踪的 active guest execution；它不提供持久 cleanup hook、daemon 重启后的进行中 stop 恢复，也不管理 guest 内的 out-of-band process。

可使用 `agent-compose inspect sandbox <sandbox> --json` 查看有效策略和 release 状态。`sandbox rm` 在 `<SANDBOX_ROOT>/.lifecycle` 写入持久 deletion journal；running sandbox 必须显式使用 `--force`，删除会按可恢复阶段清理 driver resource、sandbox accessories、sandbox 目录和 metadata。处于 `DELETING` 的 sandbox 不能 resume，也不能接收新的 exec/run；daemon 启动时只继续未完成的 deletion journal，不会猜测或自动删除普通历史残留。删除阶段失败时，`sandbox rm` 会如实返回错误并把该 sandbox 记录回滚出 `DELETING`、恢复到删除前的生命周期状态——原本 `failed` 的仍是 `failed`，stop 已成功的则回到 `stopped`——因此删除失败既不会抹掉 `sandbox ls -a` 中可见的生命周期状态，也不会长期留下一个 `DELETING` 的 sandbox；只有 daemon 退出导致中断的删除会保持 `DELETING`，并由 daemon 启动时继续该 journal。

新建 sandbox 的目录位于 `<SANDBOX_ROOT>/<年>/<月>/<日>/<sandbox-id>`，日期取创建时 daemon 的本地日历时间，metadata 时间戳仍使用 UTC。升级时不会迁移已有的扁平 `<SANDBOX_ROOT>/<sandbox-id>` 目录，新版本仍可继续使用这些目录。旧版 daemon 不会扫描日期分层布局，因此降级后无法发现升级后新建的 sandbox，恢复新版本后可重新使用。如部署要求稳定的日期边界，应为 daemon 配置一致的 `TZ`。

## `stats`：查看 sandbox 资源统计

查看运行中 sandbox 的资源统计快照。未指定 sandbox 参数时，显示当前 compose project 下所有 running sandbox 的统计。
project 级 stats 要求该 project 已存在于 daemon 中；执行 `agent-compose down` 后，需要先重新执行 `agent-compose up`，再使用不带 sandbox 参数的 `stats`。

```bash
agent-compose stats
agent-compose stats --json
agent-compose stats <sandbox>
agent-compose stats <sandbox> --json
```

输出字段包括 CPU 百分比、memory usage/limit/percent、network rx/tx、block read/write、uptime、driver 和 sampled_at。不同 runtime driver 无法提供的字段会在文本表格中显示 `-`，在 JSON 中保留稳定 key，并以 `value: null` 和 `status: unknown` 或 `status: unavailable` 表达。

driver 没有稳定 stats 能力入口时，命令会返回 unsupported，而不是普通 execution failed。

## `stop`：停止 sandbox

停止一个或多个 sandbox。

```bash
agent-compose stop <sandbox>
agent-compose stop <sandbox> [<sandbox N>]
agent-compose stop --graceful [--grace-period 10s] <sandbox>
agent-compose stop --force <sandbox>
```

示例：

```bash
agent-compose stop sandbox_123
agent-compose stop sandbox_123 sandbox_456
agent-compose stop --graceful --grace-period 20s sandbox_123
```

`--graceful` 与 `--force` 互斥。不指定模式或显式使用 `--force` 都保留原有 force 行为。graceful outcome 与限制见上方 `sandbox stop` 说明。

## `resume`：恢复 sandbox

恢复一个或多个 sandbox 运行。

```bash
agent-compose resume <sandbox>
agent-compose resume <sandbox> [<sandbox N>]
```

示例：

```bash
agent-compose resume sandbox_123
agent-compose resume sandbox_123 sandbox_456
```

## `rm`：删除 sandbox

删除一个或多个 sandbox。

```bash
agent-compose rm <sandbox>
agent-compose rm <sandbox> [<sandbox N>]
agent-compose rm --force <sandbox>
```

选项：

| 参数 | 说明 |
| --- | --- |
| `--force` | 强制删除 running 状态的 sandbox。 |

行为规则：

- 删除非 running 状态的 sandbox 时，`rm` 会删除 sandbox 记录和相关运行态资源。
- 对 running 状态的 sandbox 执行 `rm` 会失败，并提示 sandbox is running。
- sandbox 仍被活跃 project run（`pending` 或 `running`）使用时，`rm` 会以 sandbox is in use 错误拒绝删除，sandbox 保持不变。
- 如果确认要删除 running sandbox，必须显式使用 `--force`。强制删除会先停止 sandbox，再删除相关资源。
- 对仍有活跃 project run 的 sandbox 执行强制删除会中断这些 run：sandbox 仍会被删除，响应中会列出被中断的 run ID。
- 删除 sandbox 不会删除 project 配置。

示例：

```bash
agent-compose rm sandbox_123
agent-compose rm sandbox_123 sandbox_456
agent-compose rm --force sandbox_789
```

## `exec`：在 sandbox 中执行命令

在运行中的 sandbox 内执行命令，语义类似 `docker compose exec`。

```bash
agent-compose exec <sandbox> -- <command> [args...]
agent-compose exec <sandbox> --command "..."
agent-compose exec <sandbox> --prompt "..."
```

选项：

| 参数 | 说明 |
| --- | --- |
| `--command "..."` | 以 flag 形式传入 shell 命令，等价于在 sandbox 中执行 `bash -lc "..."`。 |
| `--prompt "..."` | 在已有 sandbox 中执行一次 agent prompt，输出回复后退出；增加 `-i`（以及可选的 `-t`）进入多轮 attach 会话。 |
| `-i, --interactive` | 将 stdin 接入 sandbox command。 |
| `-t, --tty` | 为交互式 exec 分配 TTY。 |
| `--cwd <path>` | 指定 sandbox 内工作目录。 |
| `--run <run-id>` | 兼容旧目标选择参数，会输出 deprecated warning；新命令应使用 `exec <sandbox>`。 |

位置参数 `<sandbox>` 与已弃用的 `--run` 目标互斥。如果同时提供，`exec` 会在解析任一目标或发送执行请求之前返回用法错误。

示例：

```bash
agent-compose exec sandbox_123 -- pwd
agent-compose exec sandbox_123 -- bash -lc "task test"
agent-compose exec sandbox_123 --command "git status --short"
agent-compose exec sandbox_123 --prompt "总结当前 workspace"
agent-compose exec sandbox_123 --cwd /workspace --command "pwd"
```

`exec` 与 `run --command` 使用同一套 guest `agent-compose-runtime exec` command output 路径。文本模式把 command stdout 输出到本机 stdout，把 command stderr 输出到本机 stderr，并经过 host 侧 marker filtering；不会额外 echo host wrapper command。`--json` 不输出流式 output，只输出最终 result。`exec` 不创建 `ProjectRun`；需要 run 审计、`logs` 或 run artifact 时使用 `run --command`。

## `logs`：查看日志

查看当前 project 下 agent、sandbox 或 run 的日志。默认展示 project 下所有 agent 日志。

当前 `logs` 基于 agent-compose v2 RunService 返回的 run log artifact 展示。`--follow` 由服务端按 `logs_path` 指向的日志文件增量读取；普通查看会使用 run 记录中的输出和 artifact 汇总。它不会默认读取 Codex、Claude 等 provider 的私有日志文件。

```bash
agent-compose logs
agent-compose logs <agent>
agent-compose logs <project|agent|run|sandbox-id>
agent-compose logs --agent reviewer
agent-compose logs --run <run-id>
agent-compose logs --sandbox <sandbox>
agent-compose logs --event <evt-id>
agent-compose logs --follow
agent-compose logs -n 100
agent-compose logs -t
```

选项：

| 参数 | 说明 |
| --- | --- |
| `-n, --tail <n>` | 只显示 run output 的最后 N 行，文本和 JSON 输出一致。 |
| `--follow` | 持续跟随日志输出。 |
| `-t, --timestamp` | 文本输出显示 run 级时间戳。当前没有逐 chunk 时间戳，会使用该 run 的 `completed_at`、`updated_at`、`started_at` 中最合适的可用时间。 |
| `--agent <agent>` | 按 agent 过滤。 |
| `--run <run-id>` | 按 run 过滤。 |
| `--sandbox <sandbox>` | 显示在这个 sandbox 里执行过的内容：它的 run，以及 scheduler run 的 shell/exec cell，按开始时间从旧到新排列，各自带行前缀（步骤为 `<agent>-cell-<id>`）。`--tail` 对每一项分别生效。cell 日志按当前内容输出，`--follow` 只跟随 run。 |
| `--event <evt-id>` | 按事件总线事件 ID（`evt_...`）过滤，展示该事件及其关联事件触发的 run。 |

`logs --sandbox --json` 在有 Agent Run 的 sandbox 中保留原有 `runs` 文档，
并新增 `cells` 数组。命令 cell 包含 `cell_id`、`scheduler_run_id`、`content`
和 `log_available`，不会被伪装为 Agent Run。只有 shell/exec 的 sandbox 保留
`sandbox_id`、`output`、`events`，并在有命令 cell 时增加相同的 `cells` 数组。日志不可用时返回
`log_available: false`，不再静默遗漏。其他 `logs --json` 选择器的结构保持不变。

`scheduler logs --run ID` 仍返回 scheduler 事件。Agent 调用的 started、completed、
failed 事件通过 `payload.projectRunId` 提供子 Agent Run ID，用
`logs --run CHILD_ID` 可读取完整日志。shell/exec 内的 SDK Agent 调用记录在命令
cell 日志中，不额外创建子 Agent Run。

`--run` 和 `--sandbox` 是互斥的资源选择器。同时指定二者会返回用法错误，且不会发送日志请求。

`--event` 只接受完整事件 ID，不支持前缀匹配。daemon 服务端会解析该事件、其子孙事件及共享 correlation id 的事件，返回关联的 agent run，因此 `--event` 不能与 `--run` 或 `--sandbox` 同时使用。`--event --follow` 只跟随查询时已知的 run，不会自动发现之后新建的 run。`logs --json` 不能与 `--follow` 同时使用（用法错误），因此 `--event` 的 JSON 输出恒为单次快照。事件没有关联 run 时输出提示（JSON 模式输出空文档）并正常退出。`--event` 与 `--agent` 组合时由服务端过滤该 agent 的 run；过滤后没有 run 时输出同样的提示。

事件作用域上限为 1000 个事件（与事件 trace 视图一致）。若某事件的子孙事件与其 correlation 关联事件合计超过上限，超出部分事件——以及仅关联到它们的 run——不会出现在结果中；此时 CLI 会在 stderr 输出警告，`ListRuns` 响应也会通过 `event_scope_truncated` 字段标记截断。超大规模事件链建议改用事件 trace 视图排查。

示例：

```bash
agent-compose logs
agent-compose logs reviewer
agent-compose logs --agent reviewer --tail 200
agent-compose logs --sandbox sandbox_123 --follow -t
agent-compose logs --run run_123 --json
agent-compose logs --event evt_0e1c7bd2-8f5a-4c1d-9b3e-2f6a7d8c9e01
```

## `inspect`：查看资源详情

查看 project 下资源、daemon image 或 runtime cache item 的详细信息。
`inspect project` 和 `inspect agent <agent>` 要求该 project 已存在于 daemon 中；执行 `agent-compose down` 后，需要先重新执行 `agent-compose up`，再使用它们。

```bash
agent-compose inspect project
agent-compose inspect project <project-name|project-id|short-id>
agent-compose inspect <project|agent|run|sandbox|image|cache>
agent-compose inspect agent <agent>
agent-compose inspect run <run-id>
agent-compose inspect sandbox <sandbox>
agent-compose inspect image <image>
agent-compose inspect cache <cache-id>
agent-compose inspect volume <volume>
```

当唯一参数是完整 ID 或十六进制短 ID 时，`inspect` 会通过 daemon 自动识别资源类型。名称仍需使用显式类型形式；短 ID 命中多个资源时，命令会报告歧义及候选资源类型。

对于 `inspect project <project-ref>`，位置参数中的 project ref 优先于 `--project-name` 和 `--file`。CLI 会先按精确 project name 解析，再按完整 ID 或唯一 short ID 解析；如果显式 ref 不存在或存在歧义，命令会直接失败，不会回退到 flag 或当前 Compose 文件选中的 project。不提供位置参数时，`inspect project` 继续使用常规的已部署 project 选择规则。

说明：

- `inspect project` 查看 project spec、revision、agent、scheduler 等信息。
- `inspect agent <agent>` 查看 agent 配置和运行摘要。
- `inspect run <run-id>` 查看一次 run 的详情。
- `inspect sandbox <sandbox>` 查看 sandbox/runtime 详情。
- `inspect image <image>` 查看镜像详情。
- `inspect cache <cache-id>` 查看一个 daemon runtime cache item，包括引用、阻止删除原因和 warnings。
- `inspect volume <volume>` 查看一个 daemon volume，包括 driver、label、option 和所属 project。

Project 和 agent 的 inspect 输出包含两个独立视图：

- `declared_config`：daemon 当前 project revision 中保存的完整脱敏配置，或其中被选中 agent 的配置。这是规范化后的已部署声明，不是即时读取的本地 YAML，也不是历史 run 的配置快照。daemon 未提供声明时，此字段为 `null`，CLI 不会用摘要字段拼装配置。项目级变量和命名资源可通过 `inspect project` 查看。
- `runtime`：daemon 当前的资源信息。project 包含 `summary`、`agents`、`schedulers`；agent 包含当前 agent 记录，包括可用性、健康状态、当前/最近 run 摘要、`resolved_model`、`model_source` 和当前的 `scheduler_enabled`。解析后的 model 是新 run 在没有请求或 session 覆盖时的默认选择，不一定是现有 sandbox 使用的 model。多次请求获得的运行状态不构成原子快照。

原有顶层 project、agent、scheduler 摘要以及最近 run、sandbox 字段继续保留以兼容已有使用方式。有效状态应优先读取 `runtime`；旧顶层 agent 摘要中的调度开关反映 apply 时的声明。新增视图采用 protobuf JSON，字段名使用 snake_case，枚举使用名称。project 和 agent inspect 无论是否指定 `--json` 都输出 JSON。

脚本默认完整输出，不按长度截断。对 project 或 agent 使用 `--omit-scripts`，可省略 `declared_config` 中非空的 `scheduler.script` 正文；`omitted_scripts` 数组会列出被省略字段的路径、原始 UTF-8 字节数和 SHA-256。空脚本仍保留为空，其他配置和运行状态不受影响。通过资源 ID inspect 时也支持此选项。例如：

```bash
agent-compose inspect agent reviewer --omit-scripts
agent-compose inspect project --json > project-details.json
```

标记为 secret 的环境变量/header 值，以及 workspace、skill、OctoBus 的结构化凭据会显示为 `********`。脚本源码和其他自由文本不扫描内嵌凭据；应使用 secret 配置字段，避免把凭据硬编码到脚本中。

当 sandbox 保存了 workspace 快照时，`inspect sandbox` 会提供安全的 `workspace_delivery` 信息。`mode` 为 `copy` 或 `mount`；mount 还会显示 daemon 解析后的源目录 `source_path`、相对 guest workspace 的 `target`，以及 `read_only`。现有 `workspace_path` 仍指向 sandbox 自有目录。copy 快照不暴露私有源目录，输出中不包含 workspace 凭据或原始配置。缺少交付元数据时省略该字段；损坏的快照显示 `mode: unknown`。

```json
"workspace_delivery": {
  "mode": "mount",
  "source_path": "/srv/project/source",
  "target": "reference",
  "read_only": true
}
```

## 镜像命令

管理 daemon 或当前 project 相关的镜像。

```bash
agent-compose image ls
agent-compose image pull
agent-compose image pull <image>
agent-compose image build [agent...]
agent-compose image rm <image>
agent-compose image inspect <image>
```

命令说明：

- `image ls`：列出镜像。
- `image pull`：拉取当前 project 中所有 agent 引用的镜像。
- `image pull <image>`：拉取指定镜像；如果本地 OCI image backend/store 已存在该镜像，会直接成功并输出 skipped/already exists warning，不会再次 pull。
- `image build [agent...]`：构建所有 project agent 配置的镜像；提供 agent 名称时只构建指定 agent 的镜像。
- `image rm <image>`：删除镜像 metadata/store entry。OCI 模式下只删除逻辑 metadata ref；无引用的物理 manifest/blob 由 CacheService 显式回收。该命令不删除 materialized 或 runtime-derived cache。
- `image inspect <image>`：查看镜像详情。

以下顶层命令是对应 `image` 子命令的快捷别名：

| 顶层快捷别名 | Image 命令 |
| --- | --- |
| `images` | `image ls` |
| `pull [image]` | `image pull [image]` |
| `build [agent...]` | `image build [agent...]` |
| `rmi <image>` | `image rm <image>` |
| `inspect image <image>` | `image inspect <image>` |

常用选项：

| 命令 | 参数 | 说明 |
| --- | --- | --- |
| `image ls` | `-a, --all` | 显示全部镜像。 |
| `image ls` | `--query <text>` | 按镜像引用过滤。 |
| `image pull` | `--platform <os/arch[/variant]>` | 指定拉取平台。 |
| `image build` | `-t, --tag <name[:tag]>` | 添加输出镜像 tag。 |
| `image build` | `--dockerfile <path>` | 覆盖配置中的 Dockerfile。 |
| `image build` | `--target <stage>` | 指定 Dockerfile target stage。 |
| `image build` | `--build-arg <key=value>` | 设置构建变量，可重复提供。 |
| `image build` | `--platform <os/arch[/variant]>` | 指定构建平台。 |
| `image build` | `--no-cache` | 禁用构建缓存。 |
| `image build` | `--pull` | 始终尝试拉取更新的基础镜像。 |
| `image rm` | `--force` | 强制删除镜像。 |
| `image rm` | `--prune-children` | 请求 image backend 清理 child images。OCI cache 当前会返回 warning，不删除 blobs，也不删除 runtime/materialized cache。 |

## Cache 命令

查看并显式清理 daemon runtime cache inventory。只有 daemon 会扫描 cache path 并执行删除；CLI 只发送过滤条件并展示结果。

```bash
agent-compose cache ls
agent-compose cache inspect <cache-id>
agent-compose cache prune
agent-compose cache rm <cache-id>
agent-compose inspect cache <cache-id>
```

Cache domain 在 CLI 中用 `--type` 表示：

- `oci`：daemon OCI image store 中的物理 manifest、blob 和中断项。
- `materialized`：从镜像派生出的 runtime 输入，例如 BoxLite OCI layout 或不可变的 Microsandbox qcow2 母盘。
- `runtime`：driver home 下可跨 sandbox 复用的 runtime-derived image。
- `skill`：content-addressed skill artifact 及中断的临时/lock 项。

保护状态：

- `active`：正在被 running/resuming runtime 使用，永不删除。
- `referenced`：存在 `REQUIRED` 引用，例如 OCI metadata 或 running/stopped sandbox dependency。即使带 `--force` 也不可删除。`ADVISORY` 引用只用于展示，不阻止删除。
- `unused`、`expired`、`orphaned`：设置 `--force` 后可删除。
- `unknown`：引用或安全检查不完整，永不删除。

常用选项：

| 命令 | 参数 | 说明 |
| --- | --- | --- |
| `cache ls`, `cache prune` | `--driver <docker|boxlite|microsandbox|all>` | 按 runtime driver 过滤。 |
| `cache ls`, `cache prune` | `--type <oci|materialized|runtime|skill>` | 按 cache type 过滤。 |
| `cache ls`, `cache prune` | `--status <active|referenced|unused|expired|orphaned|unknown>` | 按保护状态过滤。 |
| `cache prune` | `--unused`, `--orphaned`, `--expired` | status 快捷参数；彼此互斥，也不能与 `--status` 同用。 |
| `cache prune` | `--older-than <duration>` | 匹配超过指定时长的 cache，例如 `7d` 或 `168h`。 |
| `cache prune`, `cache rm` | `--force` | 实际删除符合条件的 item。没有 `--force` 时两个命令都是 dry-run。 |

示例：

```bash
agent-compose cache ls --type materialized
agent-compose cache inspect <cache-id>
agent-compose cache prune --driver boxlite --unused
agent-compose cache prune --type skill --orphaned --force
agent-compose cache prune --expired --force
agent-compose cache prune --older-than 7d --force
agent-compose cache rm <cache-id> --force
```

`CACHE_TTL` 默认 `168h`，设为 `0` 会禁用 expired 判定；TTL 不会触发后台或启动时删除，必须显式执行 `cache prune --expired --force`。`--older-than` 仍是独立过滤条件。`cache prune` 和 `cache rm` 默认 dry-run；`--force` 只授权执行，不能绕过 `active`、`referenced` 或 `unknown` 保护。BoxLite runtime ABI 仍不提供安全 image remove/prune，因此 runtime image inventory 只读；Microsandbox 共享 image 使用 SDK inventory/remove API。`sandbox prune` 不删除 cache artifact。

Microsandbox 根文件系统使用 `DATA_ROOT/image-cache` 下的不可变 qcow2 母盘，并为每个 sandbox 在 `MICROSANDBOX_HOME/rootfs-disks` 下创建私有 qcow2 子盘。只要任何 rootfs sidecar 仍指向母盘，该母盘就会被标记为 referenced 且不可删除。stop/resume 保留私有子盘；sandbox remove/prune 删除子盘及其 ownership sidecar。母盘与子盘记录的是 daemon 挂载命名空间中的路径，因此备份和迁移必须同时移动两棵目录树，并保持 daemon 可见路径不变。一个 `DATA_ROOT` 只能由一个 daemon 实例独占，不能并发共享。只有当 sidecar 指向该 image cache 内合法的母盘路径时，母盘才会被计入引用；sidecar 无法读取或指向其他位置时会输出 warning，并把所有母盘标记为 `unknown` 直到它被修复或删除——因为此时已无法确认它保护的是哪一块母盘。

新建 Microsandbox sandbox 会把 `/var/lib/docker` 直接放在这块私有 ext4 根盘中，不再创建独立的 `docker-disks/*.raw` mount。因此 `SANDBOX_DISK_SIZE_GB` 是系统文件与 Docker 数据共享的一份逻辑容量，默认 6 GiB，不会自动翻倍。该变更不兼容旧版本创建的 Microsandbox sandbox：agent-compose 不再识别、迁移或删除旧 Docker raw 盘。升级前必须使用旧版本排空并删除这些 sandbox；确认数据不再需要后，再手工归档或删除 `<MICROSANDBOX_HOME>/docker-disks`。升级后不要依赖 `sandbox remove` 或 managed-resource prune 清理该目录。

Microsandbox 解析 guest 镜像时优先使用可达的 Docker daemon，daemon 不可用时改用 agent-compose 自己的 image cache，顺序与 BoxLite driver 一致；Microsandbox 自身始终不访问任何 registry。两条路径的认证方式不同：Docker daemon 使用它自己的凭据，image cache 使用 daemon 进程的 keychain 以及 `IMAGE_REGISTRY`、`IMAGE_INSECURE_REGISTRIES`，因此没有 Docker daemon 的部署需要配置 image cache 一侧。发生回退时会输出 warning，且来源会写入母盘的 cache identity，`cache ls` 可以看出每块母盘由哪条路径产出。pull policy 失败不触发回退，`pull_policy=never` 不会被另一条路径绕过。两条路径使用不同的解包实现，因此各自持有独立母盘；同一镜像若两条路径都解析过会构建两份。

首次升级到 disk-image rootfs 时需要一次性切换：先排空 Microsandbox workload，删除现有 Microsandbox runtime sandbox，再仅删除各镜像 cache 中旧的 `rootfs/` 目录和 `.rootfs.ready` 标志。不要删除整个镜像目录，因为 BoxLite 的 `oci/` cache 和新的 Microsandbox 母盘共用该目录；`/data` 下的 workspace 与 agent state 必须保留。daemon 镜像会提供 `qemu-img` 和支持 `-d` 的 `mkfs.ext4`；原生部署需要安装这两个工具。该方案不要求支持 reflink 的文件系统、loop device 或特权 mount。

daemon 可以选择启用两条相互独立的定时保留策略。`WORKSPACE_CLEANUP_TTL` 保持原有的 workspace-only 行为：最新一次 sandbox stop 被确认并达到期限后，agent-compose 删除 workspace，但保留 metadata、logs、state 和其他审计数据。`SANDBOX_RETENTION_TTL` 控制完整的 stopped-sandbox 保留流程：必要时先回收 workspace，再把剩余的 sandbox 自有数据和 lifecycle ownership record 打成归档。两者都接受非负 Go duration，默认值均为 `0`，表示禁用对应策略；同时启用时可以先回收 workspace，之后再由 sandbox retention 归档并删除其余数据。

sandbox retention 归档包含 metadata、VM/proxy 状态、logs、home、state、context 和 guest runtime 目录，并跳过 workspace 与顶层 `volumes` bridge 目录。archive 与 manifest 提交并重新校验身份、大小和 SHA-256 后，正式的 sandbox removal coordinator 才会删除 runtime、volume bridge、附件、列表索引、ownership record 和整个原 sandbox 目录。workspace 删除或归档失败时，尚存的原件会保留用于后续重试。

归档以 `tar.zst` 和 SHA-256 JSON sidecar 写入 `SANDBOX_ARCHIVE_ROOT`，默认位置为 `<data-root>/archives/sandboxes`。daemon 会拒绝与 `SANDBOX_ROOT` 相同、位于其下或经 symlink 解析后进入其中的归档根目录。归档位于 sandbox ownership tree 之外并在自动删除后继续存在；当前版本不提供归档 list、download、restore、retention 或 delete API。归档可能包含 provider 状态、凭据、prompt 和日志，运维方必须保护并显式管理该目录。workspace source、声明的外部 volume（包括 BoxLite bind-mounted volume bridge）和 driver 私有 runtime 磁盘不会复制进归档；归档完成后由各 runtime 所有者的正式边界删除 driver 资源。

使用 run log 的 run 把日志存放在 `<data-root>/runs/<run_id>/`，这个目录属于 run，而不属于它的 sandbox：上面的 sandbox 策略都不会归档或删除它，只有删除这个 run 的历史时才会一起删除。`RUN_LOG_RETENTION_TTL` 可选开启：run 结束超过这段时间后，把它的日志压缩移到 `RUN_LOG_ARCHIVE_ROOT`（默认 `<data-root>/archives/logs`）下的 `runs/<run_id>/run.log.jsonl.zst`，即日志相对数据根目录的原路径，格式是单个标准 zstd 流，可以直接用 `zstd -d` 解压。时长从 run 完成时算起，与 sandbox 的生命周期无关。归档文件落盘并校验通过后才删除原文件，并在 run 目录留下记录归档路径和 SHA-256 的 `archived.json`。此后对该 run 调用 `FollowRunLogs` 返回 `FAILED_PRECONDITION`，而保存在数据库里的 `ListRunMessages` 和 run 摘要仍然可用。删除这个 run 的历史时会一并删除它的归档日志。该配置接受非负 Go duration，默认 `0` 表示不归档；daemon 会拒绝归档根目录、或其 `runs`、`schedulers` 子目录解析后等于或位于 `<data-root>/runs`、`<data-root>/schedulers` 之内的配置（包括通过符号链接指向的路径），因此 `RUN_LOG_ARCHIVE_ROOT` 不能等于 `DATA_ROOT`。

**用量 API 迁移（Proto `v0.1.30` 起，需配套 Daemon 和 Guest）。** Run 总量请读 `RunLogSummary.usage`，单条日志请读 `RunLogEntry.usage.token_usage`。新字段按 OTel GenAI 统计：输入包含缓存读写，输出包含推理，合计为输入加输出。未上报不等于零。旧 Guest 或日志没有标准计数时，新字段为空，不回填。

`RunLogSummary` 和 `RunLogUsage` 中已弃用的扁平字段仍按各 provider 的原有 v2 口径返回。不要把两套计数混算。请迁到标准字段；旧字段计划在未来不兼容版本移除，尚未确定下线时间。模型归属请读 `RunLogSummary.model_id`，它是 Daemon 解析出的请求模型 ID（Guest CLI 改写之前），不是上游 URL 或响应模型，也不依赖用量上报。已弃用的 `RunLogUsage.model` 只是 SDK 上报的标签。

同一配置也覆盖 scheduler shell/exec cell 的日志。它们存放在 `<data-root>/schedulers/<scheduler_id>/runs/<scheduler_run_id>/cells/`，同样不随 sandbox 删除。scheduler run 结束超过这段时间后，它的全部 cell 日志一起移到 `RUN_LOG_ARCHIVE_ROOT` 下的 `schedulers/<scheduler_id>/runs/<scheduler_run_id>/cells.tar.zst`（一个 tar 流压缩成单个 zstd 流：`zstd -d < cells.tar.zst | tar x`），校验方式相同，并在 `cells` 目录留下 `archived.json`。此后 `FollowRunLogs(scheduler_run_id, cell_id)` 返回 `FAILED_PRECONDITION`，`logs --sandbox` 对该 cell 显示 `[log archived]`（JSON 中为 `log_available: false`），scheduler run 的事件仍然可用。prune 这个 scheduler run 或删除它的历史时，会一并删除归档。

`IMAGE_CACHE_CLEANUP_TTL` 独立清理 `IMAGE_CACHE_ROOT` 自有且未被引用的 OCI 与 materialized 数据，优先使用最后使用时间，没有时回退到拉取时间或文件修改时间；默认 `0`，即关闭该 cleaner。`CLEANUP_INTERVAL` 默认 `1h`，因此 duration 清理最多可能延迟一个 interval。自动清理不会处理 Docker daemon 镜像、BoxLite home 或 Microsandbox SDK cache，也不实现磁盘空间水位策略。

兼容说明：

- `image` 命令组是规范形式：`image ls`、`image pull`、`image build`、`image rm` 和 `image inspect`。
- 顶层 `images`、`pull`、`build` 和 `rmi` 命令是对应 `image` 子命令的快捷入口。两种写法都受支持，且都不会输出 deprecated warning。

## Volume 命令

管理 daemon 拥有的 volume。

```bash
agent-compose volume ls
agent-compose volume create <name>
agent-compose volume inspect <name>
agent-compose volume rm <name>
agent-compose volume prune
```

命令：

| 命令 | 说明 |
| --- | --- |
| `volume ls` | 列出 daemon volume。 |
| `volume create <name>` | 创建 daemon volume。 |
| `volume inspect <name>` | 查看 daemon volume 详情。 |
| `volume rm <name> [<name N>]` | 删除一个或多个 daemon volume；`remove` 为别名。 |
| `volume prune` | 清理未使用的 daemon volume；不带 `--force` 时为 dry-run。 |

常用参数：

| 命令 | 参数 | 说明 |
| --- | --- | --- |
| `volume ls`、`volume prune` | `--query <text>` | 按 volume name 或 id 过滤。 |
| `volume ls`、`volume prune` | `--driver <driver>` | 按 volume driver 过滤。 |
| `volume ls`、`volume prune` | `--project-id <id>` | 按 project id 过滤。 |
| `volume ls` | `--verbose` | 显示完整 project id。 |
| `volume create` | `--driver <driver>` | Volume driver；省略时使用 daemon 部署默认值（Docker 部署模式为 `local`，Kubernetes 部署模式为 `k8s`）。显式 driver 必须与部署模式匹配。 |
| `volume create` | `--label key=value` | 设置 volume label；可重复。 |
| `volume create` | `--opt key=value` | 设置 volume driver option；可重复。 |
| `volume rm` | `--force` | 强制删除 volume。 |
| `volume prune` | `--force` | 实际删除匹配的 volume；不带该参数时 `volume prune` 只做 dry-run。 |

Volume driver 跟随 daemon 部署模式：Docker 部署模式为 `local`，Kubernetes 部署
模式为 `k8s`。`volume create` 省略 `--driver` 时由 daemon 选择部署默认值；显式
driver 与部署模式不匹配时会被拒绝。

## LLM Provider 命令

管理 daemon 上由 API 拥有的上游 LLM provider。

```bash
agent-compose llm provider ls
agent-compose llm provider create <id> --base-url <url> --protocol <protocol> --api-key <key>
agent-compose llm provider inspect <id>
agent-compose llm provider update <id> --name <name>
agent-compose llm provider rm <id>
```

命令：

| 命令 | 说明 |
| --- | --- |
| `llm provider ls` | 列出 API 拥有的上游 LLM provider。 |
| `llm provider create <id>` | 创建一个 provider；`--base-url`、`--protocol` 和 `--api-key` 为必填。 |
| `llm provider inspect <id>` | 查看 provider 详情。 |
| `llm provider update <id>` | 更新 provider；只有命令行实际传入的 flag 会被修改。 |
| `llm provider rm <id>` | 删除一个 provider；`remove` 为别名。 |

参数：

| 参数 | 说明 |
| --- | --- |
| `--name <name>` | 显示名称；create 时默认使用 provider id。 |
| `--base-url <url>` | 上游 HTTP(S) 绝对 base URL。 |
| `--protocol <protocol>` | 上游协议：`responses`、`chat_completions` 或 `anthropic_messages`。 |
| `--api-key <key>` | 上游 API key 明文。 |
| `--enabled` | provider 是否启用；默认 `true`。 |
| `--auth <mode>` | 凭据呈现方式覆盖：`x-api-key`、`bearer` 或 `protocol-default`；`protocol-default` 清除该项。 |

## `status`：检查 daemon 状态

检查当前选择的 daemon 状态和版本。

```bash
agent-compose status
agent-compose --host http://127.0.0.1:7410 status
agent-compose status --json
```

默认输出字段：

- `STATUS`：daemon 响应状态。
- `UPTIME`：daemon 返回的时间戳；如果 daemon 返回了时区信息，则按 daemon 时区展示。
- `VERSION`：daemon 构建版本。

status 请求的超时时间为五秒。自动化场景使用 `--json` 输出 daemon 原始
status 响应。

## 其他命令

```bash
agent-compose daemon
agent-compose sandbox-host
agent-compose status
agent-compose version
agent-compose config
agent-compose config --quiet
```

- `daemon`：启动 agent-compose daemon。
- `sandbox-host`：运行长期存活的 sandbox-host 进程，持有 BoxLite 和 Microsandbox 虚拟机，使 daemon 升级时无需拆除虚拟机。它通常由 daemon 或 KVM Compose overlay 启动，而不是直接调用；见下文「Sandbox-host 配置」。
- `status`：检查 daemon 状态。
- `version`：输出 CLI 构建版本。
- `config`：解析、校验并输出 normalized project 配置。
- `config --quiet`：只校验配置，不输出 normalized config。

### Sandbox-host 配置

daemon 通过 Unix socket 上的 gRPC 通道驱动 BoxLite 和 Microsandbox 虚拟机，通道另一端是长期存活的 `sandbox-host` 进程，因此 daemon 升级时只重建 daemon，而不会重建 host 或其虚拟机。三个环境变量控制这一交接：

- `AGENT_COMPOSE_SANDBOX_HOST_MODE`：`external`（默认）或 `managed`。`external` 表示 daemon 只连接外部托管的 host、绝不自行拉起 —— 这是 Compose 部署的安全默认值，由 `sandbox-host` 服务持有虚拟机。`managed` 让 daemon 在首次使用时自行拉起 host，用于本地和原生部署。非特权 daemon 容器必须保持 `external`；否则容器内拉起的 host 会抢占真正 host 的数据目录锁。
- `AGENT_COMPOSE_SANDBOX_HOST_SOCKET`：sandbox-host 的 Unix socket 路径，默认为 `$XDG_RUNTIME_DIR/agent-compose/sandbox-host.sock`，未设置 `XDG_RUNTIME_DIR` 时为 `/run/agent-compose/sandbox-host.sock`。
- `AGENT_COMPOSE_SANDBOX_HOST_IMAGE`：KVM Compose overlay（`docker-compose.kvm.yml`）使用的 sandbox-host 镜像，默认为 `chaitin/agent-compose:latest`。它刻意不回退到 `AGENT_COMPOSE_IMAGE`，这样单独升级 daemon 时固定 daemon 镜像不会泄漏到 host、导致 host 被重建。

## 暂缓命令

以下命令或能力尚未作为稳定 CLI 发布：

- `push`：image push 暂缓。
- `up -d/--detach`：当前 `up` 本身就是 apply project 后返回，不提供 detach 参数。
- `up` 前台 attach 和 Ctrl+C 停止整个 project：暂缓。

## 使用建议

- 使用 `up` 将 project 应用到 daemon 后，通过 `ps`、`logs` 观察状态。
- 跨目录操作 project 时使用 `-f /path/to/project/agent-compose.yml` 或 `-f /path/to/project/agent-compose.yaml`。
- 操作远程 daemon 时显式传入 `--host`，并确认目标 daemon 上的 project 名称和配置文件路径符合预期。
- 脚本和自动化系统使用 `--json`，避免依赖表格列宽或文本排版。

## Daemon 全局网络策略

在 daemon 环境中设置 `EGRESS_GLOBAL_POLICY_FILE`，指向一个 YAML 文件，为所有 sandbox 声明外层出网策略。文件内容与 Agent 的 `policy.network` 块相同，包含 `default`、`allow`、`deny`，不需要外层 `network:`。必须显式写出 `default`（`allow-all` 或 `deny-all`）；省略 `default` 会直接导致启动失败，而不会沿用 compose 中“省略即 allow-all”的规则。daemon 在启动时读取一次；文件不可读、包含未知字段、缺少 `default` 或值非法都会导致启动失败。

```dotenv
EGRESS_GLOBAL_POLICY_FILE=/data/work/global-network-policy.yaml
```

```yaml
default: deny-all
allow:
  - host: "*.example.com"
    ports: [443, 80]
  - host: 10.0.0.0/8
    port: 5432
deny:
  - host: metadata.example.com
    port: 80
```

daemon 策略对没有声明策略的 Agent 同样生效。Agent 声明只能收窄它，不能放宽：两个白名单取交集，超出 daemon 白名单的 Agent 放行项会被拒绝；daemon 的拒绝项始终保留。最终策略会进入 driver 边界和正向代理。启动日志与准入报告会给出读入的文件路径和 SHA-256，报告还会给每条最终条目标出 `[daemon]`/`[agent]` 来源。修改文件需要重启 daemon。组合规则见 [Agent Compose YAML 手册](agent-compose-yaml-manual.html)。

## UDP 隧道限制

daemon 的正向代理按 sandbox 与按隧道限制经中继的 UDP。daemon 在启动时读取一次这些环境变量；未设置时使用默认值，格式非法或非正值会回退到默认值并给出 warning。每隧道的 datagram 与字节预算按隧道双向合计。这些限制由 daemon 自身执行，不依赖 sandbox。

| 环境变量 | 默认值 | 含义 |
| --- | --- | --- |
| `EGRESS_UDP_MAX_TUNNELS_PER_SANDBOX` | `256` | 一个 sandbox 可同时持有的活跃 UDP 隧道数。超过上限的新隧道会以 HTTP `429` 被拒绝，并作为 `engine.udp-tunnel-limit` 规则记录为拒绝，即使策略允许该目标；隧道结束或失败时会释放名额。 |
| `EGRESS_UDP_DATAGRAM_RATE` | `10000` | 每条 UDP 隧道可中继的数据报数/秒，双向合计。 |
| `EGRESS_UDP_DATAGRAM_BURST` | `20000` | 单条 UDP 隧道的数据报令牌桶突发容量。 |
| `EGRESS_UDP_BYTE_RATE` | `67108864`（64 MiB/s） | 每条 UDP 隧道可中继的负载字节数/秒，双向合计。 |
| `EGRESS_UDP_BYTE_BURST` | `67108864`（64 MiB） | 单条 UDP 隧道的负载字节令牌桶突发容量；大于该突发容量的数据报永远无法通过。 |

超出预算的数据报会被丢弃，但隧道不会关闭，因此 QUIC 这类客户端可以通过普通丢包恢复继续使用已打开的连接。一条在任一方向都没有数据报达 2 分钟的隧道会被关闭并释放容量。这些限制只作用于经正向代理中继的 UDP；TCP 出网与 driver 侧网络策略不受影响。中继路径、UDP 显式启用语义与限制见 [Agent Compose YAML 手册](agent-compose-yaml-manual.html)。

## Agent 原生遥测

在 daemon 环境（部署时的 `.env` 文件）中配置后重启 daemon。新的执行，包括恢复的
sandbox 中的新执行，都会收到当前设置；已经运行的 provider 进程仍使用启动时的设置。

```dotenv
AGENT_TELEMETRY_OTLP_ENDPOINT=http://collector.example:4318
# 可选认证；值使用百分号编码，例如空格写成 %20。
# AGENT_TELEMETRY_OTLP_HEADERS=Authorization=Bearer%20your-token
# AGENT_TELEMETRY_CAPTURE_CONTENT=true
```

地址是 **OTLP/HTTP 基础 URL**，runtime 按信号追加 `/v1/logs`、`/v1/traces` 或
`/v1/metrics`。支持 URL 路径前缀；信号路径后缀、URL 用户凭证、查询参数和 fragment
会在启动时被拒绝。collector 必须支持 Codex、Claude 和 OpenCode 使用的 OTLP/HTTP JSON；
DSH 使用其原生 OTLP/HTTP logs exporter。此集成不支持仅接受 gRPC 的 collector。
地址必须从 **sandbox 内部**可达，不能仅从 daemon 可达；`localhost` 指向 guest 自身。
daemon 也会把自身 span 与 metrics 导出到同一地址，因此在启用（endpoint 非空）时
collector 还必须从 **daemon 主机**可达。系统不会自动部署 collector 或开放端口。

| 默认 guest 中的 provider | 受管理的原生导出 |
| --- | --- |
| Codex 0.174.0 | logs、traces、metrics；通过每次调用的 SDK 配置覆盖启用 |
| Claude Code 2.1.337 | metrics、logs/events；不启用 beta traces |
| OpenCode 1.19.6 | 基础运行 logs 和 traces；LLM spans 需要显式开启内容采集 |
| DeepSeek Harness | 仅在开启内容采集且实际 backend 导出 `SessionTelemetryMode.FULL` 时导出 FULL 会话 logs |
| Pi 1.8.0 | 尚无已集成的官方原生 exporter；runtime 提示后继续执行，不向 Pi 传递 collector 凭证 |

此初版同时启用表中 provider 支持的信号，没有单独的信号选择器。同一地址还使 daemon 导出
自身的 OTLP/HTTP traces 与 metrics：每个 daemon RPC 一个 server span，每次执行（流式与
attach）一个 `invoke_agent` span，runtime driver 操作的 `sandbox.ensure`、`sandbox.stop`、
`sandbox.remove`、`sandbox.exec`、`sandbox.interaction` span，guest 镜像解析的
`image.pull` span，以及 run volume 解析的 `volume.prepare` span。这些 span 会按可用情况携带
`agent_compose.run.id`、`agent_compose.project.id`、`agent_compose.agent.name`、
`agent_compose.sandbox.id`、`agent_compose.driver` 和 `gen_ai.*` 属性。`invoke_agent` 及其
`gen_ai.*` 属性遵循 OpenTelemetry GenAI 语义约定，该约定仍标记为 Development：名称可能在后续
版本变化，不构成兼容性承诺。daemon 不记录 `invoke_workflow` 或 `execute_tool` span，因为
workflow 与工具执行都发生在 guest 内；provider 自行导出的 span 会挂在 daemon 的
`invoke_agent` span 之下。

daemon 还向同一地址导出以下 metrics：`agent_compose.run.duration` 与
`agent_compose.run.count`（按终态的 run 时长与成功率）、
`agent_compose.sandbox.create.duration`，以及 `agent_compose.driver.operation.count`
（按操作与结果统计的 driver 错误率）。metric 标签保持低基数（driver、operation、outcome、
run 状态）；run、project、agent 标识只保留在 span 与事件中，因此 metrics 不会成为逐 run 的
身份存储。

daemon 插桩只记录操作状态：daemon 不把 agent-compose 事件流转换为 spans，也不导出
prompt、工具或错误文本。Pi 1.8.0 没有已集成的 OTLP exporter，也不再上报安装统计。

endpoint 为空时关闭 daemon 管理的导出，但不会删除用户在 guest 中自行配置的原生遥测设置。
启用时，受支持 provider 继承的 `OTEL_*` 地址、headers 和 beta tracing 地址会被替换，
避免旧的分信号环境变量把 collector 凭证发往其他地址。Codex 的 header 名不能包含点，
OpenCode 的 header 值不能包含逗号；常见的 `Authorization=Bearer%20...` 在各 provider 中均可用。
collector 凭证不会写入共享 provider 文件或 sandbox 持久化配置，但运行中的 guest 进程能读取
这些凭证；这不是对 guest 内执行代码的凭证隔离机制。

`AGENT_TELEMETRY_CAPTURE_CONTENT` 默认 `false`：关闭 Codex/Claude 支持的 prompt 和工具内容开关，
关闭 OpenCode LLM spans，并跳过 DSH FULL 导出。它**不是通用脱敏器**：原生诊断日志、错误和
provider 特有字段仍可能包含内容，需要按实际要求在 collector 配置脱敏。设置为 `true` 可能导出
prompt、回答、工具参数/结果和文件内容。DSH 检查实际安装的 backend，而不是仅看 CLI 版本：rc.6
backend 支持 FULL，较新 backend 可能不支持。不兼容时提示并跳过导出，不阻塞 agent，也不会
静默退回反馈上传或厂商地址。

Resource attributes 包含 `agent_compose.sandbox.id`、`agent_compose.provider`，以及可获得的
run/project ID；DSH 通过原生记录钩子将这些属性附加到 log records。原生 session ID 仍由
provider 定义，关联属性不会自动形成跨 provider 的统一分布式 trace。

若调用方已有分布式 trace，可在启动执行的 daemon RPC 上携带 W3C trace context 的
`traceparent`（以及可选的 `tracestate`）header。启用 daemon 插桩时，daemon 自身的 server、
run 与 runtime driver span 会作为调用方上下文的子 span 接入该 trace，使一次请求的 daemon
操作与 guest provider span 共享同一 trace ID。daemon 校验这两个值后，通过 agent telemetry
载荷转发给支持入站父上下文的 provider，使其导出的 span 接入调用方的 trace，而不是新起一个
根；从载荷继承 daemon run span 的 provider 则挂在该 `invoke_agent` span 之下。Codex 与
Claude Code 会采纳该 trace context；在当前受支持的版本中，OpenCode 与 DSH 不提供入站父
上下文机制，因此仍会各自新建 trace 根。该中继复用承载 collector 设置的每次执行
telemetry 载荷，因此需要启用 agent telemetry（`AGENT_TELEMETRY_OTLP_ENDPOINT`）才能到达
guest；header 本身既不开启导出也不改变导出目标。header 缺失或格式非法时会被忽略：执行与
引入该字段前完全一致地以自身为根，且不会向 sandbox 或其配置持久化任何内容。

普通 prompt、交互式 prompt session 和 workflow 子 agent 使用同一配置。
exporter 自行管理批处理与重试，collector 不可达不属于 agent 健康检查。正常退出可以刷新
缓冲数据，强制终止仍可能丢失数据；用于审计前应使用实际 guest 版本验证收包。
