# switcher 日志与事件目录

本文是 switcher 日志字段、事件级别与采样策略的单一事实源。日志同时面向四类消费者：告警/值班、审计、排障、指标；每条日志只服务其中一类。项目级日志模块（`internal/logging`）与跨包字段约定见 [logging_design_zh.md](logging_design_zh.md)；客户端事件目录见 [node_logging_zh.md](node_logging_zh.md)。

## 级别语义

| 级别 | 语义 | 示例 |
|---|---|---|
| Error | 不变量破坏、资源耗尽、需人工介入 | `ip_pool_exhausted`、`invariant_violation`、`panic_recovered` |
| Warn | 异常但已处理，可行动且已限频 | `auth_failed`、`conn_rejected`、配额拒绝、`write_fatal` |
| Info | 状态迁移、生命周期、审计 | `server_started/stopped`、`conn_open/close`、`domain_takeover`、`config_changed` |
| Debug | 单请求/单包诊断，默认关闭 | `route_miss`、`late_ack`、`send_failed`、`subscribe_changed` |

## 事件目录

| event | 级别 | module | 采样 | 关键字段 |
|---|---|---|---|---|
| `server_started` | Info | server | 每次 Serve 一次 | `addr`、limits、`scheduler_policy` |
| `server_stopped` | Info | server | Close 一次 | `active_conns` |
| `server_accept_error` | Error | server | 每次错误 | `error` |
| `conn_open` | Info | server | 每连接一次 | `ctx_id`、`domain`、`ip`、`mac`、`remote_ip` |
| `conn_close` | Info（正常）/ Warn（异常） | server | 每连接一次 | `duration`、`bytes_in/out`、`streams`、`reason`、精确丢包计数 |
| `auth_failed` | Warn | server | 每 IP+reason 10s 一条 | `remote_ip`、`reason=invalid_domain/replay/version/rejected/handshake`、`suppressed` |
| `conn_rejected` | Warn | server | 每 IP/全局 1 分钟一条 | `remote_ip`、`reason=rate_limited/max_connections`、`suppressed` |
| `limiter_table_full` | Warn | server | 每分钟一条 | `remote_ip`、`reason=limiter_table_full`、`suppressed` |
| `panic_recovered` | Error | server | 每连接一次 | `panic`、`stack`、`remote_ip`、`ctx_id` |
| `config_changed` | Info | server | 每次变更 | 生效参数 |
| `attach_rejected` | Debug/Info/Warn | registry | 失败原因决定 | `reason=invalid_domain/domain_in_use/domain_taken` |
| `ip_pool_exhausted` | Error | registry | 每次 | `error` |
| `invariant_violation` | Error | registry/presence | 每次 | `reason`、`error` |
| `domain_takeover` | Info | registry | 每次接管 | `old_ctx_id/new_ctx_id`、`old_ip/new_ip` |
| `spoofed_source` | Warn | router | 每 ctx 1 分钟一条 | `ctx_id`、`domain`、`ip`、`src_ip`、`dst_ip`、`cmd`、`suppressed` |
| `quota_denied` | Warn | router | 每 ctx 1 分钟一条 | `active`、`limit`、`suppressed` |
| `route_miss` | Debug | router | 每 ctx 每秒一条 | 转发失败：`dst_ip`；域名解析失败：`target_domain`（截断） |
| `late_ack` | Debug | router | 每 ctx 每秒一条 | `port`、`suppressed` |
| `send_failed` | Debug | context | 每 ctx 每秒一条 | `cmd`、`dst_ip`、`dst_port`、`error` |
| `write_fatal` | Warn | server | 每次 | `error`（握手应答写失败） |
| `subscribe_changed` | Debug | presence | 每 ctx 每秒一条 | `op=add/remove`、`domain_count`、`total`、`suppressed` |
| `subscribe_rejected` | Warn | presence | 每 ctx+reason 1 分钟一条 | `reason=invalid_domain/quota/snapshot_too_large/unknown_op`、`suppressed` |
| `presence_notify_dropped` | Warn | presence | 每个失联订阅者一次 | `ctx_id`、`domain`、`error` |
| `presence_queue_full` | Warn | presence | 每分钟一条 | `queue_depth`、`suppressed` |

## 字段字典

| 字段 | 类型 | 说明 |
|---|---|---|
| `event` | string | 稳定事件名，告警/查询应使用它而不是 `msg` |
| `component` | string | 固定为 `switcher`；同进程跑 node 时用于区分角色 |
| `module` | string | `server/registry/router/context/presence` |
| `ctx_id` | int | 连接内唯一 ID，进程内单调递增 |
| `domain` | string | 节点域名（已归一化；客户端原始值会截断） |
| `ip` | uint16 | 连接分配的虚拟 IP（仅 `conn_open/conn_close`、registry 等已分配 IP 的事件） |
| `remote_ip` | string | 真实对端 IP；准入/拒绝事件与虚拟 `ip` 严格分开 |
| `mac` | string | 客户端 MAC（截断到 64B） |
| `src_ip` / `dst_ip` | 虚拟 IP | 帧的源/目标虚拟 IP |
| `cmd` | string | 控制命令名 |
| `reason` | string | 稳定的原因枚举 |
| `error` | error | 根因错误，不拼进 `msg` |
| `duration` | duration | JSON 中为纳秒；`conn_close` 使用 |
| `bytes_in/out`、`streams` | int | 连接级累计值 |
| `spoofed`、`route_miss`、`late_ack`、`send_failed`、`quota_denied` | int | 精确计数，不受采样影响 |
| `suppressed` | int | 自上次输出以来被采样抑制的同类事件数 |
| `limit`、`active`、`state_count`、`payload_size`、`queue_depth`、`domain_count`、`total` | int | 配额/快照/队列/订阅上下文 |

## 采样与信息边界

- Error 永不采样；每个采样 key 的首次事件必出。
- 采样行携带 `suppressed`，表示该 key 自上次输出以来被抑制的数量；连接关闭时 `conn_close` 给出精确累计计数。
- 精确逐包序列不写日志；需要包级取证时使用 `link.SetFrameTap` / 抓包，而不是把日志当 packet recorder。
- 客户端可控字符串统一经 `internal/logging.Field`（`logging.Field`）截断到 64B 并替换控制字符；标准 Text/JSON handler 也会转义控制字符。

## 运行期调整

```go
s := switcher.NewServer("pwd", logger, nil) // nil => DefaultLogConfig()
s.SetLogLevel("router", slog.LevelDebug)    // 临时打开逐包诊断
level, ok := s.LogLevel("router")
```

注意：模块级别只能收紧/放宽到 base logger handler 允许的范围内。若传入的 logger 的 handler 最低级别是 Info，则把模块设为 Debug 仍不会输出；请用 `slog.LevelVar` 或 Debug 级别的 handler 构造 base logger。

`&switcher.LogConfig{}` 的零值等于所有模块 Info，不等于默认值；请从 `switcher.DefaultLogConfig()` 开始改。
