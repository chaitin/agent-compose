# Connect 传输支持矩阵

本矩阵说明 daemon 的 Connect 控制面 RPC 所需的传输方式。“Unary”表示请求/响应 RPC，“server-stream”表示 daemon 发送多个响应，“bidi”表示 `AttachAgentRun`/`AttachExec` 一类双方都可能发送消息的交互调用。

| 传输方式 | Unary | Server-stream | Bidi attach | 部署说明 |
| --- | --- | --- | --- | --- |
| Unix socket | 支持 | 支持 | 支持 | 配置后 CLI 使用本地 socket，不经过 HTTP 代理。 |
| HTTP/1.1 | 支持 | 支持（需要流式响应） | 不支持 | 代理必须保留分块响应并逐个事件 flush；交互式 attach 需要 HTTP/2。 |
| h2c（明文 HTTP/2） | 支持 | 支持 | 支持 | 仅在可信网络或外层隧道提供传输保护时使用。 |
| TLS h2（HTTPS） | 支持 | 支持 | 支持 | 直接暴露 TCP 时推荐；若由代理终止 TLS，bidi 必须端到端保留 HTTP/2。 |

## 代理要求

- 关闭 server stream 的响应 buffering，并让数据到达时立即 flush（使用代理的 streaming/no-buffer 模式）。
- 将 idle/read timeout 设置为长于预期的 stream 或 attach 会话。CLI 的 timeout 为 0 表示等待完成，并不表示关闭代理超时。
- 保留 Connect 协议头和 HTTP/2 stream 语义。仅支持 HTTP/1 的上游无法承载 bidi attach。

请求的组合不可用时，daemon 返回标明操作的 Connect `CodeUnimplemented` 或传输错误。这与 HTTP/1 代理下 unary 调用成功不同：代理可以支持状态/列表操作，但仍会阻止 attach。

## 可恢复的 Agent 连接

当 `AttachAgentRunStart.run_id` 为空时，`AttachAgentRun` 保持现有的“创建并连接”行为。将 `disconnect_policy` 设置为 `DETACH`，可在客户端断开后继续运行该交互任务；重新建立 `AttachAgentRun` 流，并在首帧中传入服务端返回的 `run_id` 即可恢复连接。同一时刻只允许一个 attachment 发送输入。

`StartAgentRun(interactive=true)` 可直接启动相同的 detached prompt session，而无需保持提交请求。普通 `StartAgentRun` 调用仍是非交互任务。

使用 guest supervisor 的 detached prompt run，在 sandbox 和保留的执行仍可用时，可以在 daemon 重启后恢复；daemon 完成恢复后，客户端可再次连接。daemon 从 run 日志最后一次提交的位置恢复：轮次状态由已提交的日志重建，guest journal 从该位置重新读取；重启前已收到的 result 和进程退出结果随日志保留。其他 attachment 仍要求 daemon 进程存活；runtime 句柄无法重建时，attach 会明确失败。持久化历史始终可读取。页面刷新或 IM/Web 切换后，客户端应先通过 `ListRunMessages`（对话）和 `FollowRunLogs`（run 日志；传 `structured` 拿结构化条目，用 `start_seq` 续读）恢复历史，再订阅 attachment 实时输出。

在 `structured=true` 模式下，`FollowRunLogs` 还支持 `end_seq`（包含该序号的读上界；`end_seq < start_seq` 返回 `INVALID_ARGUMENT`）和 `turn`（从 1 开始的 Agent Run 轮次号），用于在 run 仍在运行时按单轮或指定区间切片读取日志。`follow=true` 配合 `end_seq` 或 `turn` 时，只要上界已到达或初始即已满足，流会立即以 `is_final=true` 结束，而无需等待整个 run 结束。`AttachAgentTurnCompleted` 会返回该轮的 `turn`、`start_log_seq` 和 `end_log_seq`（若该轮日志边界未能写入则全部为 0），方便调用方直接通过 `FollowRunLogs` 回读单轮活动。

`RunSummary.log_incomplete` 表示日志存储失败或 guest journal 出现缺口。这些问题不改变执行结果，输出流和对话消息继续处理。新 run log 取代 agent cell 的重复输出和 trace 事件；已有 notebook 历史仍可读取。

结构化 run 日志中的工具 ID 只在当前轮次内唯一，应使用 `(turn, id)` 关联调用和结果。文件修改调用通过 `changes` 返回受影响文件的路径及修改类型（`add`、`delete` 或 `update`），文本视图也包含这些详情。条目还支持可选的 provider `step`，`error` 支持可选的 `retryable`，并新增 `todo`、`retry`、`compaction` 以及未识别 provider 事件（`raw_event`）等结构化条目类型；这些仅结构化条目不输出到文本视图，并在 run 日志达到大小上限后与正文一样被丢弃。旧条目可能没有这些字段。

## 预先上传的 Run 输入文件

`UploadRunInput` 是 client-stream RPC：客户端发送多帧，流结束后 daemon 回复；如果项目内已有相同内容，daemon 在收到 `info` 后立即回复。矩阵中的所有传输方式（包括 HTTP/1.1）都可以使用，因为生成的客户端 `CloseAndReceive` 会先关闭发送方向再读取响应。客户端在收到去重响应后如果继续发送 chunk，`Send` 可能失败，此时应停止发送并读取响应。代理必须允许与上传文件同样大小的请求体，且不能超出自身限制地缓冲它。

文件过大、不适合放进 `AgentInputFile.bytes` 内联发送时使用：

1. 首帧发送 `info`，包含 `project_id`、`size_bytes` 和小写十六进制 `sha256`；之后用 `chunk` 帧按顺序发送内容，每帧不超过 `EngineInputLimits.max_upload_chunk_bytes`。响应返回不透明的 `upload_id` 和 `expires_at`。如果该项目已有相同内容，daemon 在收到 `info` 后立即回复并设置 `deduplicated`，客户端应停止发送并读取响应。
2. 在 `RunAgentRequest.input` 或 `AttachHumanMessage.input` 中用 `AgentInputFile{filename, upload{upload_id}}` 引用该文件。daemon 把它复制到 sandbox workspace 的 `.agent-compose/uploads/<run>/turn-<n>/` 下，并在提示词中写明路径，与内联字节的处理完全一致。

限制来自 `EngineInputLimits`：单文件 `max_upload_file_bytes`、单轮 `max_upload_turn_bytes`，与内联限制分开计算。值为 0 表示该 daemon 不支持 upload 来源，K8s 上报告为 0。上传对象在 `AGENT_INPUT_UPLOAD_TTL`（默认 1 小时，是默认 30 分钟 sandbox 启动预算的两倍，镜像拉取包含在该预算内）后过期；再次上传相同内容或被 Run 引用都会延长有效期。如果 sandbox 准备仍然超过 TTL，Run 会在 agent 启动前失败，客户端需要重新上传并用新的 `client_request_id` 重试。

upload 来源要求 driver 与 daemon 共享 sandbox workspace（Docker 和 microVM driver 满足；Kubernetes runtime 不满足）。`EngineInputLimits` 描述的是 daemon 默认 driver 的能力：Kubernetes 部署模式下报告为零，因此该模式不支持 upload 来源。Docker 部署模式中，混用可选 driver 的部署可能接受一个最终无法物化的 run 引用；该 Run 会在 agent 启动前显式失败。

未写入任何内容的失败带 `effect = NOT_APPLIED`：流格式错误、大小或摘要不符、单帧超过 `max_upload_chunk_bytes` 返回 `INVALID_ARGUMENT`；单帧超过 daemon 的消息大小上限、暂存区或项目份额已满、准入时文件系统低于剩余空间水位返回 `RESOURCE_EXHAUSTED`；项目不存在返回 `NOT_FOUND`。Run 的首轮引用了不存在、已过期或属于其他项目的上传时，在创建 Run 之前以 `NOT_FOUND`、`NOT_APPLIED` 失败，客户端可以重新上传后用同一个 `client_request_id` 重试。续轮中出现这样的引用属于非法输入，与其他非法的 `AttachHumanMessage.input` 一样会取消该交互 Run。

`ListRunMessages` 使用 `limit` 和不透明的 `page_token`，后续请求传入
`next_page_token` 并保持相同的 `run_id` 或 `sandbox_id`；不提供 `offset`
和 `total`。先按 `(run.created_at, run_id)` 排 run，再按 run 内消息序号排序。
这是连续扫描而非快照：若较早的 run 新增消息，需要从首页重新读取。
没有 Agent Run 的 sandbox 返回空会话，shell/exec cell 不属于会话消息。

`ListSandboxHistory` 已废弃并冻结，只返回原本存储的 notebook cell 和 sandbox
生命周期事件。Agent Run 使用 `ListRuns` 加 `ListRunMessages`；scheduler cell
通过 `ListProjectSchedulerEvents(sandbox_id)` 定位，再使用
`FollowRunLogs(scheduler_run_id, cell_id)` 读取输出。`WatchSandbox` 保留实时兼容
通知，新 Agent Run 的兼容 cell ID 就是 run ID，不影响 run log 格式。
命令完成事件只提供最多 16 KiB 的尾部预览（含截断提示），完整输出走
`FollowRunLogs`。`ListSchedulerEvents` 也已废弃，优先使用
`ListProjectSchedulerEvents`。
