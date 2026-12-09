# node 日志与事件目录

本文是 `node` 包（客户端）日志字段、事件级别与采样策略的契约。switcher 侧的事件目录见
[logging_zh.md](logging_zh.md)；项目级日志模块与跨包字段约定见
[logging_design_zh.md](logging_design_zh.md)。

## 1. 分层：scope

一个 Node 同时承载一条物理 link 和多条虚拟 stream，日志必须在 schema 层区分层次，不能靠消息文本猜：

| `scope` | 含义 | 生命周期 | 典型事件 |
|---|---|---|---|
| `session` | 跨 link 的重连层 | 一个 `Session` 可跨越多次重连 | `session_started`、`session_online`、`session_offline`、`session_closed`、`connect_failed` |
| `link` | 一条物理连接（一个 `Node`） | 每次连接一个 | `node_started`、`node_stopped`、`heartbeat_failed`、`listener_registered`、`listener_lost` |
| `control` | 跑在 link 上的控制面请求 | 每次请求 | `dial_failed`、`presence_gap`、`port_exhausted` |
| `stream` | 一条虚拟 stream（SID） | attach → detach → 滞留期清理 | `stream_opened`、`stream_closed`、`late_ack` |

**判定规则**：

- 看 `scope`，不要看消息文本，也不要用“有没有 `sid`”判断层次；
- link 记录带 `link_id`；stream 记录同时带 `link_id` 和 `sid`，因此 stream 事件总能回溯到承载它的 link；
- session 记录在 link 建立后也会带 `link_id`/`epoch`，便于把“第几次重连”与那代 link 关联起来。

## 2. 事件目录

| event | 级别 | scope | module | 触发 | 关键字段 |
|---|---|---|---|---|---|
| `session_started` | Info | session | session | `Serve` 进入重连循环 | `connect_timeout_ms`、`backoff_initial_ms`、`backoff_max_ms` |
| `session_connecting` | Debug | session | session | 每次连接尝试开始 | `attempt`、`reason=initial/retry/reconnect` |
| `session_online` | Info | session | session | 握手成功、Node 安装完成 | `attempt`、`elapsed_ms`、`reconnects`、`link_id`、`epoch`、`domain`、`ip` |
| `session_offline` | Info/Warn | session | session | 已在线后真实断线 | `reason`、`duration_ms`、`bytes_in`、`bytes_out`、`streams`、`listeners`、`link_id`、`epoch` |
| `session_closed` | Info | session | session | `Session.Close` 完成 | `reason=session_closed`、`reconnects`；若已有 Node，另带 `uptime_ms`、`streams`、`listeners` |
| `connect_failed` | Warn | session | session | 连接/握手/建 Node 失败 | `attempt`、`stage=connect/handshake/build_node`、`reason`、`retry_in_ms`、`elapsed_ms`、`domain`、`error` |
| `node_started` | Info | link | node | `Node.Serve` 开始 | `link_id`、`domain`、`ip`、`network`、`epoch` |
| `node_stopped` | Info/Warn | link | node | `Node.Serve` 退出 | `reason`、`uptime_ms`、`bytes_in`、`bytes_out`、`streams`、`listeners`、`link_id` |
| `heartbeat_failed` | Warn | link | heartbeat | 探活失败并关闭 Node | `reason=probe_failed`、`rtt_ms`、`interval_ms`、`error` |
| `link_write_failed` | Warn | link | listen/pinger | 写 ack/ping 应答失败 | `reason`、`dest`、`error` |
| `listener_registered` | Info | link | listen | `Listen`/重连重放成功 | `port`、`addr`、`replay=false/true` |
| `listener_lost` | Error | link | listen | 重连后监听重放失败（端口本次连接内不可用） | `port`、`addr`、`error` |
| `stream_opened` | Debug | stream | streamhub | 流 attach | `sid`、`stream_index`、`direction`、`local`、`remote` |
| `stream_closed` | Debug | stream | streamhub | 流 detach | `sid`、`stream_index`、`reason`、`duration_ms`、`bytes_read`、`bytes_written` |
| `late_ack` | Debug | stream | dialer | Dial 超时后收到迟到的 OpenStream ACK | `sid`、`port`、`reason=caller_gone` |
| `dial_failed` | Debug | control | dialer | 同步 `Dial` 失败 | `reason`、`remote_domain`、`remote_vip`、`remote_port`、`timeout_ms`、`error` |
| `presence_gap` | Warn | control | watcher/presence | presence version 跳变，触发重同步 | `domain`、`version` |
| `presence_resync` | Debug | control | watcher/presence | gap 重同步成功 | `domain` |
| `presence_resync_failed` | Warn | control | watcher/presence | gap 重同步失败 | `domain`、`error` |
| `presence_resubscribe_failed` | Warn | control | presence | 重连后重订阅失败 | `domain_count`、`domains`、`error` |
| `protocol_violation` | Warn/Debug | link/control/stream | dispatcher/streamhub/dialer | 未知命令、handler 失败、未知 SID、ACK 分发失败等 | `reason`、`cmd`、`src`、`dst`、`sid`、`port`、`suppressed`、`error` |
| `frame_dropped` | Debug | link | dispatcher/pinger | 停止节点上的 dispatch、忽略 ping 等 | `reason`、`cmd`/`srcip` |
| `port_exhausted` | Error | control | dialer/pinger | 虚拟端口池耗尽 | `op`、`pool`、`capacity`、`in_use`、`error` |
| `invariant_violation` | Error/Warn | link/stream | 多组件 | 不变量破坏；`Error` 如端口释放失败、心跳 checker 为空 | `reason`、`port`/`sid`、`error` |
| `panic_recovered` | Error | link | node | `Node.Serve` panic 兜底 | `panic`、`stack`、`link_id`、`domain`、`ip` |

### 级别语义

- **Error**：不变量破坏、资源泄漏、能力永久丢失，需要处理；不做常规采样。
- **Warn**：可自愈或可重试，但已偏离正常且需要关注；高频来源采样。
- **Info**：生命周期、状态迁移、审计；每次迁移一条。
- **Debug**：单请求/单流/单包诊断；默认关闭。

`session_offline`/`node_stopped` 的级别随原因变化：`peer_closed`、`link_closed`、`session_closed`、`node_closed`
为 Info；`write_failed`、`read_timeout`、`heartbeat_failed`、`read_error`、`panic` 为 Warn。

## 3. 字段字典

| 字段 | 类型 | 说明 |
|---|---|---|
| `scope` | string | `session` / `link` / `control` / `stream` |
| `component` | string | `node`（Node/Session 自身，含 `stream_opened/stream_closed` 等 streamhub 生命周期）；`stream`（stream 包自身的 overflow/ack/drop 记录） |
| `module` | string | `session` / `node` / `dispatcher` / `dialer` / `listen` / `streamhub` / `stream` / `presence` / `watcher` / `heartbeat` / `pinger` |
| `event` | string | 稳定事件名；查询/告警应使用它而不是 `msg` |
| `link_id` | uint64 | 进程内单调的物理 link 身份；跨进程不保证唯一 |
| `epoch` | uint64 | `Session` 的连接代数；重连后递增；直接使用 Node 时为 0 |
| `domain` / `ip` | string/uint16 | 节点身份；`domain` 经过截断/控制字符替换 |
| `remote_vip` / `remote_port` | uint16 | `dial_failed` 的目标虚拟 IP/端口；使用 `remote_vip` 避免与 switcher 的真实对端 `remote_ip` 混淆 |
| `network` | string | `SetNetwork` 设置的值（如有） |
| `sid` | string | `src->dst` 格式的虚拟 stream 身份；**只在一条 link 内唯一**，跨重连必须结合 `link_id` |
| `stream_index` | int32 | `stream.State.Index`，进程内单调，适合本地日志/Trace 关联 |
| `direction` | string | `outbound` / `inbound` |
| `local` / `remote` | string | 本地/远端虚拟地址（domain:port 或 ip:port） |
| `reason` | string | 稳定原因枚举（如 `peer_closed`、`timeout`、`unknown_cmd`） |
| `attempt` | int64 | 第几次连接尝试（从 1 开始，跨重连累计） |
| `retry_in_ms` | int64 | 下一次重试的退避时长（毫秒）；不再使用容易误解的纳秒 duration |
| `elapsed_ms` / `duration_ms` / `uptime_ms` | int64 | 尝试耗时/在线时长/运行时长（毫秒） |
| `bytes_in` / `bytes_out` | int64 | 累计收发字节 |
| `streams` / `listeners` | int | 当前活跃 stream/监听器数量 |
| `port` / `addr` | uint16/string | 监听器或流使用的虚拟端口/地址 |
| `version` | uint64 | presence 事件的 per-domain 版本号 |
| `domain_count` | int | 批量 presence 操作的域名数量 |
| `domains` | string | `presence_resubscribe_failed` 中逗号拼接的域名列表（经 `logging.Field` 截断）；与 switcher 的 `domain_count` 区分 |
| `op` / `pool` | string | 控制面操作名 / 端口池名（`port_exhausted`） |
| `capacity` / `in_use` | int | 端口池容量 / 当前占用 |
| `suppressed` | int64 | 上一次同类记录以来被采样抑制的条数 |
| `error` | error | 根因错误；不要拼进 `msg` |

## 4. 采样与安全

- `protocol_violation` 的未知命令、handler 失败、未知 SID、dialer 的 ACK 失败都是**对端可按包触发**的路径：
  - 每个 Node、每个 lane/kind/gate 独立限频，首次必出，之后 1 秒一条；
  - 输出 `suppressed` 表示被抑制的数量。
- `frame_dropped`、`late_ack`、`dial_failed`、`stream_opened`、`stream_closed`、`stream_dropped_frame` 为 Debug，默认关闭；
  需要逐流排障时用 `slog.LevelVar` 打开 Debug。
- `domain`、`sid`、`domains` 等字段经 `logging.Field` 截断到约 64B，并替换控制字符；不要把对端可控字符串直接拼进消息。
- 生命周期/Error 事件不采样。

## 5. link 与 stream 关联示例

```text
scope=link   event=node_stopped  link_id=7 epoch=3 domain=agent-a ip=2 reason=read_error uptime_ms=813000 streams=3 listeners=1
scope=stream event=stream_closed link_id=7 epoch=3 domain=agent-a sid=2:100->1:80 stream_index=42 reason=link_closed duration_ms=810000 bytes_read=1200 bytes_written=800
```

`link_id` 相同即可把 stream 事件归到同一代物理连接；`epoch` 用于区分 `Session` 的第几次重连；`sid` 用于协议/SID 关联，
`stream_index` 用于本地流表/Trace 关联（`stream.State` 没有 SID 字段）。

## 6. stream 包日志

Node 在 `StreamHub.attachStreamWithLabel` 时把带以下基字段的 logger 注入 `stream.Stream`：

```text
scope=stream module=stream link_id=<link> domain=<domain> ip=<ip> epoch=<epoch> stream_index=<index>
```

`Stream.SetSID` 同时记录该流的 `src->dst` 标签；`stream` 包在每条记录上追加
`component=stream` 和 `sid=<sid>`（避免与 logger 基字段重复）。`stream` 包有自己的事件目录
`stream/event.go`：

| event | 级别 | 场景 | 关键字段 |
|---|---|---|---|
| `stream_overflow` | Error | 接收缓冲溢出，随后 fail-close | `reason=overflow`、`buffered`、`limit`、`sid` |
| `stream_protocol_error` | Warn | `Pipe` 等 legacy 路径的未知 pbuf/读错误 | `header` 或 `error`、`component=stream` |
| `stream_ack_failed` | Warn | `SendDataAck` 写失败（每流 1s Gate） | `error`（error 对象）、`sid`、`suppressed` |
| `stream_dropped_frame` | Debug | 空数据包、已关闭流上的数据包（每流 1s Gate） | `reason=empty_payload/stream_closed`、`sid`、`suppressed` |

- 一次接收缓冲溢出只产生一条 `stream_overflow` Error；不再额外输出
  `closing stream on protocol error` 的 Warn。
- `stream` 包独立使用时没有 Node 的 `link_id`/`scope`/`module` 基字段，但仍会带
  `component=stream` 和 `sid`（若设置了 SID）；`module=stream` 等字段只在 Node
  注入 logger 的路径上存在。
- `Pipe` 是测试/legacy 辅助 API，没有 per-stream logger 注入路径，使用包级 logger
  （`logging.From(slog.Default())`）；不承诺 `link_id`/`stream_index`。生产流请走 Node
  的 `StreamHub` 注入路径。


## 7. 使用方式

```go
lv := new(slog.LevelVar)
lv.Set(slog.LevelInfo) // 默认只看 Info 及以上；排查逐流问题时设 Debug
logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lv}))

sess.SetLogger(logger) // 仅应在 Serve 之前调用；重连后自动注入新 Node
```

- `SetLogger(nil)` 不会清空现有 logger。
- 直接使用 `node.Connect` 的客户端在 `Serve` 前调用 `n.SetLogger`；`Node.Serve` 会输出 `node_started`/`node_stopped`。
- 日志默认使用 `slog.Default()`；不调用 `SetLogger` 时请确保进程级默认 logger 的级别符合预期。
- `Session.Close` 后不应再出现 `session_offline` 或 “reconnecting” 警告；最终状态应为 `closed`，重连计数不因主动关闭增加。

## 8. 与旧日志的兼容说明

- `node disconnected, reconnecting...` 已改为 `node disconnected` + `event=session_offline`；主动关闭不再打这条。
- `push data: stream not found`、`push data ack: ...` 从 Warn 降为 Debug 并采样。
- `late open-stream ack discarded` 从 Warn 降为 Debug。
- `register listener failed` 升为 Error。
- `release port failed` 升为 Error。
- 查询应以 `scope` + `event` 为准，不要依赖消息文本。
