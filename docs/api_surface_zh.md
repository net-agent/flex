# Go API 暴露面评估（v4 → v5）

> 目的：为 [版本与兼容性策略](versioning_zh.md) 提供"承诺面"清单，评估当前导出面是否合理，并给出 v5 收敛方向。
> 维护方式：每次新增/删除公开 API 时同步更新本文；发布 checklist 以本文作为变更分类依据。

## 1. 评估标准

一个导出符号是否"值得公开"，按下面顺序判断：

1. **可达性**：用户能否从文档化入口获得它（返回值、回调参数、公开构造器）？不可达却导出的类型不应存在。
2. **必要性**：它是否是表达某个文档化工作流所必需的？"将来可能有用"不算。
3. **契约意愿**：我们是否愿意在至少一个 major 内保持其签名和行为？不愿意就放进 `internal/` 或标为附带面。
4. **最小暴露**：公开签名里是否出现了实现层类型（`wire.Frame`、`link.Link`、`packet.Buffer`）？更窄的接口、快照类型或 `net.Conn` 能否替代？
5. **可替代性**：活对象（`*Context`、`*Link`）能否用只读快照（`ClientInfo`、`LinkInfo`）替代？
6. **测试专用**：只在测试中使用的能力是否应放进 `_test.go` 或 `internal/testutil`？

## 2. 结论摘要

**合理的部分**

- `node.Node` / `node.Session` / `switcher.Server` 的高层入口与文档工作流匹配。
- `stream.Stream` 作为 `net.Conn` 暴露，符合"应用自己套 TLS/AEAD"的定位。
- `Snapshot` / `ClientInfo` / `StatsResponse` 这类只读观测快照是合理的公开面。
- `internal/` 已经承载 logging、sched、idpool、pending、framing，方向正确。

**不合理的部分（按影响排序）**

1. **实现层类型穿过公开签名**：
   - `wire.Frame` 出现在 `Node.SendFrame`、`Session.SetFrameTap`（经 `link.FrameTap`）、`stream.Endpoint`、`switcher.Context.SendFrame`；
   - `link.Link` 出现在 `Node.Link()`、`node.NewFromLink`、`switcher.Context`；
   - `packet.Buffer` 出现在 `Node.WriteBuffer`、`stream.Writer`/`Handler`、`stream.New*`；
   - `packet.Conn` 出现在 `node.New/Connect/NewWithOptions`、`ConnectFunc`、`switcher.ServeConn/NewContext`。
2. **导出但不可达的类型**：`node.Dispatcher`、`Dialer`、`Heartbeat`、`ListenHub`、`Pinger`、`StreamHub`、`Watcher`、`Listener` 等没有公开构造器或 getter，用户拿不到却进入了 API 面。
3. **测试专用导出**：`Heartbeat.SetChecker`、`Pinger.SetIgnorePing`、`Stream.WriteFast`、`Stream.GetWindowAvailable`、`WindowGuard.SetSize/Signal`、`stream.NewAddr`、`link.NewDirect`、`Link.SendAck/SendEmpty`、`Node.CloseStream`。
4. **重复/legacy 构造器**：`stream.New/NewDialStream/NewAcceptStream/NewWithEndpoint`、`switcher.NewContext`、`packet.Pipe`、`stream.Pipe`、`ws.Pipe`。

**对版本策略的影响**

这些附带面让"清理内部实现"在语义上变成大版本变更。`Session.WaitReady` 是典型案例：它本质上是测试同步 helper，被写进用户手册后就成了承诺面，删除只能按 Y 处理。**v5 的目标不是把所有东西都藏起来，而是把"用户真正需要表达的工作流"和"实现细节"切开**，让后续内部重构回到 Z。

## 3. 分层清单

### 3.1 承诺面（Contract）

| 包 | 代表符号 | 依据 |
| --- | --- | --- |
| `node` | `Node`、`Session`、`SessionConfig`、`ConnectFunc`、`ConnectContextFunc`、`Trace`、`SchedulerConfig`、`SessionState`；`Session` 的 `Dial`/`DialContext`/`PingDomain`/`PingDomainContext`；文档化的错误哨兵；`Snapshot`/`Rates`/`PoolStats`/`PendingStats`/`HeartbeatStats`/`FailureStats`；`GetInfo/GetListeners/GetStreamStates/GetClosedStates/Inspect`；`SessionListener`（以 `net.Listener` 返回） | README、manual 的快速开始、Session、观测章节 |
| `switcher` | `Server`（`NewServer/Serve/ServeConn/Close/SetLimits/SetSchedulerConfig/SetLogLevel/LogLevel/GetStats/GetClients/OnContextStart/OnContextStop`）、`ClientInfo`、`ClientStats`、`StatsResponse`、`Limits`、`LogConfig`、`SchedulerConfig`/`SchedulerPolicy`、`Context`（仅因回调参数而属于承诺面） | README、manual 的 Switcher/观测/限流章节 |
| `stream` | `Stream`（`net.Conn` 及文档化方法）、`State`、`Direction` | README 的 `Trace`、`net.Conn` 说明 |
| `packet` | `Conn`、`NewWithConn` | README/manual 的 connector 边界 |
| `packet/ws` | `NewConn` | `examples/ws-gate` |

说明：

- `switcher.Context` 的类型本身是承诺面（它是文档化回调的参数），但它的导出字段/方法（`SendFrame/SendControl/Stats/AttachTime/...`）目前不在用户文档中，按附带面处理。v5 建议回调只传只读快照。
- `stream.State` 的字段会被 `Trace` 回调读取，属于承诺面；`GetWindowAvailable`、`NewAddr` 等成员仍按附带面处理。

### 3.2 附带面（Incidental）

| 包 | 代表符号 | 现状 |
| --- | --- | --- |
| `node` | `Dispatcher`、`Dialer`、`Heartbeat`、`ListenHub`、`Pinger`、`StreamHub`、`Watcher`、`Listener`、`FlowConfig`；`NewFromLink`、`Link`、`SendFrame`、`SetFrameTap`、`CloseStream`、`SetNetwork`、`NewWithOptions`；`Heartbeat.SetChecker`、`Pinger.SetIgnorePing` | 多数不可达或仅测试使用；`Link/SendFrame/SetFrameTap` 泄漏 `link`/`wire` |
| `switcher` | `NewContext`、`Context.SendFrame/SendControl`、`ContextStats`、`Event` 常量 | 活对象与 wire 类型泄漏；回调之外的用途未文档化 |
| `stream` | `New`、`NewDialStream`、`NewAcceptStream`、`NewWithEndpoint`、`NewDialStreamWithEndpoint`、`NewAcceptStreamWithEndpoint`、`Endpoint`、`Writer`、`Handler`、`Addr`、`NewAddr`、`WindowGuard`、`DeadlineGuard`、`Event` 常量、`Pipe`、`WriteFast`、`GetWindowAvailable`、`SetLogger` | legacy 构造器与 packet/wire 桥接；测试工具 |
| `packet` | `Buffer` 及其方法、`GetBuffer/PutBuffer`、`Reader`/`Writer`/`BatchWriter`、`NewConnReader/NewConnWriter`、`Pipe`、协议命令常量与 `OpenStream*`/`Subscribe*`/`PresenceEvent` 编解码 | 供 legacy 兼容或内部编解码使用；用户文档不直接使用 |
| `link` | 全部导出：`Link`、`Transport`、`Dialer`/`Acceptor`、`Config`、`FrameTap`、`NewDirect*`、`NewPacketTransport`、`NewTCP/NewWS`、错误 | 概念上属于实现层；`Transport` 是否作为第三方扩展点未决 |
| `wire` | 全部导出：`Frame`、`Header`、`Codec`、`Cmd`/`Class`/`Addr`/`SID`、构造器、错误 | 纯实现层 |
| `packet/ws` | `Pipe`、`NewReader/NewWriter` | 测试工具 / 与 `NewConn` 重复 |

### 3.3 应收进 `internal/`

v5 的目标布局：

- `wire` → `internal/wire`
- `link` → `internal/link`（若保留自定义 transport 扩展点，只公开一个最小 `Transport` 接口和 `NewTCP/NewWS`）
- `packet` 的 legacy 部分 → `internal/packet` 或保留为明确标注的兼容包
- `stream` 的构造器、`Endpoint`、`Writer`、`Handler`、`WindowGuard`、`Addr` 等 → `internal/streamcore`
- `node` 的低层组件 → 非导出
- `switcher.Context` 的活对象语义 → 回调改用快照
- `packet.Pipe`、`ws.Pipe`、`stream.Pipe`、`link.NewDirect` 等测试工具 → `internal/testutil`

## 4. 主要泄漏路径

| 公开签名 | 泄漏的实现类型 | 问题 |
| --- | --- | --- |
| `node.New(packet.Conn)`、`node.Connect(...)`、`node.ConnectFunc` | `packet.Conn` | connector 边界被绑定到 legacy packet 抽象；v5 可改成 `func(ctx) (net.Conn, error)` + framing 选项 |
| `node.NewFromLink(*link.Link)`、`Node.Link()` | `link.Link` | 用户直接操作物理链路；未文档化 |
| `Node.SendFrame(*wire.Frame)` | `wire.Frame` | 内部分发接口被导出；未文档化 |
| `Session.SetFrameTap(link.FrameTap)` | `link.FrameTap` → `wire.Frame` | 观测/测试钩子；未文档化 |
| `stream.NewWithEndpoint(Endpoint)`、`New*WithEndpoint` | `wire.Frame` | node 内部使用的构造路径；用户可绕过 node 建流 |
| `stream.Writer`、`stream.Handler`、`stream.New/New*Stream` | `packet.Buffer` | legacy 路径；生产已不用 |
| `switcher.Server.ServeConn(packet.Conn)`、`switcher.NewContext(packet.Conn)` | `packet.Conn` | 连接入口；`NewContext` 生产不用 |
| `switcher.Context.SendFrame(*wire.Frame)`、`OnContextStart(*Context)` | `wire.Frame`、活对象 | 活对象暴露内部链路与计数 |
| `Node.WriteBuffer(*packet.Buffer)` | `packet.Buffer` | 文档化的兼容面（见 node/doc.go），但只服务旧调用方 |

## 5. v5 收敛建议（按优先级）

**P0：先切断 `wire`/`link` 的签名泄漏**

- `wire` 整体移入 `internal/`。
- `link` 仅保留一个明确的扩展点（若确实需要第三方 transport）：`Transport` 接口 + `NewTCP/NewWS` + `NewPacketTransport`（兼容窗口内）。其余 `Dialer/Acceptor/Link/Config/FrameTap` 移入 `internal/link`。
- `Node.Link()` 改为 `LinkInfo` 只读快照；`NewFromLink`、`SetFrameTap` 移入内部或测试工具，或改成不依赖 `wire.Frame` 的 `FrameObserver` 接口（例如只传 header 字段）。
- `Node.SendFrame` 不再导出；`stream.Endpoint` 与 `New*WithEndpoint` 移入内部构造函数。

**P1：收敛 `stream` 与 `node`**

- `stream` 公开面只保留 `*Stream`（`net.Conn` + 文档化观测方法）、`State`、`Direction`、文档化错误。
- `New/NewDialStream/NewAcceptStream/NewWithEndpoint/Endpoint/Writer/Handler/WindowGuard/Addr` 移入 `internal/streamcore`；`stream.Stream` 的门面留在 `stream`。
- `node.Dispatcher/Dialer/Heartbeat/ListenHub/Pinger/StreamHub/Watcher/Listener` 全部非导出。
- 删除测试专用导出，或改为 `_test.go` / `internal/testutil` 中的 helper：`SetChecker`、`SetIgnorePing`、`CloseStream`、`SetNetwork`、`WriteFast`、`GetWindowAvailable`、`WindowGuard.SetSize/Signal`、`NewAddr`、`Link.SendAck/SendEmpty`。

**P2：收敛 `switcher` 与 `packet`**

- `switcher.NewContext` 删除；`Context` 不直接交给回调，改为 `ContextInfo` 快照（domain/IP/mac/attach time/stats），需要操作时用 `Server` 方法。
- `Context.SendFrame/SendControl` 不再导出；`Event` 常量继续作为日志契约，但不承诺 Go API 稳定。
- `packet` 收敛为 connector 适配层：`Conn`/`NewWithConn` 在兼容期保留；`Buffer`/`Writer`/`Reader`/命令编解码只在 legacy 包或 `internal` 中维护。v5 同时评估把 connector 改成 `net.Conn` + framing 选项。

**P3：测试工具**

- `packet.Pipe`、`packet/ws.Pipe`、`stream.Pipe`、`link.NewDirect` 等迁移到 `internal/testutil`；`stream.Pipe` 依赖包内 demux，实现时保留在 `_test.go` 或内部包。

## 6. 新增公开 API 的准入规则

1. 必须对应一个文档化工作流；没有用户故事不导出。
2. 公开签名里不得新增 `wire.*`、`link.*`、`packet.Buffer` 等实现层类型；优先 `net.Conn`、`context.Context`、只读快照或窄接口。
3. 不得导出"用户拿不到"的组件类型；组件一律非导出。
4. 测试 helper 一律放 `_test.go` 或 `internal/testutil`，不得为了跨包测试而导出到生产 API。
5. 新增符号必须同步更新本文 §3，并在 PR 中说明它属于承诺面还是附带面。
6. 承诺面 API 的删除/改名：优先经过一个 minor 的 `Deprecated` 周期；若省略，必须满足 [versioning_zh.md](versioning_zh.md) §4.1（有等价替代、无运行时行为变化、决定记录在案）。

## 7. 维护方式

- 本文与 [versioning_zh.md](versioning_zh.md) 一起维护；发布 checklist 要求逐项对照。
- 建议在 CI 中增加导出符号快照（`go doc` 或 `golang.org/x/exp/cmd/apidiff`），tag 前对比上一个 tag；发现承诺面变化但版本未升 X 时失败。
- 每个 minor 发布时复查一次附带面：新增的导出是否必要、是否可达、是否只是测试需要。
- 删除任何导出符号前，先确认它在本清单中的层级；附带面零引用才可按 Z 处理。
