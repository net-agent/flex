# node 模块日志打点审阅（客户端视角）

> 审阅对象：`node` 包全部生产代码（改造前 20 个文件）中的日志调用，以及直接为 Node 输出日志的 `stream` 包路径。
> 审阅方式：逐条阅读调用点、对照 `switcher` 现有日志模型、用临时探针实际验证关键路径（探针已删除）。
> 结论先行：**当前 node 日志更像“出错时的实现片段”，还不是“客户端可运营的生命周期日志”。**

> 说明（2026-12）：本文是改造前的审阅记录；对应的日志改造已经实施，运行期契约、事件目录与字段说明见 [node_logging_zh.md](node_logging_zh.md)。下文“现状/建议”保留作为改造背景，不代表当前代码。

## 1. 结论

| 维度 | 判断 | 主要依据 |
|---|---|---|
| 清晰性 | **不足** | 没有 `event`/`module`/连接身份字段；消息偏实现视角；同一含义有多种措辞；JSON 字段不一致 |
| 关键事件 | **明显遗漏** | 30 条日志中 0 条 Info；连接成功、重连成功、会话关闭、监听重放、Dial、端口耗尽、流级异常等没有默认日志 |
| 日志等级 | **不合理** | 29 条 Warn + 1 条 Error，0 Info、0 Debug；正常事件被当成异常，严重事件只到 Warn |
| 可运维性 | **不足** | 无采样、无字段截断、stream 日志绕过 `SetLogger`、没有 node 日志契约文档 |
| 正确性 | **有缺陷** | Session 正常 Close 会打出“断线重连”WARN，并把最终状态改回 `connecting`、重连计数 +1 |

一句话概括：**node 目前只有“故障告警片段”，没有“客户端生命周期叙事”；而且其中一部分告警本身是误报。**

## 2. 审计范围与方法

- 范围：`node/*.go` 中所有非测试代码的 `slog` 调用；`stream` 包中与 Node 流直接相关的日志（Node 构造流时没有注入自己的 logger，这部分日志会实际出现在客户端进程里）。
- 对照基线：`switcher` 已有的日志改造——`switcher/event.go`（稳定事件名）、`switcher/log.go`（模块级别、采样、`logField`）、`docs/logging_zh.md`（事件目录与级别语义）。
- 验证：用一个临时 Go 测试装配真实 `Session` + 测试 connector，捕获 JSON 日志，观察“连接成功 → Close”的完整输出；该测试已删除，不留在仓库。
- 本文只做审阅，没有修改生产代码。

## 3. 现状盘点

### 3.1 数量与级别

生产代码共 **30 处**日志调用（含 `session_attempt.go` 中以变量作为消息的一处）：

| 级别 | 数量 | 说明 |
|---|---:|---|
| Error | 1 | 只有 `Node.Serve` 的 panic 兜底 |
| Warn | 29 | 其余全部 |
| Info | 0 | 无任何成功/生命周期/审计日志 |
| Debug | 0 | 无任何单请求/单包诊断日志 |

字段覆盖情况（按 30 条调用点统计）：

| 字段 | 出现次数 | 说明 |
|---|---:|---|
| `event` | 0 | 没有稳定事件名，无法做告警/查询 |
| `module` | 0 | 无法区分 session/dispatcher/dialer/presence |
| `domain` | 9 | 其中 5 处是 dispatcher 内部；会话级日志 0 处 |
| `error` | 16 | 部分日志把 error 当唯一上下文 |
| `sid` | 3 | 仅 streamhub/dialer 少量路径 |
| `port` | 2 | 端口相关路径 |
| `suppressed` | 0 | 没有采样，也就没有“被抑制条数” |
| `duration`/`bytes`/`streams` | 0 | 断线/关闭无法回答“连了多久、跑了多少流量” |
| `reason` | 0 | 断线、失败、关闭都没有稳定原因枚举 |
| `ip` | 0 | 客户端日志无法定位到具体虚拟 IP |

### 3.2 逐条日志清单

按客户端可见的区域分组；问题标签中 P0 表示会造成误报/错误状态，P1 表示缺失关键信息或等级明显不当，P2 表示措辞/重复/低价值。

#### 会话与生命周期

| # | 位置 | 级别 | 消息 | 字段 | 问题 |
|---|---|---|---:|---|---|
| 1 | `node/session_conn.go:359` | Warn | `node disconnected, reconnecting...` | `error` | **P0** 正常 Close 也会触发；无原因、在线时长、代数；还会把状态改回 connecting |
| 2 | `node/session_attempt.go:114` | Warn | 变量：`connect failed` / `handshake failed` / `create node failed` | `error`、`retry_in` | **P1** 无事件名、无尝试序号、无域名；`retry_in` 在 JSON 中是纳秒 |
| 3 | `node/session_listener.go:62` | Warn | `register listener failed` | `port`、`error` | **P1** 重连后监听重放失败等于端口服务永久失效，却只是一条 Warn，无恢复/重试/状态暴露 |
| 4 | `node/node.go:357` | Error | `panic recovered in Node.Serve` | `panic`、`stack` | 级别正确；缺 domain/ip/epoch，多节点时无法归因 |

#### Dispatcher（入站帧）

| # | 位置 | 级别 | 消息 | 字段 | 问题 |
|---|---|---|---:|---|---|
| 5 | `node/dispatcher.go:108` | Warn | `dispatch buffer on stopped node` | `cmd`、`header`、`domain` | **P2** 关闭竞态下的正常丢帧，应 Debug；`header` 是格式化字符串 |
| 6 | `node/dispatcher.go:138` | Warn | `unexpected cmd` | `cmd`、`domain` | **P2** legacy 适配路径几乎不可达 |
| 7 | `node/dispatcher.go:149` | Warn | `frame cmd handler failed` | `cmd`、`error` | **P1** 缺 sid/目的地址；远端可控，未采样 |
| 8 | `node/dispatcher.go:156` | Warn | `unknown cmd` | `cmd`、`domain` | **P1** 远端可控，逐帧 Warn、无采样 |
| 9 | `node/dispatcher.go:170` | Warn | `unexpected data cmd` | `cmd`、`domain` | **P2** 几乎不可达 |
| 10 | `node/dispatcher.go:180` | Warn | `frame data handler failed` | `cmd`、`error` | **P1** 缺 sid/目的地址；未采样 |
| 11 | `node/dispatcher.go:186` | Warn | `unknown cmd` | `cmd`、`domain` | **P1** 与 #8 同名，无 lane 区分 |

#### 流表与流级事件

| # | 位置 | 级别 | 消息 | 字段 | 问题 |
|---|---|---|---:|---|---|
| 12 | `node/streamhub.go:89` | Warn | `release port failed` | `port`、`error` | **P1** 端口重复释放是资源不变量破坏，应 Error |
| 13 | `node/streamhub.go:190` | Warn | `push data: stream not found, possibly closed` | `sid` | **P1** 晚到包/已清理流是正常竞态，应 Debug + 采样 |
| 14 | `node/streamhub.go:202` | Warn | `push data ack: stream not found, possibly closed` | `sid` | **P1** 同上 |

#### Dial

| # | 位置 | 级别 | 消息 | 字段 | 问题 |
|---|---|---|---:|---|---|
| 15 | `node/dialer.go:128` | Warn | `dispatch ack-msg failed` | `error` | **P2** 内部错误，缺 port/cmd |
| 16 | `node/dialer.go:144` | Warn | `attach stream to node failed` | `error` | **P1** 缺 sid/远端地址，无法定位哪条 Dial |
| 17 | `node/dialer.go:147` | Warn | `dispatch ack-err failed` | `error` | **P2** 与 #15 措辞相近，含义不清 |
| 18 | `node/dialer.go:161` | Warn | `late open-stream ack discarded` | `sid` | **P1** Dial 超时后的正常竞态，应 Debug |
| 19 | `node/dialer.go:164` | Warn | `dispatch ack failed` | `error` | **P2** 与 #15/#17 同族，缺上下文 |

#### Listen / Ping

| # | 位置 | 级别 | 消息 | 字段 | 问题 |
|---|---|---|---:|---|---|
| 20 | `node/listenhub.go:108` | Warn | `build ack-msg failed` | `error` | **P2** 合法地址下几乎不可达 |
| 21 | `node/listenhub.go:112` | Warn | `write ack-msg failed` | `error` | **P2** 缺 dst/cmd；通常随后就会断线，存在重复告警 |
| 22 | `node/pinger.go:56` | Warn | `ignore ping request` | `srcip` | **P2** 这是配置行为，不应逐请求 Warn；公开 API 下几乎不可达 |
| 23 | `node/pinger.go:74` | Warn | `write ping response failed` | `error` | **P2** 缺 dst；通常与断线日志重复 |

#### Presence

| # | 位置 | 级别 | 消息 | 字段 | 问题 |
|---|---|---|---:|---|---|
| 24 | `node/watcher.go:119` | Warn | `presence event gap detected, resync` | `domain`、`version` | **P1** 缺 from/to version、重试次数；与 #26 完全同名 |
| 25 | `node/watcher.go:141` | Warn | `presence resync failed` | `domain`、`error` | **P2** 缺尝试次数/代数 |
| 26 | `node/session_presence.go:112` | Warn | `presence event gap detected, resync` | `domain`、`version` | **P1** 与 #24 重复，且两层各自处理一次 gap |
| 27 | `node/session_presence.go:135` | Warn | `presence resync failed` | `domain`、`error` | **P2** 与 #25 重复 |
| 28 | `node/session_presence.go:174` | Warn | `presence resubscribe failed` | `domains`、`error` | **P1** 重连后订阅失败是关键降级，缺代数/尝试次数；`domains` 数组可能很长 |

#### Heartbeat

| # | 位置 | 级别 | 消息 | 字段 | 问题 |
|---|---|---|---:|---|---|
| 29 | `node/heartbeat.go:53` | Warn | `aliveChecker is nil` | 无 | **P2** 公开 API 下不可达；若发生应 Error，并停止节点而不是静默退出心跳 |
| 30 | `node/heartbeat.go:61` | Warn | `check alive failed` | `error` | **P1** 缺 RTT/interval/reason；随后节点被关闭，信息不足以排查 |

### 3.3 与 switcher 的差距

switcher 已经有一整套面向消费者的日志约定：稳定 `event`、`module`、按模块级别、热路径采样、`suppressed`、`logField` 截断、事件目录文档。node 侧这些**全部没有**：

- 没有 `event`：消息一改，告警/查询就断；
- 没有 `module`：presence 的两层日志甚至无法区分；
- 没有身份字段：多 Session/多 Node 进程里日志无法归属；
- 没有采样：远端可控路径可以按包刷日志；
- 没有 `logField`：远端可控的 `domain` 直接进日志；
- 没有文档：`docs/logging_zh.md` 只描述 switcher，node 的日志事件/级别没有任何契约。

## 4. 清晰性评估

### 4.1 客户端实际看到的记录

用临时探针跑“连接成功 → `Session.Close()`”，JSON handler 捕获到的全部输出只有：

```json
{"time":"...","level":"WARN","msg":"node disconnected, reconnecting...","error":"io: read/write on closed pipe"}
```

这条记录：

- 没有 `domain`、`ip`、`session`、`epoch`，不知道是哪个客户端；
- 没有 `event`，无法稳定查询；
- 消息说“reconnecting”，但实际是主动关闭（见 §9.1）；
- 成功连接、成功关闭的过程完全没有记录。

### 4.2 消息层面的问题

| 问题 | 例子 | 影响 |
|---|---|---|
| 同一含义多种写法 | `dispatch ack-msg failed` / `dispatch ack-err failed` / `dispatch ack failed` | 值班人员无法判断三条是否同一件事 |
| 重复消息 | `unknown cmd`（cmd/data 两条 lane）；`presence event gap...`（watcher/session 两处） | 同一事件出现两次，且没有 module 可区分 |
| 实现术语 | `dispatch buffer on stopped node`、`frame cmd handler failed`、`aliveChecker is nil` | 客户端用户不知道“buffer”“frame”“aliveChecker”对应什么业务动作 |
| 句子不完整/带省略号 | `node disconnected, reconnecting...` | 不适合作为稳定日志；无法机器解析 |
| 把“做了什么”当“发生了什么” | `attach stream to node failed`、`push data: stream not found` | 缺少用户可见结果（哪条 Dial 失败、哪个远端、是否重试） |
| 字段类型不一致 | node 里 `error` 多为 error 对象，`stream/ack.go:163` 用 `err.Error()` 字符串；`retry_in` 是 duration | JSON 消费方需要兼容多种类型 |

### 4.3 上下文缺失

- 会话级日志（#1、#2、#28）没有 `domain`。一个进程跑多个 `Session` 时，日志无法区分是哪一个客户端。
- 失败重试日志没有 `attempt` 序号、没有“第几次重连”、没有当前退避值（只有下一次的 `retry_in`），无法判断故障持续了多久。
- 断线日志没有在线时长、收发字节、流数量、监听器数量、连接代数（epoch）。
- 流级日志没有方向、远端域名、关闭原因；`stream` 包的日志甚至没有节点身份。
- `presence` 日志只有 `version`，没有 `from_version`/`to_version`，无法判断缺口大小。
- 端口池耗尽只增加 `FailureStats.PortExhausted` 并触发 `Trace`，**没有任何日志**；客户端不设置 Trace、不轮询 Inspect 就完全无感。

### 4.4 谁该打日志：客户端视角的职责边界

node 是客户端库，很多错误会同步返回给调用方（`Dial`、`Listen`、`Watch`、`PingDomain`）。这类错误的日志策略应与后台事件区分：

- **调用方同步拿到的错误**：库不必用 Warn 重复刷屏，但应有 Debug 记录，便于调用方未处理时排查；
- **库自己在后台处理的事件**（重连、心跳、presence resync、监听重放）：必须打日志，因为调用方看不到；
- **生命周期迁移**（online/offline/closed）：应打 Info，因为这是审计与排障的主干；
- **逐流/逐包事件**：默认 Debug 或 `Trace`，避免日志量随流量线性增长。

当前实现正好相反：后台的 `unknown sid`、`ignore ping` 用 Warn；调用方可见的 Dial 失败没有日志；生命周期完全空白。

## 5. 关键事件与信息遗漏

### 5.1 客户端操作与当前可见性

| 客户端操作/事件 | 当前日志 | 应有信息 | 影响 |
|---|---|---|---|
| `Session.Serve` 启动/进入 idle | 无 | `session_started`：domain、connect_timeout、退避参数 | 无法确认进程是否进入连接流程 |
| 首次连接 / 每次重连尝试 | 仅失败时一条 Warn | `session_connecting`/`connect_failed`：attempt、阶段、原因、耗时、retry_in | 故障期间只能看到“失败”，看不到尝试次数和阶段 |
| 握手成功、拿到虚拟 IP | 无 | `session_online`/`handshake_ok`：domain、ip、attempt、elapsed、epoch | 无法确认“到底连上了没有、分配到什么 IP” |
| 重连成功 | 无 | `session_online`，带 reconnects、上一次错误 | 故障恢复没有闭环，值班无法确认恢复 |
| 断线 | 有，但固定 Warn、信息很少 | `session_offline`：reason、duration、bytes、streams、listeners、epoch | 无法区分主动关闭/网络错误/心跳失败/读超时 |
| `Session.Close` | 无（且常伴随误报，见 §9.1） | `session_closed`：原因、reconnects、uptime | 正常退出不可审计 |
| 直接使用 `Node.Serve` | 无启动/停止日志 | `node_started`/`node_stopped`：domain、ip、reason、uptime、bytes、streams | `go n.Serve()`（示例的写法）出错时完全静默 |
| `Node.Dial` 成功 | 无 | `dial_opened`（Debug）：sid、远端 domain/ip/port、本地 port、window | 无法把应用层连接与日志对应 |
| `Node.Dial` 失败 | 无（只有返回值/计数器） | `dial_failed`（Debug/Warn）：阶段、目标、timeout、error | 调用方忽略错误时无任何痕迹 |
| `Node.Listen` / 重连重放 | 仅失败时一条 Warn | `listener_registered`/`listener_lost`：port、addr、是否 replay | 重连后端口“静默死亡”难以发现 |
| 流打开/关闭 | 仅 `Trace`（默认 nil） | `stream_opened`/`stream_closed`（Debug）：sid、方向、原因、字节 | 默认配置下没有流级排障能力 |
| `Watch`/`Unwatch` 成功 | 无 | `presence_subscribed`：op、数量、域名 | 无法确认订阅是否生效 |
| presence 缺口/重同步 | 仅 Warn，且可能重复 | `presence_gap`/`presence_resync`：from/to、结果、耗时 | 无法判断自愈是否成功 |
| `PingDomain` | 无 | Debug：目标、RTT、错误 | 只能靠调用方自己记录 |
| 端口池耗尽 | 无日志 | `port_exhausted`：pool、capacity、in_use | 客户端容量问题无告警 |
| 流接收缓冲溢出 | `stream` 包有 Error，但走默认 logger | `stream_overflow`：node 身份、sid、buffered/limit | 关键错误可能进错日志器/没有 domain |
| panic | 有 Error，但无身份 | `panic_recovered`：domain、ip、epoch、panic、stack | 多节点进程无法定位 |

### 5.2 为什么“有 Trace/Inspect”仍不够

`Trace` 和 `Inspect` 是很好的补充，但不能替代默认日志：

- `Trace` 字段默认全为 nil，客户端不显式设置就看不到流开闭、心跳失败、端口耗尽；
- `Inspect.Failures` 是拉取式累计值，没有时间、没有原因、没有连接代数；客户端不轮询就没有；
- `OnStateChange` 只覆盖状态迁移，不含失败阶段、监听重放、presence 细节，而且需要每个应用自己接；
- `GetLastErr` 只有一个字符串，下一次状态变化就被清空。

因此，**客户端默认的、始终在线的可观测通道仍然只有日志**；当前这个通道几乎是空的。

## 6. 日志等级评估

### 6.1 建议的 node 级别语义

| 级别 | 适用 | 例子 |
|---|---|---|
| Error | 不变量破坏、资源泄漏、能力永久丢失、需要人工介入 | `panic_recovered`、`port_release_failed`、`listener_lost`、`heartbeat_disabled` |
| Warn | 后台失败/降级/可自愈但已偏离正常，且需要行动或关注 | `connect_failed`、`handshake_failed`、`presence_resubscribe_failed`、`protocol_violation`（采样） |
| Info | 生命周期、审计、状态迁移，每次迁移一条 | `session_started/online/offline/closed`、`listener_registered` |
| Debug | 单请求、单包、单流诊断，默认关闭 | `dial_opened/failed`、`stream_opened/closed`、`late_ack`、`unknown_sid` |

### 6.2 当前问题

1. **29/30 是 Warn**：Warn 变成了“所有非正常路径的垃圾桶”，告警系统无法据此分级。
2. **0 Info**：默认 Info handler 下，成功运行零日志；无法审计“今天连了几次、断了多久、哪个端口在监听”。
3. **0 Debug**：逐包/逐流诊断只能靠改代码或开 Trace，无法临时排障。
4. **正常事件被 Warn**：
   - `push data/ack: stream not found` 是 detach 清理后的正常晚到包；
   - `late open-stream ack discarded` 是 Dial 超时后的正常竞态；
   - `dispatch buffer on stopped node` 是关闭过程的正常丢帧；
   - `ignore ping request` 是配置行为。
5. **严重事件只到 Warn**：
   - `register listener failed` 意味着该端口在本次连接内不再可用，属于能力丢失；
   - `release port failed` 是端口泄漏/重复释放，属于不变量破坏；
   - `aliveChecker is nil` 会让心跳探活直接退出，节点之后可能永远不因失活被关闭；
   - 端口池耗尽没有日志。
6. **Warn 无采样**：网络故障时每次重连尝试一条 Warn（1s→30s 退避），长时间故障会持续刷；`unknown cmd`/`unknown sid` 可被对端按包触发。

### 6.3 具体调级建议

| 位置 | 现在 | 建议 | 理由 |
|---|---|---|---|
| `session_conn.go:359` 断线重连 | Warn | Info（正常关闭不记）/ Warn（异常）+ `reason` | 依据原因分级，见 §9.1 |
| `session_attempt.go:114` 连接失败 | Warn | Warn + `attempt`/`reason`/`suppressed` | 后台失败应保留，但要可聚合 |
| `session_listener.go:62` 监听重放失败 | Warn | **Error**（或 Warn + 明确降级状态） | 端口服务永久失效 |
| `streamhub.go:89` 端口释放失败 | Warn | **Error** | 不变量/资源破坏 |
| `streamhub.go:190/202` 未知 SID | Warn | **Debug** + 内部计数/采样 | 正常晚到包 |
| `dialer.go:161` 迟到 ack | Warn | **Debug** | 正常超时竞态 |
| `dispatcher.go:108` 停止节点 dispatch | Warn | **Debug** | 关闭竞态 |
| `dispatcher.go:156/186` 未知命令 | Warn | Warn（采样）或 Debug + 计数 | 可能是版本不匹配，但可被远端刷 |
| `dispatcher.go:149/180` handler 失败 | Warn | Warn（采样） | 需要关注，但不能逐帧 |
| `pinger.go:56` ignore ping | Warn | **Debug** | 配置行为 |
| `heartbeat.go:53` checker nil | Warn | **Error**，并停止节点 | 探活被静默禁用 |
| `heartbeat.go:61` 探活失败 | Warn | Warn + RTT/interval/reason | 接近正确，补上下文 |
| `presence gap` | Warn | Warn（每个 gap 一条，合并两层）+ `from/to` | 异常但可自愈 |
| `presence resync failed` | Warn | Warn（带 attempt），连续失败可升级 | 自愈失败 |
| `presence resubscribe failed` | Warn | Warn/Error（带 epoch/attempt） | 重连后订阅失效 |
| `panic recovered` | Error | Error（补身份） | 正确 |
| 端口耗尽 | 无 | Error（或 Warn + 指标） | 资源耗尽 |
| `Dial/Watch/Ping` 同步失败 | 无 | Debug | 调用方已有 error，避免重复 Warn |
| 流开闭 | 无 | Debug（或继续 Trace） | 高频，默认关闭 |

## 7. 采样、噪音与安全

### 7.1 可被对端放大的日志

以下路径由入站帧直接驱动，当前**每条都打 Warn、不采样**：

- `dispatcher.go:156/186` `unknown cmd`：对端可逐帧发送未知命令；
- `dispatcher.go:149/180` `frame * handler failed`：对端可构造触发 handler 错误的帧；
- `streamhub.go:190/202` `stream not found`：对端可对已关闭 SID 持续推送；
- `pinger.go:56` `ignore ping request`：对端可逐包 ping。

客户端日志通常落在本地磁盘/采集 agent，这条路径可以造成日志膨胀、采集费用上涨，甚至磁盘占满。这不是理论问题：自定义节点或扫描器只要持续发包即可触发。

建议：

- 对上述事件使用 per-node（或 per-cmd/per-sid）的 `logGate`，首次必出，之后 1s/1min 一条；
- 输出 `suppressed` 计数；
- 或者统一降为 Debug，并在 `Inspect.Failures` 增加对应计数器（如 `ProtocolDrops`），让客户端按需拉取；
- 生命周期/Error 不采样。

### 7.2 字段安全

- `watcher.go:119/141`、`session_presence.go:112/135/174` 把 `domain`/`domains` 原样写入日志。presence 域名来自网络/其他客户端，属于客户端可控字符串；换行/控制字符可能破坏文本日志行，或让下游解析器出错。
- switcher 已有 `logField`（替换控制字符、截断 64B），node 没有对应实现。
- `error` 目前基本是本地 error 对象，风险较小；但未来若把对端 `ack.Error` 写入日志，同样需要截断。
- `header` 字段是 `wire.Frame.String()`，只包含头部信息（class/cmd/src/dst/size），不包含 payload，安全；但它是一个格式化字符串，不利于结构化查询，建议拆成 `cmd`/`src`/`dst`/`size`。
- 没有发现日志写入 payload/password/PSK 的路径，这一点是好的；新增日志时应继续保持。

### 7.3 单位与类型

- `session_attempt.go:114` 的 `retry_in` 是 `time.Duration`；slog 的 JSON handler 会输出纳秒整数。客户端如果按“秒”理解会差 9 个数量级。建议字段名直接写 `retry_in_ms`，或在文档中明确约定。
- `stream/ack.go:163` 使用 `err.Error()`，与其他地方的 error 对象不一致；建议统一 error 对象，由 handler 决定序列化。

## 8. 日志器接线与可运维性

### 8.1 stream 日志绕过 Node/Session 的 logger

`Node.SetLogger` 的注释说“各组件经 host 指针惰性读取，调用后即对全组件生效”（`node/node.go:184`），但：

- `stream.newStream` 在构造时把 `logger` 初始化为 `slog.Default()`（`stream/stream.go:147`）；
- Node 在 `dialer.go:135`、`listenhub.go:143` 构造流后**没有调用** `stream.SetLogger`；
- 因此 `stream/handler.go:33/44/48/62`、`stream/ack.go:163` 的日志不会走 `Session.SetLogger` 传入的 logger，而是走全局默认 logger（或 stderr）。
- 结果：客户端配置了 JSON logger、日志采集、脱敏/采样，但 `recv buffer overflow` 这种 Error 级流级异常仍可能落在默认输出里，且没有 domain/sid 归属。

建议：在流 attach 时注入 `host.logger.With("module", "stream", "sid", ...)`；或者把 logger 作为构造参数传入，避免“先默认、后替换”的窗口。补一个捕获 logger 的测试，验证流级 Warn/Error 进入配置的 logger。

### 8.2 缺少基字段与模块划分

即使客户端调用 `SetLogger`，node 也不会给记录加：

- `domain`、`ip`、`network`（连接身份）；
- `epoch`/`session_id`（第几代连接，重连后区分）；
- `module`（session/node/dispatcher/dialer/presence/heartbeat/stream）。

多 Session 进程里，运维只能靠消息文本猜。建议在 `configureNode` 时构造带基字段的 logger：

```go
base := s.conn.logger.With(
    "module", "session",
    "domain", cfg.Domain,
)
// node 子 logger: base.With("module", "node", "ip", ip, "epoch", epoch)
// 组件子 logger: nodeLogger.With("module", "dialer") 等
```

注意 `SetLogger` 的语义需要重新定义：是“替换用户 logger”还是“在用户 logger 上加字段”。建议保留用户 logger 作为 base，由库追加字段。

### 8.3 级别可调性

node 没有 `LogConfig`/`SetLogLevel`。当前 0 Info/0 Debug 的部分原因可能是“不想刷屏”，但没有给用户打开诊断的开关。至少应文档化：

```go
lv := new(slog.LevelVar)
lv.Set(slog.LevelDebug)
logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lv}))
sess.SetLogger(logger)
```

如果后续引入 Debug 级逐流日志，建议同时提供按模块的 `SetLogLevel`（可参考 switcher 的 `levelHandler`），避免只能全开/全关。

### 8.4 文档契约缺失

`docs/logging_zh.md` 只写“switcher 日志与事件目录”，node 没有对应章节。客户端无法知道：

- 有哪些事件、什么级别、哪些字段；
- 连接成功的日志长什么样；
- 如何只开 Debug；
- `retry_in`/`duration` 的单位；
- stream 日志是否受 `SetLogger` 控制。

建议为 node 增加一节（或独立 `node_logging_zh.md`），至少列出事件目录、级别语义、采样规则、基字段和示例查询。这也应与 `node_review_map_zh.md` 的“日志”章节互相引用。

## 9. 审阅中发现的行为问题（与日志直接相关）

### 9.1 正常关闭被记录为“断线重连”（P0）

**实测**：用测试 connector 建立真实 Session，`WaitReady` 后调用 `Session.Close()`，等待 `Serve` 返回，连续 5 次结果一致：

```text
state after close: connecting
reconnects: 1
{"level":"WARN","msg":"node disconnected, reconnecting...","error":"io: read/write on closed pipe"}
```

**代码路径**：

1. `Session.Close` → `connManager.close`：`cancel`、`close(done)`、`node.Close()`，然后 `setState(SessionClosed)`（`node/session_conn.go:363-375`）。
2. `node.Close` 关闭 link，`node.Serve` 返回；`connManager.serveNode` 从 `node.Serve()` 恢复（`node/session_conn.go:349`）。
3. `serveNode` **没有检查 `m.stopped()`**，无条件执行：
   - `m.reconnects.Add(1)`（正常关闭也计数）；
   - `m.setState(SessionConnecting, serveErr)`（把 Closed 覆盖回 Connecting）；
   - `m.logger.Warn("node disconnected, reconnecting...", "error", serveErr)`。
4. 循环下一轮 `connAttempt.run` 才发现 Session 已停止并退出；但状态/计数/日志已经被污染。

**影响**：

- 每次正常关闭都会产生一条误导性的 WARN，值班/告警会误判为异常断线；
- `GetState()` 在 Close 之后可能返回 `connecting`，违反 `SessionClosed` 的“永久关闭”语义；
- `GetReconnectCount()` 正常关闭也 +1，指标失真；
- 重连日志无法区分“主动关闭”和“网络断线”，后续无法做准确的重连率统计。

**修复建议**：

- `serveNode` 在 `node.Serve()` 返回后先判断 `m.stopped()`：若已停止，清理 node/ready 后直接返回，不增加计数、不迁移状态、不打重连日志；
- `close()` 的终态设置与 `serveNode` 的清理用同一临界区/顺序保证，避免 Closed 被覆盖；可将“是否已停止”作为 `setState` 的前置条件；
- 增加“关闭原因”字段：`session_closed`/`server_shutdown`/`network_error`/`heartbeat_failed`/`read_timeout`，按原因选择 Info/Warn；
- 补测试：`TestSessionCloseWhileOnline` 断言最终 `SessionClosed`、`GetReconnectCount()==0`、日志中没有 `reconnecting`；现有 `TestSessionCloseWithActiveNode` 只断言 `GetNode()==nil`，没覆盖这些。

### 9.2 presence gap 被两层重复处理（P1）

在 `Session` 场景下，Node 的 `Watcher` 和 Session 的 `presenceState` 各自维护一份 `PresenceView`，两层都会检测 version gap：

1. `watcher.handleNotifyFrame` 发现 gap（`node/watcher.go:117-121`）：打 Warn、异步 `w.resync`，然后 **直接 return**，不调用 handler；
2. Session 的 `presenceState.dispatch` 收不到这个事件，它的 view 仍停在旧版本；
3. 下一个事件到达时，Session 层再次发现 gap（`node/session_presence.go:111-114`）：再打一条同名 Warn、再发起一次 resync；
4. 在这之前，Session 的本地视图可能一直是旧的，而 Node 的视图已经通过 resync 更新——两层状态不一致。

**影响**：

- 一次真实 gap 产生两条 WARN、两次 Watch RPC；
- 两条日志完全同名，没有 `module` 区分；
- Session 的 `GetPresence` 可能晚于 Node 的 `GetPresence` 恢复；
- 排查时无法判断是哪一层在重同步。

**修复建议**：

- 明确 gap 处理的唯一 owner：要么 Node watcher 只做版本维护并把 gap 事件透传给 Session，由 Session 统一决策；要么 Session 不再独立检测，直接使用 Node 的 view；
- 日志加 `module` 和 `from_version`/`to_version`/`attempt`；
- 补集成测试：Session + fake switcher 注入一次 gap，断言只发生一次 resync、一条 Warn、Session view 最终一致。

### 9.3 监听重放失败被静默降级（P1）

`listenerSet.attachAll`（`node/session_listener.go:58-67`）在重连后对每个监听意图重新 `node.Listen(port)`；失败时只打一条 Warn 然后 `continue`：

- 监听意图仍留在 map 中，但当前 Node 上没有对应的 `Listener`/bridge；
- 该端口在本次连接生命周期内**不会再工作**，直到下一次重连；
- 没有状态暴露、没有重试、没有 Error 级别；
- `docs/test-assessment-zh.md` 已把该路径列为 P1（“监听器会死，无断言”）。

从客户端视角，这是“服务静默下线”，比很多 Warn 严重。建议 Error 级别 + `listener_lost` 事件 + port/addr/error，并在 Session 观测中暴露“降级的监听端口”；如果产品语义允许，做一次有限重试或把 Session 置为 degraded。

### 9.4 流级异常走默认 logger（P1）

见 §8.1。`recv buffer overflow, closing stream` 是流级 Error，但：

- 不经过 `Session.SetLogger`；
- 没有 domain/node 身份；
- 客户端日志采集可能完全收不到。

这会导致最需要排障的协议异常反而缺失上下文。

### 9.5 不可达/低价值日志（P2）

以下路径在当前公开 API 下几乎/完全不可达，保留它们会误导维护者以为“已有覆盖”：

- `session_attempt.go` 的 `create node failed`：`newNodeWithLink` 只会在端口范围非法时失败，而调用方固定传 `1000, 0xFFFF`；
- `dispatcher.go:138/170` 的 `unexpected cmd`：只在 `frameToBuffer` 编码失败时触发，合法 frame 不会；
- `heartbeat.go:53` 的 `aliveChecker is nil`：`newHeartbeat` 总是注入 `node.probeSwitcher`，且没有公开 setter；
- `pinger.go:56` 的 `ignore ping request`：Node 没有暴露 Pinger 的公开访问路径，`ignorePing` 默认 false。

建议删除、改为 `panic`/Error，或补上真正可达的调用路径与测试；不要让“日志覆盖率”被死代码撑起来。

## 10. 建议的 node 事件目录（草案）

名称可调整，关键是**稳定、可查询、字段完整**。级别按 §6.1。

| event | 级别 | module | 触发 | 关键字段 | 采样 |
|---|---|---|---|---|---|
| `session_started` | Info | session | Serve 首次启动/首次触发连接 | `domain`、`connect_timeout`、`backoff_initial`、`backoff_max` | 否 |
| `session_connecting` | Debug | session | 每次连接尝试开始 | `attempt`、`reason`（initial/reconnect） | 否 |
| `session_online` | Info | session | 握手成功、Node 安装完成 | `domain`、`ip`、`network`、`attempt`、`elapsed`、`reconnects`、`epoch` | 否 |
| `session_offline` | Info/Warn | session | 真实断线（非主动关闭） | `domain`、`ip`、`reason`、`duration`、`bytes_in`、`bytes_out`、`streams`、`listeners`、`epoch` | 否 |
| `session_closed` | Info | session | `Session.Close` 完成 | `reason`、`reconnects`、`uptime` | 否 |
| `connect_failed` | Warn | session | 连接/握手/建 Node 失败 | `attempt`、`stage`、`reason`、`retry_in_ms`、`elapsed`、`domain`、`error` | 每 attempt 一条，可加 suppressed |
| `handshake_failed` | Warn | session | 握手失败（可并入 connect_failed） | `reason`（rejected/version/replay/io）、`domain` | 是 |
| `node_started` | Info | node | `Node.Serve` 开始 | `domain`、`ip`、`network` | 否 |
| `node_stopped` | Info/Warn | node | `Node.Serve` 退出 | `domain`、`ip`、`reason`、`uptime`、`bytes_in`、`bytes_out`、`streams`、`listeners` | 否 |
| `listener_registered` | Info | listen | Listen/重连重放成功 | `port`、`addr`、`replay` | 否 |
| `listener_lost` | Error | listen | 重连重放失败 | `port`、`addr`、`error`、`retryable` | 否 |
| `dial_opened` | Debug | dialer | Dial 成功 | `sid`、`remote_domain`、`remote_ip`、`remote_port`、`local_port`、`window` | 否 |
| `dial_failed` | Debug | dialer | Dial 失败 | `stage`、`target`、`timeout`、`error` | 否 |
| `stream_opened` | Debug | streamhub | 流 attach | `sid`、`direction`、`remote_domain`、`remote_addr` | 否 |
| `stream_closed` | Debug | streamhub | 流 detach/清理 | `sid`、`reason`、`duration`、`bytes_read`、`bytes_written` | 否 |
| `presence_subscribed` | Info/Debug | presence | Watch/Unwatch 成功 | `op`、`count`、`domains`（截断） | 否 |
| `presence_gap` | Warn | presence | version 跳变 | `domain`、`from_version`、`to_version`、`module`、`suppressed` | 是 |
| `presence_resync` | Info/Warn | presence | gap 重同步结束 | `domain`、`result`、`attempt`、`duration` | 否 |
| `heartbeat_failed` | Warn | heartbeat | 探活失败 | `rtt`、`interval`、`error` | 否 |
| `port_exhausted` | Error | dialer/pinger | 端口池耗尽 | `pool`、`capacity`、`in_use` | 否 |
| `protocol_violation` | Warn | dispatcher/streamhub | 未知命令/未知 SID/handler 错误 | `cmd`、`sid`、`src`、`dst`、`reason`、`suppressed` | 是 |
| `stream_overflow` | Error | stream | 接收缓冲溢出 | `sid`、`domain`、`buffered`、`limit` | 否 |
| `panic_recovered` | Error | node | Serve panic | `domain`、`ip`、`epoch`、`panic`、`stack` | 否 |

补充原则：

- `stream_opened/closed` 可能很高频，默认 Debug；需要审计的客户端可以开 Debug 或用 `Trace`，但要在文档中说明二选一。
- `session_online/offline` 是审计主干，必须默认 Info；这也是“客户端视角”最重要的两条。
- `connect_failed` 在长时间断网时可能每退避周期一条；保留 Warn，但加 `attempt`、`retry_in`、`suppressed`，并允许通过级别关闭。
- 所有事件名一旦发布就视为稳定契约；消息文本可以改，`event` 不改。

## 11. 落地顺序建议

### P0（先让日志不再说谎）

1. 修复 §9.1：`serveNode` 在 `node.Serve()` 返回后检查 `stopped()`；正常关闭不记 reconnect、不改状态、不增计数；
2. 增加 `session_closed` / `node_stopped` 两条 Info（至少对主动关闭有记录）；
3. 给 `Node.Serve` / `Session.Serve` 补启动与停止日志，覆盖直接使用 Node 的客户端；
4. 补测试：正常关闭的日志/状态/计数断言。

### P1（让日志能回答“连上了吗、为什么断、恢复了吗”）

5. 引入 `node/event.go`（稳定 Event 常量）和统一的日志辅助函数（基字段：module/domain/ip/epoch）；
6. 加 `session_started/connecting/online/offline/closed`、`connect_failed`（attempt/stage/reason/retry_in_ms）；
7. 断线原因分类：`session_closed`/`server_shutdown`/`network_error`/`heartbeat_failed`/`read_timeout`/`write_failed`，参考 switcher 的 `classifyCloseReason`；
8. `listener_lost` Error + 监听状态暴露；`port_exhausted` 日志；
9. 流 logger 注入，补 `stream` 级日志的 domain/sid；
10. presence gap 单 owner、单日志、from/to/attempt；
11. 对 `unknown cmd`/`unknown sid`/handler 失败加采样与 `suppressed`。

### P2（可运维性与细节）

12. `logField` 截断/控制字符处理；`retry_in_ms`/duration 单位统一；
13. 删除不可达日志或改为 Error/panic；
14. 文档：node 日志事件目录、级别语义、采样规则、JSON 示例、如何开 Debug；
15. 测试：用 JSON capture handler 断言 `event`/`level`/关键字段，而不是断言消息文本；跑 `go test -race ./node/`。

## 12. 对三个问题的直接回答

### 12.1 日志是否清晰？

**不够清晰。** 原因不是英文消息写得不好，而是：

- 没有稳定 `event` 和 `module`，无法查询/告警/区分组件；
- 会话级日志没有 domain/ip/epoch，无法归属到具体客户端/连接代；
- 消息是实现视角（dispatch/attach/ack），不是客户端视角（连上了吗、哪条 Dial、为什么断、恢复了吗）；
- 同一含义多种措辞、同名消息来自两层，增加误读；
- 字段类型/单位不统一，JSON 消费方需要额外适配。

### 12.2 关键事件和重要信息是否有遗漏？

**有，而且遗漏的是主干事件。** 最关键的缺口：

1. 连接成功 / 重连成功（`session_online`）；
2. 断线原因与在线时长（`session_offline` 的 reason/duration/bytes/streams）；
3. 主动关闭（`session_closed`）；
4. 重连失败的尝试次数/阶段/退避（现在只有一条笼统 Warn）；
5. 监听重放成功/失败及端口降级（失败只有 Warn，端口静默死亡）；
6. Dial 成功/失败（只有返回值和计数器）；
7. 端口池耗尽（只有计数器，无日志）；
8. 流级异常（overflow 走默认 logger，无 node 身份）；
9. presence 重同步是否成功（只有失败 Warn，没有成功闭环）。

### 12.3 日志等级是否合理？

**不合理。** 29/30 Warn、0 Info、0 Debug 的比例说明：

- Warn 被当成“所有非正常路径”的默认级别，告警无法分级；
- 正常竞态（未知 SID、迟到 ack、停止节点 dispatch、ignore ping）被误报为 Warn；
- 能力丢失/不变量破坏（监听重放失败、端口释放失败、心跳 checker nil）却只到 Warn，Error 只有 panic；
- 默认 Info 级别下成功运行完全没有日志，审计与恢复确认缺失；
- 没有 Debug 级别，临时排障只能改代码或开 Trace。

## 13. 总评

node 的日志目前是**“按组件顺手打点”**的结果：每个错误分支加一条 Warn，缺少统一的事件、字段、级别和生命周期设计。它能在某些故障时提供线索，但无法支撑客户端用户最关心的四个问题：

1. 我的节点连上了吗？连到哪个域名/IP？
2. 刚才断了吗？为什么断？断了多久？
3. 自动重连成功了吗？现在是第几代连接？
4. 我的监听、订阅、流还在工作吗？

建议按“**事件目录 + 生命周期 Info + 后台失败 Warn + 逐流 Debug + 采样/截断 + 文档契约**”重建，而不是继续在现有 Warn 列表上追加。优先修复 §9.1 的误报，再补 `session_online/offline/closed` 与 `connect_failed`，这两步就能显著改善客户端排障体验。
