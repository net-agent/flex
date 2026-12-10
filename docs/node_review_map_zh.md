# node 包审阅地图（Review Map）

> 面向贡献者的内部结构手册：**先读什么、状态归谁、锁怎么排、改一处还要看哪里**。
> 公开 API 用法见 [开发者手册](manual_zh.md)；协议与安全边界见 [安全契约](security_contract_zh.md)；
> 分层总览见 [架构文档](architecture_zh.md)。
>
> 本文与 `node/doc.go` 的包注释保持同步；新增/删除生产文件时请同步更新第 3、4 节和
> `scripts/check-docs.sh` 的覆盖检查。

## 1. 60 秒概览

```text
link.Link（一条物理连接：握手/加密/公平写）
   │
   ├── Node                    一条连接的运行时：读循环、帧路由、流表、控制面
   │     ├── Dispatcher        入站帧分 lane（control/data），决定谁释放 frame
   │     ├── StreamHub         SID 表、detach 滞留、关闭历史
   │     ├── Dialer           出站流（OpenStream）
   │     ├── ListenHub        入站流 + listener backlog
   │     ├── Pinger           控制面 RTT 探活
   │     └── Watcher          单连接内的 presence 订阅客户端
   │
   └── Session                 可替换 Node 的断线重连层
         ├── connManager      连接/握手/退避/Node 安装与关闭/冷启动门控
         ├── listenerSet      跨重连存活的端口监听意图
         └── presenceState    跨重连存活的 presence 订阅意图 + 本地视图
```

**一句话记忆**：`Node` 管"这一条连接上的东西"，`Session` 管"连接换了之后还要保留的东西"。

## 2. 建议阅读顺序

| 顺序 | 文件 | 带着什么问题读 |
|---|---|---|
| 1 | `node/node.go` | `Serve`/`Close` 的生命周期？`SendFrame` 如何区分本地/远端？ |
| 2 | `node/dispatcher.go` | 哪些命令走 cmd lane、哪些走 data lane？frame 由谁释放？ |
| 3 | `node/streamhub.go` | SID 何时 attach/detach？滞留期与关闭历史怎么工作？ |
| 4 | `node/dialer.go` + `node/listenhub.go` | 一条流出/入站分别经过哪些步骤？端口谁分配、谁释放？ |
| 5 | `node/controlcall.go` | dial/ping/watch 共用的请求/应答骨架与失败阶段 |
| 6 | `node/pinger.go` + `node/watcher.go` | 控制面两个 RPC 的请求与应答处理 |
| 7 | `node/presence_view.go` | 版本单调、缺口检测、权威重置的语义 |
| 8 | `node/observe.go` | `Inspect`/`Trace`/失败计数器的数据来源 |
| 9 | `node/session.go` → `session_conn.go` → `session_attempt.go` → `session_call.go` → `session_listener.go` → `session_presence.go` | 重连时哪些状态保留、哪些重建；`DialContext` 如何在断线时等下一代 |

## 3. Node 组件地图

| 组件 | 文件 | 职责 | 从 Node 需要什么 | goroutine |
|---|---|---|---|---|
| `Node` | `node.go` | 身份（domain/ip）、帧路由、生命周期、门面、`probeSwitcher` | — | `Serve` 的读循环 |
| `Dispatcher` | `dispatcher.go` | 入站帧分 lane、内置 handler 表、旧注册 API 兼容 | `logger`、`domain`、各组件 handler | `processCmdChan`、`processDataChan` |
| `StreamHub` | `streamhub.go` | SID 表、detach 滞留、关闭历史环形区、数据/关闭分发 | `logger`、`portm`、Trace 钩子 | 每个 detach 流一个 `time.AfterFunc` |
| `Dialer` | `dialer.go` | 出站流：地址解析、OpenStream、ack 后建流并 attach | `domain`、`ip`、`effectiveWindowSize`、`portm`、failure 计数器 | 无（调用方等待应答） |
| `ListenHub`/`Listener` | `listenhub.go` | 入站流：端口监听、backlog、窗口协商、ack | `logger`、`domain`、`ip`、窗口配置 | 无（Accept 由调用方驱动） |
| `Pinger` | `pinger.go` | RTT 请求/应答、inbound ping 回复 | `domain`、`portm`、failure 计数器 | 无 |
| `Watcher` | `watcher.go` | 单连接 presence 订阅、ack/notify、gap 自愈 | `domain`、`portm`、logger、failure 计数器 | gap 时一个 `resync` 协程（按域名去重） |
| `ControlCall` | `controlcall.go` | 端口分配 → pending → 发帧 → 等待 → 释放（或转移）端口 | `host.GetIP()`、`SendFrame`、Trace 端口耗尽钩子 | 无 |
| `Heartbeat` | `heartbeat.go`、`heartbeat_observe.go` | 写活动时间、探活 ticker、失败即关闭 | `logger`、failure 计数器、Trace 钩子 | `Serve` 内一个 ticker 协程 |
| 观测 | `observe.go` | `Snapshot`/`RatesSince`/`Trace`/失败计数器聚合 | 直接读各组件的统计字段 | 无 |
| 日志契约 | `event.go`、`log.go`、`internal/logging` | 稳定 `event` 名、`scope`/`module`/`component`、基字段、采样与字段截断 | `logger`、`link_id`/`epoch`、`GetDomain()` | 无 |
| 调度配置 | `scheduler.go` | `SchedulerConfig` 与 `link` 的桥接 | — | 无 |
| 握手入口 | `connect.go` | 在已建立连接上完成 v4 握手并构造 Node | `transportFor` | 无 |

> 组件仍持有 `host *Node` 并直接读取 `logger`/`ip`/`failures`/`streamHub`；`domain` 通过 `GetDomain()` 读取（RWMutex 保护，支持测试/运行期修改）。
> 这是包内有意保留的写法；如果将来需要把组件移到子包，先按调用点收敛成接口，不要直接搬目录。

## 4. Session 层地图

| 单元 | 文件 | 拥有 | 锁 | goroutine |
|---|---|---|---|---|
| `Session` | `session.go` | 仅两个指针：`conn`、`pres`；公开 API 门面与装配 | 无自有锁 | 无 |
| `connManager` | `session_conn.go` | 退避循环、当前 `node`、`nodeChanged`、`firstReady`、`trigger`/`done`、state/lastErr/reconnects、epoch、link 配置、`listenerSet` | `schedMu`、`mu` | `serve` 循环、每次重连的 `onOnline` |
| `connAttempt` | `session_attempt.go` | 一次连接尝试的临时资源：`conn`/`lnk`/`ip`/`node`，以及连接→握手→建 Node 的阶段 | 无自有锁（serve goroutine 独占） | 每次握手的看护协程 |
| `callOnNode` | `session_call.go` | `DialContext`/`PingDomainContext` 共用的执行/重试内核；`nodeGone` 判定断线错误 | 无自有锁（经 `connManager.mu` 读快照） | 无（调用方 goroutine） |
| `listenerSet` | `session_listener.go` | `map[port]*SessionListener`、`bridge` | **无自有锁**：方法约定在 `connManager.mu` 下调用 | 每个 listener × 每个 Node 一个 `bridge` |
| `presenceState` | `session_presence.go` | `watched`、`handler`、`view`、`viewEpoch`、`resyncing` | `mu` | gap 时 `resync`（按域名去重） |

**为什么 listenerSet 不自己加锁**：监听意图的注册、新 Node 上的重放、以及 `Close` 时关闭底层
listener，必须与 Node 安装/关闭处在同一临界区，否则会出现"注册到已关闭的 Node"或"重放遗漏"。
把这张表放在 `connManager.mu` 的锁域内是最小且可证明正确的做法。

## 5. 锁域与顺序

| 锁 | 保护 | 关键约束 |
|---|---|---|
| `Dispatcher.chanMut` | `running` + 两条 channel 的生命周期 | `stop()` 先置 `running=false` 再 close channel；`dispatchFrame` 持 RLock 发送，避免 send on closed |
| `ListenHub.listeners`（`sync.Map`） | 端口 → Listener | `Listener.locker` 保护关闭幂等 |
| `StreamHub.streams`（`sync.Map`） | SID → Stream | `scheduleStreamCleanup` 用指针相等防止 SID 复用误删 |
| `StreamHub.closedMut` | `closedStates` 环形区 + `closedSeq` | `GetClosedStates` 只读快照 |
| `Watcher.hmut` | presence handler | 可运行期替换 |
| `PresenceView.mu` | 本地 presence 状态 | 版本单调/权威重置都可能在锁外先判断 |
| `connManager.mu` | `node`、`firstReady`、`listeners` | **锁域：`conn.mu` 覆盖 listenerSet**（后者不自带锁）；持锁期间不做网络 IO（`node.Listen` 是本地操作） |
| `presenceState.mu` | `watched`、`handler`、`viewEpoch`、`logger` | 与 `conn.mu` **不嵌套**：先取节点、释放锁，再发 Watch |

其余并发原语：`Node.onceClose`、`Heartbeat` 的 atomics、`Node` 的读写字节计数、`SessionState` 系列 atomics。

## 6. goroutine 清单

| 起点 | 目的 | 退出条件 |
|---|---|---|
| `Node.Serve` 读循环（调用方） | 从 link 读帧并分发 | link 错误/关闭 |
| `Dispatcher.processCmdChan` / `processDataChan` | 消费两条 lane | channel 关闭（`Node.Close`） |
| `Heartbeat.run` | 周期性探活 | `done`、ticker 关闭、探活失败（触发 `Node.Close`） |
| `StreamHub.scheduleStreamCleanup` 的 `AfterFunc` | 滞留期后清理 SID/端口并写历史 | 一次性触发 |
| `Watcher.resync` | 单连接 presence gap 自愈 | 一次 Watch 结束 |
| `connManager.serve`（调用方） | 连接/重连循环 | `Close` 或 done |
| `connAttempt.handshake` 的握手看护 | `Close` 时中断阻塞握手 | 握手返回或 done |
| `connManager` 的 `onOnline` | 重连后 presence 重订阅 | 一次重订阅结束 |
| `listenerSet.bridge` | Node Listener → SessionListener 转发 | Accept 错误 / listener 关闭 / session done |
| `presenceState.resync` | 跨连接 presence gap 自愈 | 一次 Watch 结束（按域名去重） |

新增 goroutine 时必须回答：**谁关闭它、在什么信号下退出、关闭顺序是否仍满足第 7 节的不变量 3/4**。

## 7. 必须保持的不变量

1. **帧所有权按 lane**：data lane 的 handler（PushData/AckPushData/AckOpenStream/Close/AckClose）必须消费并释放 frame；control lane 的 handler（OpenStream/Ping/Presence）不得保留或释放，由 dispatcher 统一释放。
2. **端口域**：`shared`（dial/listen/stream 共用）、`ping`、`watch` 三个池互不复用。dial 成功后端口所有权转给 stream（`boundPort`），由 streamHub 在 detach 清理时释放；失败路径由 `controlRoundTrip` 释放。
3. **SID 生命周期**：`attach` → `detach`（触发 `Trace.StreamClosed`）→ 滞留期（默认 2s，`SetDetachRetention` 可调）→ 清理 + 写入关闭历史。迟到 ack 回收流时先清 `boundPort`，避免二次释放。
4. **关闭顺序**：`Node.Close` 为 done → dispatcher.stop → listeners → streams → link；`Session.Close` 为 cancel → done → 关闭当前 Node → Closed。
5. **本地/远端分流**：`dst.IP == 0 || dst.IP == node.ip` 走本地 dispatcher（异步、失败丢弃）；否则走 link。控制帧用同步写，`Close/AckClose` 留在异步队列以保序。
6. **保活**：远端写会 `Touch`；探活失败累计 `HeartbeatFailed`、触发 Trace 并关闭 Node。
7. **Session 安装/关闭竞态**：安装 Node 与检查 `done` 必须在 `conn.mu` 同一临界区；监听重放属于该临界区。
8. **Presence 版本语义**：同连接内版本单调应用（stale 丢弃、跳变触发 resync）；跨连接（epoch 变化）允许权威重置，因为 switcher 重启或离线条目淘汰会让 version 归零。

## 8. 改 X 还要看 Y

| 改动 | 必须同步检查 |
|---|---|
| 新增协议命令 | `wire` 命令表（class）、`wire/contract_test.go`、Dispatcher 的 lane 归属、`Dispatcher` 的 `frameCmdHandlers`/`frameDataHandlers`、handler 所有权、若经 switcher 路由则 `switcher/router.go`、`security_contract_zh.md` |
| 新增请求/应答 RPC | `controlcall.go` 的 policy、对应 ack handler、pending 表、failure 计数器、`Inspect` 的 Pending/Failures、测试 |
| 改关闭/滞留语义 | `streamhub.go` 的清理、`Node.Close` 顺序、`Session` 关闭、`observe` 的关闭历史、相关测试 |
| 改端口分配 | `node.go` 的 `newNodeWithLink` 三个池、dialer/listen/streamhub/pinger/watcher 的使用、`Inspect` 的 `PortPools`、端口耗尽 Trace |
| 改 presence | `presence_view.go` 语义、`watcher.go`（单连接）、`session_presence.go`（跨连接）、`switcher/presence.go`、`epoch` 使用点 |
| 改日志事件/级别/字段 | `docs/node_logging_zh.md`、`event.go`/`log.go`、`internal/logging`、`log_test.go`、各调用点的 `scope`/`component`/`link_id`/`sid` 关联；switcher 侧同步 `docs/logging_zh.md`、`docs/logging_design_zh.md` |
| 改重连行为 | `session_conn.go` 的 `serve`/`serveNode`/`nodeChanged`、`session_attempt.go` 的 `connAttempt.run`、冷启动 `waitNode`、`session_call.go` 的 `waitNodeContext`/`callOnNode`、listener 重放、`presenceState.onNodeOnline`、`session_test.go` 的状态机用例 |
| 改 Dispatcher lane | 两条 channel 的容量与发送点、`stop()` 竞态、旧注册 API 的转换路径、frame 所有权注释 |
| 加配置 setter | `Session` 门面、`connManager` 字段、`configureNode` 注入点（重连后仍生效）、文档的 "仅在 Serve 前调用" 说明 |

## 9. 常见改动配方

**A. 加一条控制命令（不涉及请求/应答）**
1. `wire/wire.go` 注册命令与 class/lane；
2. `wire/contract_test.go` 会自动校验常量是否登记；
3. 选 lane 并实现 handler：data lane 自己 `f.Release()`，control lane 不释放；
4. 在 `newDispatcher` 的表里注册；
5. 若需要 switcher 转发/处理，补 `switcher/router.go`；
6. 更新安全契约中的命令分类。

**B. 加一个"发请求等应答"的能力**
1. 选端口池（新域就加常量 + `newNodeWithLink` 创建）；
2. 定义 `T` 与 ack 解码，写 `pending.Requests[T]`；
3. 用 `controlRoundTrip` 描述请求 + `controlPolicy`（超时错误、写失败包装、是否保留端口、失败计数）；
4. 在 ack handler 里 `Complete`；
5. 补失败路径测试（写失败/超时/拒绝/端口耗尽）。

**C. 调整关闭/滞留**
- 先明确"谁还可能在引用这个 stream/SID/端口"，再看 `scheduleStreamCleanup` 的指针相等保护与 `boundPort` 所有权；
- 修改后跑 `go test -race -shuffle ./node/` 与集成测试。

**D. 调整 Session 重连**
- 状态迁移顺序在 `connManager.serve`；配置注入在 `Session.configureNode`；
- 任何"跨重连存活"的状态都要问：存在哪个单元、锁是谁、重连时如何 reconcile。

## 10. PR 审阅清单

1. 新 handler 属于哪个 lane？是否按规则消费/不消费 frame？
2. 每个 `Allocate` 是否有 `Release` 或所有权转移？每个 `Register` 是否有 `defer Remove`？
3. 新 goroutine 的退出条件？关闭顺序是否仍满足不变量 4？
4. 是否在 `conn.mu` 下做了阻塞 IO 或跨锁调用？锁顺序是否仍是 `conn.mu → listeners`？
5. 失败计数器与 `Trace` 是否成对更新？
6. 新增 Session 配置是否同时进入 `configureNode` 和 `connManager`？重连后是否仍生效？
7. 是否新增了只被测试调用的生产方法/字段？（这是历史上兼容适配层长出来的方式）
8. 公开 API 是否真的需要变化？`go doc -all ./node` diff 应可解释。

## 11. 测试地图

| 测试文件 | 覆盖 |
|---|---|
| `node_test.go` / `node_cov_test.go` | Node 构造、Serve/Close、SendFrame、心跳关闭、transport 关闭 |
| `dispatcher_cov_test.go` | 两条 lane、旧注册 API、frame↔buffer 转换、handler 错误 |
| `streamhub_test.go` / `streamhub_cov_test.go` | SID 表、detach 清理、滞留、关闭历史、缺失流路径 |
| `dialer_test.go` / `window_test.go` | 地址解析、并发 dial、ack 分支、端口所有权、窗口协商 |
| `listenhub_test.go` | 监听、ack 错误、backlog、窗口钳制 |
| `pinger_test.go` / `pinger_cov_test.go` | RTT、超时、写失败、inbound ping |
| `watcher_test.go` / `watcher_cov_test.go` | 订阅、快照、超时、gap resync、frame 处理 |
| `presence_view_test.go` | 版本单调、权威重置、缺口检测 |
| `observe_test.go` | `Inspect`/`RatesSince`/`Trace`、端口池快照 |
| `connect_test.go` | v4 握手与 `Connect` 错误路径 |
| `session_test.go` | 状态机、重连、冷启动、listener 重放、presence、Close、FrameTap |
| `session_context_test.go` | `DialContext`/`PingDomainContext` 的重连等待、ctx 超时、Session 关闭、拒绝不重试 |
| `session_call_test.go` | `callOnNode`/`nodeGone`/`waitNodeContext`/`waitNodeAfter`、control 请求 ctx 取消、Node.Close 中断在途 Dial/Ping |
| `session_cov_test.go` | 错误路径、重同步失败、退避、连接器边界 |
| `scheduler_test.go` | 调度配置 |
| `misc_cov_test.go` | 心跳分支等零散路径 |
| `log_test.go` | `scope`（link/stream/session）区分、生命周期事件、clean close 回归、采样与字段截断 |
| `cov_helpers_test.go` | 共享测试设施（tapped node、capture handler、test node/pool） |
| `utils_test.go` | `Pipe` 直连对 + ping 冒烟 |
| `example_test.go` | 可运行示例 |

> `*_cov_test.go` 是历史命名（按覆盖率组织）。新增测试请按行为命名；后续可逐步把 `_cov`
> 文件合并进对应功能测试，不要做一次性大搬迁。

## 12. 兼容层边界

- 内置路径只有 frame-native 一条；旧的 handler 级 `packet.Buffer` 适配层已删除，不要重新引入。
- 保留的公开兼容面：`packet.Conn`/`packet.Buffer`、`Node.WriteBuffer`、`Dispatcher.RegisterCmdHandler`/`RegisterDataHandler`、`stream` 的旧构造器。
- 旧对端在 `link.NewPacketTransport`（及 `Link.Config.LegacyWire`）的字节层完成转换；**handler 不做二次转换**。
- `Register*` 目前包外拿不到挂到 Node 上的 Dispatcher 实例，属于"导出但不可达"；是否删除是 v5 的 API 决策。

## 13. 已知遗留 / 后续事项

| # | 事项 | 说明 |
|---|---|---|
| 1 | `wire`/`link` 的公开面 | 概念上属于实现层，但被 `stream.Endpoint`、`node.NewFromLink/Link/SetFrameTap`、`switcher.Context` 等公开签名引用；建议 v5 先收敛签名再考虑 `internal/`，并决定 `link.Transport` 是否继续作为第三方扩展点 |
| 2 | presence 跨代快照竞态（潜在） | 旧连接上的 Watch 快照可能在重连后按新 epoch 被"权威重置"，回滚新视图。修法：给 Watch 打发起时代数，跨代快照直接丢弃 |
| 3 | 重复 SID 阻塞控制面 | `handleOpenFrame` 在 attach 失败时 defer 调用 `s.Close()`，会等待一个永远不会到达的 CloseAck（默认 2s）；该路径在 cmd lane 上，重复发送可拖慢 Open/Ping/Presence。修法：该路径改用 `CloseRead()+CloseWrite()` |
| 4 | `_cov_test.go` 命名 | 与 TESTING.md 的"按行为组织"不一致，逐步合并 |
| 5 | Session 独立成包 | 当前仍在 `node` 包内分层；跨包属于 v5 决策 |
| 6 | 组件对 `host *Node` 的反向依赖 | 若将来抽子包，再按调用点收敛接口 |
| 7 | 配置契约未强制 | `SetFlowConfig`/`SetDialTimeout` 等未标 "Serve 前调用" 且无锁；后续可收敛为配置对象 |
| 8 | `Node.WriteBuffer` | 兼容 API，payload 有拷贝，不在热路径 |

## 14. 本地验证

```bash
export GOCACHE=$PWD/.gocache GOMODCACHE=$PWD/.gomodcache   # 仓库内缓存，避免写用户目录

gofmt -l node/
go vet ./node/
go test -race -count=1 -shuffle=on ./node/
go doc -all ./node                    # 公开 API；非预期变化应能解释
./scripts/check-docs.sh               # 文档陈旧 API + 示例 + Example
COVERAGE_MIN=95 ./coverage_test.sh    # 全仓覆盖率
```

---

**改造记录（2026-12）**：本轮在不改变公开 API 的前提下完成了四步结构收敛——
删除遗留 handler 适配层与不可达入口（净减约 190 行生产代码）、组件改为显式构造并移除测试倒逼的判空、
dial/ping/watch 共用 `controlRoundTrip`、Session 拆为 `connManager` + `listenerSet` + `presenceState`
（`session.go` 从 776 行降到约 270 行）。现状度量：22 个生产文件（含 `doc.go`、`event.go`、`log.go`），`node` 包语句覆盖率约 98%，
未覆盖语句集中于不可能触发的错误分支。

**追加（2026-12，错误风暴治理）**：`Session` 新增 `DialContext`/`PingDomainContext`（不改 `Dial`/`PingDomain`
的 fail-fast 语义），`connManager` 用 `nodeChanged` 广播替代状态轮询；`controlRoundTrip` 支持 ctx 取消，
`Node.Close` 会 drain dialer/pinger/watcher 的 pending，让在途控制请求立即返回。新增
`node/session_call.go`、`session_call_test.go`、`session_context_test.go`。
