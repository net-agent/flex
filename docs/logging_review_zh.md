# flex 日志体系整体评估（项目视角）

> 评估对象：当前工作树中的生产代码、日志文档与日志测试（以当前工作树为准，node/switcher 的日志治理改动已落地）。
> 评估方式：逐条阅读全部非测试日志调用点；对照 [node_logging_zh.md](node_logging_zh.md)、[logging_zh.md](logging_zh.md) 与 [node_logging_review_zh.md](node_logging_review_zh.md)；用静态扫描统计调用点与事件；运行 `go test ./node ./switcher ./stream ./link`（通过）。
> 本文是**项目级评估与改进路线**，不替代两个包各自的事件目录；事件与字段的最终契约仍以 `node_logging_zh.md` / `logging_zh.md` 为准。
>
> 实施状态（本工作树）：已新增 `internal/logging`，node/switcher/stream 已迁移到项目级 logger；P0 的 dialer ACK 限频、switcher 准入 `remote_ip`，以及 node 的 `remote_vip`、stream 溢出单条事件和 stream 事件目录已落地。下文其余 P1/P2 保留为后续路线；已落地部分以当前代码和 [logging_design_zh.md](logging_design_zh.md) 为准。

## 0. 结论摘要

node 与 switcher 分别完成治理后，两个主模块的日志已经从“出错时顺手打一条”提升到了**可运营的生命周期日志**：稳定 `event`、分层 `scope`/`module`、连接身份字段、按原因分级、热路径采样、`suppressed`、精确计数器、字段截断，以及对应的测试和文档。单看这两个包，设计是自洽的。

但从**项目整体**看，还缺少一层“跨包契约”，当前主要风险不是“事件不够多”，而是下面四类：

1. **少数对端可触发的路径仍在以 Warn 无采样输出**：最典型的是 `node/dialer.go` 的 ACK 失败路径（P0）。这会让一个已认证节点以线速刷受害节点的日志。
2. **同名字段跨包/同包内类型不一致**：switcher 的 `ip` 同时是“虚拟 IP（数字）”和“真实对端 IP（字符串）”；node 的 `remote_ip` 是虚拟 IP，switcher 的 `remote_ip` 是真实 IP；`domains` 在 node 是字符串、在 switcher 是计数；`duration` 与 `duration_ms` 单位不同。跨模块告警/看板会直接失效。
3. **第二梯队模块仍是“日志二等公民”**：`stream` 包有错误日志但没有 `event`，最严重的 `recv buffer overflow` 还会打两条；`link`/`wire`/`packet` 完全没有日志，安全相关的解密/协议错误在 node/switcher 侧只剩一个笼统的 `read_error`；入站 `OpenStream` 的几种拒绝路径（端口未监听、backlog 满、SID 冲突）本地完全不可见。
4. **node 的“采样 + 精确计数”没有闭环**：switcher 用 `contextDrops` 保证采样不掩盖总量，并在 `conn_close` 里给出精确值；node 的 `protocol_violation`、缺失 SID 有的只有采样 gate，late ACK、入站拒绝等连 gate 都没有，且都没有精确计数，关闭摘要也不带这些计数。采样/Debug 关闭时反而看不到“发生了多少次”。

因此建议把下一阶段目标定为：**“两个主模块各自可运营”升级为“整个项目一套可关联、可查询、可审计的日志契约”**。优先修 P0，再统一 schema 与补齐 stream/link 覆盖，最后做共享原语和文档/契约测试。

## 1. 当前日志体系的设计

### 1.1 分层

项目没有独立的 `log` 包，日志能力由 `log/slog` + 各包约定组成：

```text
应用进程
  └─ *slog.Logger（handler / LevelVar / JSON|Text，由调用方提供）
       ├─ switcher.Server
       │    └─ levelHandler(module) × 5：server / registry / router / context / presence
       │         └─ Event 常量 + keyedSampler/logGate + logField + 精确计数器
       ├─ node.Session / node.Node
       │    └─ logAt(level, scope, module, event, msg, attrs...)
       │         ├─ scope：session / link / control / stream
       │         ├─ link_id / epoch / domain / ip / network
       │         └─ stream.Stream（attach 时注入带 link/stream 身份的 logger）
       └─ link / wire / packet / internal
            └─ 不持有 logger，只返回 error
```

这是一个**依赖注入式、无全局单例**的设计：库不拥有输出、轮转、采样配置；调用方决定 handler 和级别。优点是嵌入成本低、可测试、不会把日志写死到某个后端；代价是“公共语义”只能靠约定和文档维持，而当前约定分散在两个包和两份文档里。

### 1.2 四个核心机制

| 机制 | node | switcher | stream |
|---|---|---|---|
| 事件名 | `eventName`（未导出），25 个 | `Event`（导出），24 个 | 无事件名，仅消息 |
| 级别控制 | 单一 base logger + `slog.LevelVar` | `LogConfig` + 每模块 `slog.LevelVar` + `SetLogLevel` | 仅 `SetLogger` |
| 采样 | `logGate`（每 Node/每 lane/kind） | `logGate`（每 ctx/事件）+ `keyedSampler`（准入/订阅） | 无 |
| 字段安全 | `logField`（64B + 控制字符） | `logField`（同实现） | 无统一入口 |
| 精确计数 | `Inspect.Failures` 仅覆盖 dial/ping/watch/heartbeat/port | `contextDrops` + `conn_close` 全量 | 无 |

### 1.3 两个主模块的设计差异

| 维度 | node | switcher |
|---|---|---|
| 身份 | `link_id` + `epoch`，进程内唯一 | `ctx_id`，进程内唯一 |
| 分层 | `scope` 明确区分 session/link/control/stream | 只有 `module`，没有 scope |
| 级别 | 全进程一个 base 级别 | 5 个模块各自级别，可运行期调整 |
| 采样 | 以 per-Node gate 为主 | per-ctx gate + 有界 keyed sampler |
| 关闭摘要 | `node_stopped` / `session_offline`：字节、流、监听器 | `conn_close`：字节、流、时长、5 类丢包精确计数 |
| 文档 | `docs/node_logging_zh.md` | `docs/logging_zh.md` |

设计上的“不对称”本身不一定是问题：node 是客户端库，switcher 是服务端；两者的消费者和故障模型不同。但**字段命名、单位、事件语义**必须有跨包契约，否则同一个进程同时跑 node 与 switcher 时，日志无法被同一套查询消费。

## 2. 打点现状盘点

### 2.1 数量与级别

统计范围：非测试生产代码；按实际 `.logAt(...)` / `.Debug|Info|Warn|Error(...)` 调用点计（不含注释、函数定义、`err.Error()`）。

| 包 | 调用点 | Error | Warn | Info | Debug | 动态级别 |
|---|---:|---:|---:|---:|---:|---:|
| `node` | 39 | 5 | 14 | 7 | 10 | 3 |
| `switcher` | 32 | 5 | 11 | 8 | 8 | 0 |
| `stream` | 8 | 1 | 5 | 0 | 2 | 0 |
| `link` / `wire` / `packet` / `internal` | 0 | 0 | 0 | 0 | 0 | 0 |
| `examples` | 22 处标准库 `log` | — | — | — | — | — |

与改造前的 node（29 Warn + 1 Error、0 Info/0 Debug）相比，级别分布已经合理：生命周期有 Info，后台异常有 Warn，逐流/逐包诊断在 Debug，不变量/资源问题升到 Error。switcher 也保持了 Server/Registry Info、数据面 Warn、逐包 Debug 的分层。

### 2.2 事件目录

- node：`node/event.go` 25 个事件，`docs/node_logging_zh.md` 25 行，**事件常量与目录一一对应**，所有常量都有实际调用点。
- switcher：`switcher/event.go` 24 个事件，`docs/logging_zh.md` 24 行，**同样一一对应**，所有常量都有实际调用点。
- 两端有 3 个同名事件：`late_ack`、`invariant_violation`、`panic_recovered`；语义不同但名称相同。
- `stream` 包 0 个事件常量、0 个 `event` 字段；4 条 `logAt` + 4 条直接 `Warn`/`log`，全部是消息式日志。
- `link`、`wire`、`packet`、`internal` 没有日志调用，只返回 error。

这是当前体系最大的结构特征：**事件目录在 node/switcher 内是完整的，但项目级没有命名空间**。一个进程同时跑两者时，`module=presence`、`event=late_ack`、`event=invariant_violation` 都可能来自不同角色；仅靠字符串无法稳定区分。

### 2.3 生命周期叙事

客户端（node）：

```text
session_started (Info)
  → session_connecting (Debug, 每次尝试)
  → connect_failed (Warn, 失败时)
  → [listener_registered replay=true]  ← 当前实现中在 online 之前
  → session_online (Info)
  → node_started (Info)                ← Serve 进入读循环
  → stream_opened / stream_closed (Debug)
  → node_stopped (Info/Warn)
  → session_offline (Info/Warn)
  → session_closed (Info, 主动关闭)
```

服务端（switcher）：

```text
server_started (Info)
  → auth_failed / conn_rejected (Warn，采样)
  → conn_open (Info)
  → domain_takeover / attach_rejected (Info/Warn)
  → conn_close (Info/Warn，带精确丢包计数)
  → server_stopped (Info)
```

主干事件是齐的：客户端能回答“连上了吗、断了吗、为什么断、恢复了吗”；服务端能回答“谁接入了、为什么被拒、连接结束时发生了什么”。当前的小问题是**顺序**：Session 路径下 `listener_registered`（replay）和 `session_online` 在 `node_started` 之前，阅读日志时会出现“监听先于节点启动、会话先于节点启动”的倒序；字段本身足够关联，不影响正确性，但会影响人工排障的第一印象。

### 2.4 采样与精确计数

switcher 的模式是“**采样日志 + 精确计数**”：

- `Context` 持有每类丢包的 `atomic` 计数（`switcher/context.go` 的 `contextDrops`）；
- 热路径先计数，再按 gate 决定是否输出；
- `conn_close` 把 `spoofed`、`route_miss`、`late_ack`、`send_failed`、`quota_denied` 的精确值写进关闭摘要；
- 准入阶段用有界 `keyedSampler`，避免攻击者用 IP/域名把采样表撑爆。

node 只完成了前半段：

- `dispatcher` 的未知命令/handler 失败有 gate；
- `streamhub` 的缺失 SID 有 gate；
- `dialer` 的 late ACK 是 Debug；
- 但上述路径都**没有精确计数**，`Inspect.Failures` 也不包含 `protocol_violation`、缺失 SID、late ACK、send failure；
- `node_stopped` / `session_offline` 只带字节、流数、监听器数，不带失败计数；
- 当 Debug 关闭时，`logMissingStream`/`logProtocolViolation` 在 `Enabled` 检查处就直接返回，连 gate 的 `suppressed` 都不会累积。

这与项目自己写下的原则相冲突：`docs/logging_zh.md` 明确说“采样行携带 suppressed，连接关闭时 conn_close 给出精确累计计数”。switcher 做到了，node 没有。

### 2.5 测试与文档

- node：`node/log_test.go` 10 条，覆盖 scope/link 关联、stream logger 注入、生命周期、断线、连接失败、字段截断、gate、监听器丢失/重放；断言的是 `event`/字段，不是消息文本。
- switcher：`log_policy_test.go` 12 条、`lifecycle_log_test.go` 6 条、`presence_policy_test.go` 3 条、`server_ops_test.go` 6 条，覆盖模块级别、采样、热路径日志量、`conn_close` 字段、panic/shutdown/domain replacement 等原因。
- `stream` 只有 `SetLogger(nil)` 之类的行为测试，没有 `event`/字段契约测试。
- `link`/`packet`/`wire` 没有日志测试（本来也没有日志）。
- 没有 node+switcher 同进程的集成日志测试，也没有“文档事件表 ↔ 代码常量”的契约测试。

文档方面，两份事件目录质量较高，字段字典和示例都可用；但 `docs/logging_zh.md` 的标题是 “switcher 日志与事件目录”，文件名却是通用的 `logging_zh.md`，容易被误认为项目总目录；`docs/node_logging_review_zh.md` 是改造前的历史审阅，与现行目录并存但没有显眼的“历史文档”标识；`scripts/check-docs.sh` 目前只检查 node 审阅地图覆盖和陈旧 API，不校验日志事件表与代码是否一致。

## 3. 做得好的地方

应先明确：下面的优点不是客套，而是当前评估的基线。后续建议不应破坏它们。

1. **稳定事件名 + 可变消息**：查询/告警以 `event` 为准，消息可以改写；node 和 switcher 都做到了。
2. **node 的关联身份设计完整**：`link_id` 把同一物理连接上的 stream 事件关联起来，`epoch` 区分第几次重连，`sid` 只在 link 内唯一、`stream_index` 用于本地流表关联，这些字段在文档里有明确边界。
3. **switcher 的“采样 + 精确计数”闭环**：这是项目里最成熟的可观测性设计，`conn_close` 一条记录就能回答“这次连接发生了多少异常”，不需要回捞采样日志。
4. **攻击面意识**：准入日志按 IP+reason 限频，协议噪音按 ctx/lane 限频，`keyedSampler` 有 TTL/容量上限，`logField` 有长度/控制字符处理。
5. **日志器注入而非全局单例**：没有把某个日志后端写死；`slog` 标准库、JSON handler、`LevelVar` 都能直接用。
6. **测试断言结构化字段**：node/switcher 的日志测试不是断言英文消息，而是断言 `event`、`scope`、`link_id`、`reason` 等字段，这对后续重构友好。
7. **文档有字段字典和查询语义**：不仅列事件，还解释了 `suppressed`、`duration` 单位、`sid` 唯一性、主被动关闭的级别差异。

## 4. 项目整体视角的问题

优先级定义：**P0** = 会造成误报/日志洪泛，或直接破坏跨模块查询与告警；**P1** = 关键上下文/计数/schema 缺失，常规排障会受阻；**P2** = 可维护性、文档与细节打磨。

### 4.1 P0：对端可触发的无采样 Warn（node dialer）

这是当前最需要先修的问题。

- `node/dispatcher.go` 把**所有**入站 `AckOpenStream` 都路由给 `Dialer.handleAckOpenStreamFrame`，不校验是否存在对应的 pending Dial。
- `node/dialer.go:151-159`：`ack.OK == false` 时调用 `pending.Complete`；若端口没有 waiter，`internal/pending` 返回 `ErrNotFound`，代码随即打 **Warn** `protocol_violation`（`reason=ack_complete_failed`），没有 `logGate`。
- 同一函数 `:172-186` 的 `attach stream to node failed`、`:205-209` 的 `dispatch ack failed` 也是 Warn，同样没有 gate；`Dialer` 结构体没有 gate 字段。
- 这些记录还统一标了 `scope=stream`，但“没有 waiter 的 ACK”可能根本没有对应的 stream；按 `scope=stream` 统计会把控制面 ACK 竞态算成流事件。建议改标 `control`，或在确实有 stream 时再使用 `stream`。
- 在 switcher 拓扑中，任意已认证节点只要把 `AckOpenStream` 的目标 IP 设为受害节点、`Dst.Port` 设为任意值，switcher 的 `router` 只校验源 IP 就转发（`switcher/router.go:68-73`），受害 node 就会以线速产生 Warn。

影响：

- 违反 `docs/node_logging_zh.md` §4 对“对端可按包触发的 `protocol_violation` 每 Node、每 lane/kind 限频”的承诺；
- 默认 Info 级别下 Warn 可见，攻击者可造成磁盘/采集费用膨胀；
- 与 dialer 自己“late ack 是 Debug”的判断不一致：同一类 ACK 竞态，一条是 Debug，三条是 Warn。

建议：

- 给 `Dialer` 增加 per-kind `logGate`（至少 `ackCompleteGate`、`attachGate`），输出 `suppressed`；
- 对**无法匹配 pending** 的 ACK，优先降为 Debug（这是可被对端制造的竞态），或保留 Warn 但必须限频；
- 增加精确计数（如 `AckRejected`/`AckOrphaned`），并纳入关闭摘要；
- 补一条测试：连续发送 N 个无 waiter 的 ACK，断言只出 1 条 Warn 且 `suppressed` 递增。

### 4.2 P0：switcher 的 `ip` 字段类型分裂

同一个 `ip` 键在不同事件里是两种类型：

| 事件 | 代码 | `ip` 的实际值 |
|---|---|---|
| `auth_failed` | `switcher/server.go:433-435` | `remoteIP()` 返回的真实对端 IP **字符串** |
| `conn_rejected` | `switcher/server.go:410-420` | 真实对端 IP **字符串** |
| `limiter_table_full` | 同上 | 真实对端 IP **字符串** |
| `conn_open` / `conn_close` | `switcher/server.go:477-488` | `ctx.IP` **uint16 虚拟 IP** |
| `attach` 相关 | `switcher/registry.go:106` | `lease.ID()` **uint16 虚拟 IP** |

而 `docs/logging_zh.md:51` 把 `ip` 定义为“连接分配的虚拟 IP”。结果是：

- 按 `ip=203.0.113.5` 查 `conn_open` 查不到；
- 按 `ip=42` 查 `auth_failed` 查不到；
- 同一字段在不同事件里 JSON 类型不同（string vs number），下游强类型 schema 会解析失败。

建议：准入类事件（`auth_failed`、`conn_rejected`、`limiter_table_full`）改用 `remote_ip`；`ip` 只保留虚拟 IP。为兼容已有看板，可在过渡期同时输出 `ip` 与 `remote_ip`，并在文档标记 `ip` 的旧语义废弃。

### 4.3 P1：跨包字段 schema 不一致

| 字段 | node | switcher | 问题 |
|---|---|---|---|
| `ip` | uint16 虚拟 IP（`node/log.go` base） | 虚拟 IP 或真实 IP 字符串（见 4.2） | 同键不同类型 |
| `remote_ip` | **uint16 虚拟 IP**（`node/dialer.go:117`） | **字符串真实 IP**（`switcher/server.go:480,488`） | 同键不同类型/语义 |
| `domains` | 逗号拼接字符串（`node/session_presence.go:183`） | 数量 int（`switcher/presence.go:398`） | 同键不同类型 |
| `duration` / `*_ms` | `duration_ms`、`uptime_ms`、`elapsed_ms`、`retry_in_ms` | `duration`（JSON 纳秒） | 单位不一致 |
| `src` / `dst` | 字符串 `ip:port`（`node/dispatcher.go`） | `src_ip`/`dst_ip` 数字（`switcher/router.go`） | 粒度/类型不同 |
| `remote_domain` / `target_domain` | `remote_domain`（dial 目标） | `target_domain`（路由目标） | 同概念不同名 |
| `error` | error 对象（大多数） | error 对象（大多数） | stream 包用 `err.Error()` 字符串（`stream/ack.go:178`） |
| `addr` | 虚拟 `ip:port`（`listener_registered`） | 物理监听地址（`server_started`） | 同键不同语义 |
| `scope` | 有（session/link/control/stream） | 无 | 同进程混跑时分层信息缺失 |
| `module` | 客户端模块（含 `presence`） | 服务端模块（含 `presence`） | 命名空间重叠 |
| `event` | 未导出常量 | 导出 `Event` | Go API 不对称 |
| `component` / `role` | 无 | 无 | 无法区分同进程的 node/switcher |

其中 `remote_ip` 和 `domains` 是新增的具体问题，容易被忽略：

- `node/dialer.go:117` 的 `remote_ip` 是 `dst.IP`，即虚拟 IP；`docs/node_logging_zh.md:42` 的事件目录列了 `remote_ip`/`remote_port`，但字段字典 §3 没有定义它们，读者会默认它和 switcher 的 `remote_ip` 一样是真实 IP。
- `switcher/presence.go:398` 的 `domains` 是数量；`docs/logging_zh.md` 的事件目录写 `domains`，但没有说明它是 count。node 的同名字段是字符串，二者不能共用查询。

建议按 5.2 的字段规范做一次收敛；至少先修 `ip`/`remote_ip`，并在字段字典中给每个字段标注**类型 + 单位 + 语义 + 是否对端可控**。

### 4.4 P1：stream 包没有进入事件体系

`stream` 是项目里唯一既产生 Error/Warn、又完全没有 `event` 的公共包：

- `stream/handler.go:48`：`recv buffer overflow, closing stream`，Error，字段 `buffered`/`limit`；
- `stream/handler.go:61`：`closing stream on protocol error`，Warn，`reason=overflow`；
- `stream/handler.go:34/44`：空包/已关闭流，Debug；
- `stream/ack.go:174-183`：`SendDataAck failed`，Warn，`error` 用 `err.Error()` 字符串；
- `stream/pipe.go:73/88/104`：`slog.Warn` 直接用全局默认 logger，没有 `scope`/`link_id`/`sid`。

问题不在“消息写得不好”，而在：

1. 最严重的流级错误（接收缓冲溢出）无法按 `event` 查询/告警；
2. 同一个溢出会打两条（Error + Warn），默认 Info 级别下两条都可见，第二条不提供新信息；
3. `SendDataAck failed` 的 `error` 是字符串，和 node/switcher 的 `error` 对象不一致；
4. `Pipe` 是导出 API，使用全局 logger，调用方配置的 logger/字段完全不起作用；`docs/node_logging_zh.md:120-124` 只对“Node attach 的流”成立，对独立使用 `stream.New`/`Pipe` 的调用方不成立。

建议：

- 新增 `stream/event.go`，至少定义 `stream_overflow`（Error）、`stream_protocol_error`（Warn）、`stream_ack_failed`（Warn）、`stream_dropped_frame`（Debug）；
- 溢出只保留一条 Error（带 `reason=overflow`、`buffered`、`limit`），把 `failClose` 的 Warn 删除或降为 Debug；
- `ackTracker` 统一用 `error` 对象，并加 `event`；
- `Pipe` 改用可注入 logger（或在文档明确标记为测试/legacy、不承诺字段）。

### 4.5 P1：presence gap 的两层重复处理与放大

`node` 的 presence 在 Session 场景下有**两份**版本视图：

- `Watcher`（随 link 生死）在 `node/watcher.go:120-126` 检测 gap，打 Warn，异步 `resync`，然后 **return，不把事件交给 handler**；
- `presenceState`（跨重连）在 `node/session_presence.go:110-118` 也维护自己的 view；由于 Watcher 没有把 gap 事件透传，Session 的 view 仍停在旧版本；
- 下一个事件到达时，Session 层再次判定 gap，再打一条同名 Warn，再发起一次 resync。

更严重的是：

- `PresenceView.applyEvent` 在 gap 时不推进版本（`node/presence_view.go:62-64`），所以 resync 完成前，**后续每个事件都会再次命中 gap**；
- `presenceState.resyncing` 字段在 `node/session_presence.go:31` 声明，但 `:116` 的 `go p.resync(...)` 没有使用它；Watcher 层有 `LoadOrStore` 去重（`node/watcher.go:140`），Session 层没有；
- 结果是一个持续跳版本的域名可以同时造成 Warn 刷屏和多个并发 Watch RPC（每个 5s 超时）。

建议：

- 明确 gap 的唯一 owner：要么 Watcher 只维护版本、把 gap 事件透传给 Session，由 Session 统一 resync；要么 Session 不再独立检测，直接使用 Watcher 的视图；
- 给 `presence_gap` 加 gate（或至少按 domain/epoch 去重）；
- 把 gap 记录补成 `from_version`/`to_version`（当前只有目标 `version`，无法判断缺口大小）；
- Session 层补 `resyncing` 去重，并加测试：注入一次 gap，断言只发生一次 resync、一条 Warn、两层视图一致。

### 4.6 P1：node 的采样没有精确计数闭环

具体缺口：

- `node/streamhub.go:299-312` 的 `logMissingStream`：只有 gate，没有计数；`Enabled(Debug)==false` 时直接返回，连 gate 也不走；
- `node/dispatcher.go:213-232` 的 `logProtocolViolation`：同上；
- `node/dialer.go:199-203` 的 `late_ack`：没有 gate、没有计数；`node/watcher.go:110` 与 `node/pinger.go:89-91` 更直接丢弃 `pending.Complete` 的 `ErrNotFound`，迟到的 Watch/Ping ACK 连 Debug 都没有。switcher 对同类 ping ACK 有 `late_ack` Debug（`switcher/router.go:177-180`），node 只有 dialer 一条路径有。
- `node/listenhub.go` 的入站拒绝路径：没有日志、没有计数（见 4.7）；
- `node/node.go:408-432` 的 `node_stopped` 与 `node/session_conn.go:407-434` 的 `session_offline`：只带 `bytes_in/out`、`streams`、`listeners`，不带失败计数；
- `node/observe.go:45-53` 的 `FailureStats` 只有 dial/ping/watch/heartbeat/port，没有 `ProtocolDrops`、`LateAcks`、`SendFailed`。

对比 switcher：`Context` 每类丢包都有 atomic 计数，`conn_close` 带精确值。建议 node 至少补：

```text
FailureStats:
  ProtocolDrops   // 未知命令、handler 失败、未知 SID、ACK 失败
  LateAcks        // dial/watch/ping 的迟到 ACK
  SendFailed      // Node.SendFrame 失败（或 stream ack 失败）
  OpenRejected    // 入站 OpenStream 拒绝（按 reason 细分）
```

并把这些字段加入 `node_stopped`/`session_offline` 的关闭摘要与 `Inspect`。这样即使 Debug/采样关闭，运维仍能回答“这次连接发生了多少次协议异常”。

### 4.7 P1：入站 OpenStream 的拒绝路径本地不可见

`node/listenhub.go` 的 `handleOpenFrame` 在三种情况下只设置 `ackMessage`，然后返回：

- `:133-137` 端口未监听（`ErrListenerNotFound`）；
- `:168-171` `attachStreamWithLabel` 失败（常见原因：SID 已存在）；
- `:179-183` listener 已关闭或 backlog 满（`ErrListenerClosed`/`ErrListenerBacklogFull`）。

这些错误只出现在给对端的 ACK 里，**本地没有日志、没有计数、事件目录里也没有对应事件**。其中“dial 了一个我没监听的端口”是最常见的配置错误；“backlog 满”是明确的过载信号。建议新增一条统一事件（例如 `stream_open_rejected`），带 `port`、`src`、`sid`、`reason`，按对端可控程度决定 Debug/Warn 并采样；同时加计数。

### 4.8 P1：link/secure 的错误在高层被压成 `read_error`

`link` 层没有日志是正确的（它不知道也不应该决定日志策略），但错误语义在 node/switcher 的 close 分类里丢失了：

- `link/secure.go:22` 的 `errControlPayload` 未导出；`:127` 的 AEAD 解密失败、`:150` 的“安全连接上收到 handshake 帧”最终都只能作为普通 read error 返回；
- `link/link.go:161-169` 的 header/payload/frame 错误被包装成 `link: decode header: ...`、`link: read payload: ...`；
- node 的 `nodeStopReason`（`node/log.go:163-194`）和 switcher 的 `classifyCloseReason`（`switcher/server.go:525-554`）只识别 handshake、write、net closed、timeout 等少数 sentinel；
- `wire` 已经有 `ErrShortHeader`、`ErrUnknownCommand`、`ErrClassMismatch`、`ErrPayloadOverflow` 等导出 sentinel，但分类器没有使用。

结果是：对端发来的畸形帧、AEAD 校验失败、未知命令导致的断开，在日志里都叫 `read_error`，与网络重置无法区分；这类事件对安全审计很重要。建议：

- 导出/新增 `link.ErrProtocol`（或复用 `wire` sentinel），在 `link` 的 `ReadFrame` 路径上保持 `errors.Is` 可判定；
- node/switcher 的分类器增加 `protocol_error`/`security_error` reason；
- 补测试：构造短 header、未知命令、AEAD tag 错误，断言 reason 和 level。

### 4.9 P1：字段安全与无界 error

已做对的部分：node 的 `domain`、`network`、`sid`、`local`、`remote`、`domains` 都经过 `logField`；switcher 的 `mac`、`target_domain`、注册失败相关 domain 也经过了 `logField`。

仍有缺口：

1. **switcher 的 `ctx.Domain` 在多处直接输出**：`switcher/context.go:161-164` 把传入的 `domain` 原样 `With` 到 logger；`switcher/server.go:392,479,487`、`switcher/router.go:45,85` 也直接输出 `ctx.Domain`。正常握手路径会先 `Normalize`（`link/handshake.go:309-313`），所以域名字符集/长度受限；但 `NewContext` 是导出 API，`Context.Domain` 也是导出字段，嵌入方可以绕过这个保证。建议在这些边界统一 `logField`，不要依赖“上游已经 normalize”的隐含不变量。
2. **node 的 `error` 可能包含无界对端数据**：`node/dialer.go:152` 用 `errors.New(ack.Error)` 构造 error，`node/watcher.go:110` 同理；watcher 的 error 会在 `node/session_presence.go:184` 以 Warn 落盘，dialer 的 error 会在 `node/dialer.go:120` 的 `dial_failed` 以 Debug 落盘。`logField` 只处理字符串字段，不覆盖 `error`；`wire.MaxPayloadSize` 是 64KB，单条记录可被放大到 64KB 级别。switcher 的 `auth_failed.error` 等目前主要是本地错误，风险较低，但 `presence`/`registry` 的 error 也建议统一设上限。
3. **`panic`/`stack` 原样落盘**：`node/node.go:390` 和 `switcher/server.go:388-389` 把 `r any` 和完整 `debug.Stack()` 写入，`panic` 值如果包含帧内容可能是大字符串。建议 `logField(fmt.Sprint(r))`，`stack` 截断到固定行数/字节数。
4. **`logField` 两处逐字节重复**：`node/log.go:227-244` 与 `switcher/log.go:239-256`；任何一侧修改都会让“两端都截断到 64B”的契约悄然失效。

### 4.10 P1/P2：Debug 不是“免费开关”

node 的 Debug 路径中，以下几条是高频/对端可控且**没有 gate**：

- `stream_opened`/`stream_closed`：每流两条，`node/streamhub.go:95-125`；
- `dial_failed`：每次同步 Dial 失败一条，`node/dialer.go:104-121`；
- `late_ack`：每个迟到 ACK 一条，`node/dialer.go:199-203`；
- `frame_dropped`（ignore ping）：每个被忽略的 ping 一条，`node/pinger.go:57-61`；
- `stream` 的空包/已关闭流丢弃：每包一条，`stream/handler.go:34,44`。

switcher 的 Debug 路径基本都有 gate（`route_miss`、`late_ack`、`send_failed`、`subscribe_changed`），并带 `suppressed`。node 文档建议用 `slog.LevelVar` 打开 Debug，但没有提示“打开后日志量会随流/包线性增长”。建议：

- 对上述路径加 gate，或明确改用 `Trace`（`node.Trace.StreamOpen/StreamClosed`）承担逐流审计；
- 在 `node_logging_zh.md` 中区分“Debug 诊断事件”和“Trace 逐流事件”，给出容量预期；
- `stream.logAt` 在构造 attrs 前检查 `Enabled`，避免 Debug 关闭时仍为每个空包分配 `sid` slice。

### 4.11 P2：实现重复、API 不对称与配置可观测性

- `logGate` 在 node/switcher 各一份；`logField` 各一份；`levelHandler` 只在 switcher；`newModuleLogger` 只在 switcher（且仅测试使用）。这些都应抽到 `internal/logging`，否则下一个包会复制第三份。
- node 事件常量未导出，switcher 的 `Event` 已导出；消费者对 node 只能硬编码字符串，API 不对称。建议至少提供 `node.Event` 类型和导出常量（非破坏性），或在文档中明确“字符串是唯一契约”。
- node 没有 per-module/scope 的 `SetLogLevel`；switcher 有 5 个模块的 `LevelVar`。node 打开 `stream` Debug 会同时打开 dispatcher 的逐包 Debug，粒度太粗。建议引入 `node.LogConfig`（按 `scope` 或 `module`），复用同一套 `levelHandler`。
- node 的配置变更没有日志：`SetSchedulerConfig`、`SetFlowConfig`、`SetConnectTimeout`、`SetDetachRetention` 都不产生 `config_changed`；`session_started` 也不带 scheduler policy。switcher 的 `SetLimits`/`SetSchedulerConfig` 有 `config_changed`，但 `SetLogLevel` 本身没有审计记录。建议统一 `config_changed`（含 `change`、旧值/新值）；日志级别变更也应留痕，便于解释“为什么突然出现 Debug 日志”。
- 生命周期顺序：`Session.serveNode` 在 `node.Serve()` 之前调 `listeners.attachAll` 和 `session_online`，所以 `listener_registered(replay=true)`、`session_online` 会早于 `node_started`（`node/session_conn.go:364,379,388`）。不影响查询，但建议在文档中说明，或把 `node_started` 提前到 Node 安装完成时。
- `switcher/registry.go:167` 忽略 `ctx.ipLease.Release()` 的返回值；node 对端口释放失败会打 `invariant_violation` Error。建议对齐，释放失败时打 Error 并带 `ip`/`ctx_id`。
- `switcher/router.go:118` 的 `dispatch` default 分支直接 `f.Release()`，对“发往 switcher 的未处理命令”没有日志/计数；`switcher/router.go:146-155` 的 ping 目标不存在也不递增 `route_miss`。建议至少加 Debug 采样和计数。
- `switcher/presence.go:387` 的 `subscribeGate` 丢弃了 `suppressed`（`if ok, _ := ...`），与 `docs/logging_zh.md` “采样行携带 suppressed”不符；`switcher/presence.go:421-422` 的 `invariant_violation` 没有 `reason` 字段，与事件目录不一致。
- `switcher/registry.go:72` 的 `attach_rejected reason=domain_in_use` 是 Info；同一类“拒绝接入”在 `auth_failed`/`conn_rejected` 是 Warn。建议重新审视级别：域名被占用（尤其是存活探测成功）更像 Warn/审计事件，而不是普通 Info。
- 默认 logger / nil 语义不一致：`switcher.NewServer(..., nil, ...)` 会回退到 `slog.Default()`；`node.SetLogger(nil)`、`stream.SetLogger(nil)` 是 no-op，保留原 logger。库没有“关闭日志”的显式选项，调用方必须传 `slog.New(slog.DiscardHandler)`。建议统一为“构造时 nil=默认，setter 时 nil=no-op”，并在文档中写明如何彻底关闭。
- `docs/node_logging_zh.md:31` 的 `session_closed` 承诺 `uptime_ms`/`streams`/`listeners`，但 `node/session_conn.go:455-467` 在 `node == nil`（从未连接就 Close）时不会输出这些字段；建议文档注明条件。
- `docs/logging_zh.md:34` 的 `route_miss` 承诺 `reason`/`dst_ip`/`target_domain`，但 `switcher/router.go:83-86`（转发失败）没有 `reason`，`:216-220`（解析域名失败）没有 `dst_ip`；建议统一字段或按两条事件拆分。
- `stream/pipe.go` 使用全局 `slog`；`stream/ack.go` 用 `err.Error()` 字符串；`stream` 的 `logAt` 没有 `event` 参数。这些是 4.4 的细节，但也是“stream 包没有进入事件体系”的直接原因。

### 4.12 P2：文档、示例与 CI

- 没有项目级日志总览：字段/单位/命名空间/关联键/查询示例分散在 node 与 switcher 两份文档中；`docs/logging_zh.md` 的文件名与内容（switcher-only）不匹配。
- `docs/manual_zh.md` 的 node/switcher 观测章节链接到两份文档，但没有解释“同时使用 node 与 switcher 时如何配置一个 logger、如何关联两侧记录”。
- `examples/*` 全部使用标准库 `log`/`log.Fatal`，没有展示 `slog.NewJSONHandler` + `LevelVar` + `SetLogger` 的推荐配置；用户从示例开始接入时，第一眼看到的不是结构化日志。
- `switcher/README.md` 的日志示例使用 Text handler 输出（`duration=1m2s`），而 `docs/logging_zh.md` 说明 JSON 中 `duration` 是纳秒；两处要明确“不同 handler 的呈现不同”，避免读者把示例当成字段契约。
- `scripts/check-docs.sh` 不校验日志事件表；没有“事件常量 ↔ 文档表格”的契约测试，也没有跨包字段类型测试。当前 `ip` 的分裂就是文档与代码各写各的典型结果。

## 5. 建议的目标设计

### 5.1 共享原语，不共享事件目录

建议新增 `internal/logging`（或 `internal/obs`），只放**与业务无关的原语**：

```go
type Gate        // 现有 logGate
type KeyedSampler // 现有 keyedSampler
func Field(string) string // 现有 logField
type LevelConfig // module -> *slog.LevelVar
func NewModuleLogger(base *slog.Logger, name string, lv *slog.LevelVar) *slog.Logger
```

事件目录仍留在各包（`node/event.go`、`switcher/event.go`、新增 `stream/event.go`），因为事件名是各包的领域契约，不应该被一个全局枚举耦合。共享原语的价值是：采样/抑制/截断/级别过滤只有一种语义，测试只写一份。

### 5.2 建议的项目级字段规范

| 类别 | 字段 | 类型/单位 | 说明 |
|---|---|---|---|
| 公共 | `component` | string | `node` / `switcher` / `stream`，解决同进程命名空间 |
| 公共 | `module` | string | 组件内子模块，保持现有值 |
| 公共 | `event` | string | 稳定事件名；跨包不要求唯一，靠 `component` 区分 |
| 公共 | `scope` | string | node 必填；switcher 可选，建议至少 `server` |
| 公共 | `reason` | string | 稳定原因枚举；按 `component+event` 定义取值 |
| 公共 | `error` | string（有界） | 建议统一为截断后的字符串，或自定义 `LogValuer` 限长 |
| 公共 | `suppressed` | int64 | 采样抑制数；每个采样行必带 |
| node 身份 | `link_id` / `epoch` | uint64 | 进程内物理连接/连接代数 |
| node 身份 | `domain` / `ip` | string/uint16 | 本节点身份 |
| node 流 | `sid` / `stream_index` | string/int32 | link 内 SID / 进程内流索引 |
| switcher 身份 | `ctx_id` | int | 进程内连接 ID |
| switcher 身份 | `domain` / `ip` | string/uint16 | 客户端身份 |
| 网络地址 | `remote_ip` | string | **真实对端 IP**，仅此含义 |
| 网络地址 | `remote_vip` / `remote_port` | uint16 | 虚拟对端地址，避免和 `remote_ip` 混用 |
| 网络地址 | `local_addr` / `remote_addr` | string | 物理地址（可选，用于跨进程关联） |
| 度量 | `duration_ms` / `uptime_ms` / `elapsed_ms` / `retry_in_ms` | int64 | 统一毫秒；新增字段不再用裸 `duration` |
| 度量 | `bytes_in` / `bytes_out` / `streams` / `listeners` | int64/int | 与现有保持一致 |
| 计数 | `active` / `limit` / `capacity` / `in_use` | int | 配额/资源 |

过渡策略：

- switcher 的 `ip` 在准入事件中先同时输出 `ip` + `remote_ip`，文档标记 `ip` 旧语义废弃；下个大版本移除。
- switcher 的 `duration` 保留，同时新增 `duration_ms`；新看板只用 `_ms`。
- node 的 `remote_ip` 改名为 `remote_vip`（或保留 `remote_ip` 但明确为虚拟 IP）；不要与 switcher 的真实 `remote_ip` 混用。
- `domains`：switcher 改为 `domain_count`；node 保留 `domains` 字符串（或改为数组），字段字典明确类型。

### 5.3 事件命名空间

不建议给所有事件加包前缀（会破坏现有查询），建议：

1. 所有记录加 `component` 基字段（node/switcher/stream）；
2. 保留现有 `event` 字符串；
3. 在项目级文档中维护“同名事件语义表”，例如：

| event | node 含义 | switcher 含义 |
|---|---|---|
| `late_ack` | Dial 超时后迟到的 OpenStream ACK（scope=stream） | Ping 超时后迟到的 ACK（module=router） |
| `invariant_violation` | 端口释放失败/心跳 checker 为空 | IP 冲突/订阅应答编码失败 |
| `panic_recovered` | Node.Serve panic | ServeConn panic |

4. 对确实容易混淆的事件，可在新版本中改名（例如 `ping_ack_late`），但需要文档和看板同步。

### 5.4 关联键

短期（不改协议）：

- node 的 link 记录增加 `remote_addr`（物理对端，通常是 switcher 地址）和 `local_addr`；
- switcher 的 `conn_open`/`conn_close` 增加 `local_addr`（监听地址）和可选的 `instance_id`；
- 应用通过 base logger 注入 `service`/`instance`/`host`（当前 `slog.Logger.With` 会保留这些 attrs，node 的 `streamLogger` 和 switcher 的 module logger 都不会丢）；
- 文档给出“无 NAT 时用 `domain + ip + 时间窗` 关联；有 NAT 时用 `remote_addr`/`local_addr` + 时间窗”的说明。

长期（可选）：在 v4 握手中增加客户端生成的 `conn_id`/`trace_id`（利用现有 padding 或新版本），node 与 switcher 都记录；这是唯一能稳定跨进程关联的方案，但需要协议兼容性评估，不建议在本次治理中仓促加入。

### 5.5 stream 与 link 的边界

- `stream`：新增事件目录；只保留真正需要告警的事件（overflow、协议错误、ack 写失败），逐包丢弃用 Debug + gate；`Pipe` 明确为测试/legacy，不承诺字段。
- `link`：仍然不持有 logger；但应把“可分类的失败”用 sentinel 表达（`ErrHandshakeRejected` 已有，`ErrControlPayload` 目前未导出、应导出；必要时新增 `ErrProtocol`），让上层能选择日志级别和 reason。
- `link` 的 fair writer 可以在关闭时暴露计数（丢弃帧数、排队流数、队列峰值），由 node/switcher 写入关闭摘要；这比在 link 里打日志更符合分层。

### 5.6 级别与配置

- node 引入 `LogConfig`（建议按 `scope`：session/link/control/stream；或按 module，二者选一，避免模块过多），复用 switcher 的 `levelHandler`；
- `Session.SetLogger` 与 `SetLogLevel` 的调用时机写清楚；`Node.SetLogger` 的注释要说明“已 attach 的 stream 不会被替换，除非使用 `LevelVar`”；
- 所有 `Set*Config`（node 与 switcher）统一发 `config_changed`，包含 `change`、`old`、`new`；`SetLogLevel` 也记录一条 Info（在级别变更前/后按可见性选择）；
- 文档给出“默认 Info 下会看到什么、Debug 打开后量级如何、如何只开 stream/control”的表格。

### 5.7 文档与契约测试

- 把 `docs/logging_zh.md` 重命名为 `docs/switcher_logging_zh.md`（或在文件头明确“本文只描述 switcher”），新增 `docs/logging_zh.md` 作为项目级总览/索引；总览包含：分层、字段规范、事件映射、关联键、查询示例、配置示例、采样规则。
- 在 `scripts/check-docs.sh` 或新的 Go 测试中加入：
  - 解析 `node/event.go`、`switcher/event.go` 的常量，与两份事件目录表格比对（缺失/多余都失败）；
  - 对关键事件做 JSON capture 断言字段类型（至少 `auth_failed.remote_ip` 是 string、`conn_open.ip` 是 number、`node_stopped.duration_ms` 是 number）；
  - 检查 `node/*.go` 新增文件仍被 `node_review_map_zh.md` 覆盖（已有）；
  - 检查文档中出现的 `event` 名在代码中存在（反向检查）。
- 给 `stream` 增加 `log_test.go`，给 node+switcher 增加一个同进程集成日志测试；测试断言 `component`/`event`/关键字段，而不是消息文本。

### 5.8 示例与运维手册

- `examples/echo`、`examples/ping` 等至少有一个展示推荐配置：

```go
level := new(slog.LevelVar)
level.Set(slog.LevelInfo)
logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
srv := switcher.NewServer(password, logger, nil)
sess.SetLogger(logger)
```

- 文档增加“常用查询”小节：
  - 客户端是否在线：`component=node event=session_online|session_offline|session_closed`，按 `domain` 分组；
  - 服务端准入：`component=switcher event=conn_open|conn_close|auth_failed|conn_rejected`，按 `remote_ip` 分组；
  - 流异常：`scope=stream AND level>=WARN`（在 stream 事件化后改为 `event=stream_overflow` 等）；
  - 关联一次断线：同一 `link_id` 的 `node_stopped` + stream 事件；同一 `ctx_id` 的 `conn_close`；跨进程用 `domain+ip+时间窗`。
- 文档增加“字段安全/保留期”说明：`domain`、`ip`、`mac` 属于设备/网络标识，按部署策略设定保留期与访问控制；不要记录 payload、密码、PSK。

## 6. 改进路线（按优先级）

| 优先级 | 事项 | 验收标准 |
|---|---|---|
| P0 | 给 node dialer 的 ACK 失败路径加 gate/降级，补精确计数 | 无 waiter 的 ACK 连续 N 条只出 1 条（或 1 条/秒），`suppressed` 递增；测试覆盖 |
| P0 | switcher 准入事件 `ip` → `remote_ip`，固定字段类型 | `auth_failed`/`conn_rejected`/`limiter_table_full` 输出 `remote_ip` string；`conn_open/close` 的 `ip` 仍为 number；JSON schema 测试 |
| P1 | 统一 `remote_ip`/`remote_vip`、`domains`/`domain_count`、`duration_ms`、`src_ip`/`dst_ip`、`remote_domain`/`target_domain` | 字段字典标注类型/单位/语义；跨包查询示例可执行 |
| P1 | stream 事件化：`stream_overflow`、`stream_protocol_error`、`stream_ack_failed`；溢出只打一条 | 单次溢出只产生 1 条 Error（Debug 下可加 1 条 `stream_closed`）；`error` 为对象；测试断言 `event`/`sid`/`link_id` |
| P1 | node 补齐 `ProtocolDrops`/`LateAcks`/`SendFailed`/`OpenRejected` 计数并写入关闭摘要 | `Inspect` 和 `node_stopped`/`session_offline` 可看到精确值；采样关闭时仍可计数 |
| P1 | presence gap 单 owner、from/to、去重、gate | 一次 gap 只产生一条 Warn、一次 resync；两层视图最终一致；测试覆盖 |
| P1 | 入站 OpenStream 拒绝路径增加事件与计数 | 端口未监听/backlog 满/SID 冲突在本地可见，带 reason/port/sid；有采样 |
| P1 | link/secure 错误分类：`ErrProtocol`/`ErrControlPayload`，node/switcher 增加 `protocol_error`/`security_error` reason | 畸形 header、未知命令、AEAD 失败不再落入 `read_error`；测试覆盖 |
| P1 | 字段安全：switcher 全量 `logField`；node 对 peer-derived error 限长；panic/stack 截断 | 代码审计确认所有对端可控字符串/错误都有界；新增测试 |
| P2 | 抽取 `internal/logging` 原语（Gate/Sampler/Field/LevelConfig） | node/switcher/stream 共用一套；原语单测只有一份 |
| P2 | node `LogConfig`/`SetLogLevel`；配置变更 `config_changed` | 可只开 stream/control 的 Debug；所有 `Set*Config` 有审计日志 |
| P2 | 项目级日志总览 + 字段规范 + 查询手册 + 事件映射 | `docs/logging_zh.md` 成为索引；两份包文档互链；示例展示 JSON logger |
| P2 | 文档/契约测试；stream 日志测试；node+switcher 集成日志测试 | CI 能在事件/字段漂移时失败 |
| P2 | 默认 logger/`SetLogger(nil)` 语义、生命周期顺序、`attach_rejected` 级别、`ipLease.Release` 日志等细节 | 文档明确；行为有测试或注释 |

## 7. 查询与排障示例（建议写入运维文档）

> 下面使用 5.2 建议的 `component` 字段；在落地前，用现有 `module`/`scope`/`event` 做等价查询。

### 7.1 客户端

```text
# 某个节点最近是否在线
component=node AND event IN (session_online, session_offline, session_closed) AND domain=agent-a

# 连接失败原因分布
component=node AND event=connect_failed | stats count by reason, stage

# 一次断线的完整叙事
component=node AND link_id=7   # node_started / stream_closed / node_stopped
component=node AND event=session_offline AND domain=agent-a
```

### 7.2 服务端

```text
# 某个客户端的接入历史
component=switcher AND event IN (conn_open, conn_close) AND domain=agent-a

# 准入失败（注意用 remote_ip，不要用 ip）
component=switcher AND event IN (auth_failed, conn_rejected, limiter_table_full) | stats count by remote_ip, reason

# 连接结束时的异常总量
component=switcher AND event=conn_close AND (spoofed > 0 OR route_miss > 0 OR late_ack > 0 OR send_failed > 0)
```

### 7.3 跨进程关联

当前没有共享 trace id，推荐：

- 同一时间窗内，用 `domain + 虚拟 ip` 关联 node 的 `session_online` 与 switcher 的 `conn_open`；
- 有 NAT/多实例时，用 node 的 `remote_addr`、switcher 的 `local_addr` + `instance_id` 缩小范围；
- 长期建议在握手中加入 `conn_id`，两端都记录，作为唯一关联键。

## 8. 附录

### 8.1 node ↔ switcher 事件映射

| 客户端 node | 服务端 switcher | 说明 |
|---|---|---|
| `session_started` | `server_started` | 进程/会话启动，不是一一对应 |
| `session_online` | `conn_open` | 一次成功接入 |
| `session_offline` | `conn_close` | 一次断开；reason 语义需映射 |
| `session_closed` | — | 客户端主动关闭 |
| `connect_failed` | `auth_failed` / `conn_rejected` | 连接/握手/准入失败 |
| `listener_registered` / `listener_lost` | — | 客户端监听 |
| `stream_opened` / `stream_closed` | — | 虚拟流生命周期 |
| `presence_gap` / `presence_resync` | `subscribe_rejected` / `presence_notify_dropped` | 控制面订阅 |
| `port_exhausted` | `ip_pool_exhausted` | 不同资源池，不是同一事件 |
| `panic_recovered` | `panic_recovered` | 同名，`component` 区分 |

### 8.2 reason 映射（常见）

| node reason | switcher reason | 含义 |
|---|---|---|
| `peer_closed` | `client_closed` | 对端正常关闭 |
| `link_closed` / `node_closed` | `conn_closed` / `context_closed` | 本地关闭/连接已断 |
| `read_timeout` | `read_error`（或新增 `read_timeout`） | 读超时 |
| `write_failed` | `write_failed` | 写失败 |
| `heartbeat_failed` | — | 客户端心跳失败 |
| `session_closed` | `server_shutdown` / `domain_replaced` | 主动关闭/被替换 |
| `protocol_error`（建议） | `protocol_error`（建议） | 协议/解密错误 |

### 8.3 评估方法与限制

- 计数来自静态扫描（grep/AST），不含测试文件；调用点数量会随重构变化，报告中用“约/静态计数”表述。
- 没有生产流量与日志采样数据，无法评估真实日志量；高频判断基于代码路径（对端可按包触发、每流/每包）。
- `examples/web-client` 的前端日志查看器不在本次范围；本文只评估 Go 侧日志。
- 本次评估未修改生产代码；node/switcher 的现有日志治理成果应保留，改动建议以“不破坏现有事件名”为前提分批落地。
