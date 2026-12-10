# Flex 开发者手册

本手册详细介绍了如何使用 `flex` 库构建多路复用网络应用程序。

## 目录
1.  [核心概念](#核心概念)
2.  [Node (代理节点)](#node-代理节点)
3.  [Switcher (中继服务)](#switcher-中继服务)
4.  [公平性与调度](#公平性与调度)
5.  [可观测性](#可观测性)

---

## 核心概念

### Packet (数据包)
传输的基本单位。`flex` 将流数据切分为小块（Packet），以便在物理连接上交错传输。这使得多个流可以公平地共享带宽。

### Stream (流)
虚拟的、可靠的、有序的连接（实现了 `net.Conn` 接口）。你可以在单个 `flex` 连接上创建数千个流。

### Node (节点)
`flex` 网络中的端点。Node 可以：
-   **Dial (拨号)**: 向其他节点发起流。
-   **Listen (监听)**: 接收来自其他节点的流。
-   **Ping**: 检测到其他节点的延迟。

### Switcher (交换机)
中心中继服务器。它连接多个 Node，并根据 **Domain (域名)** 或虚拟 IP 在它们之间路由数据包。

---

## Node (代理节点)

`node` 包提供了客户端逻辑。

### 初始化
要创建一个 node，你需要一个底层的 `packet.Conn`（它包装了 `net.Conn` 或 `websocket.Conn`）。

```go
import (
    "github.com/net-agent/flex/v4/node"
    "github.com/net-agent/flex/v4/packet"
)

// 包装物理连接
pconn := packet.NewWithConn(netConn)
// 或者用于 WebSocket
// pconn := ws.NewConn(wsConn)

// 创建 Node
n := node.New(pconn)
n.SetDomain("my-agent") // 设置唯一名称
go n.Serve()            // 启动处理循环
```

### Listen (虚拟端口监听)
Flex 支持虚拟端口 (uint16)。你可以像 TCP 端口一样监听它们。

```go
listener, err := n.Listen(8080)
if err != nil {
    panic(err)
}

for {
    conn, err := listener.Accept() // conn 是 *stream.Stream
    go handle(conn)
}
```

### Dial (拨号)
你可以通过 **Domain** 或 **IP** 连接其他节点。

```go
// 通过域名连接
conn, err := n.Dial("target-agent:8080")

// 通过虚拟 IP 连接
// conn, err := n.Dial("10.0.0.5:8080")
```

---

## Switcher (中继服务)

`switcher` 包允许你构建网关服务器。

### 基础设置
Switcher 本身不监听 TCP 端口；它处理你传递给它的 `packet.Conn` 对象。

```go
import "github.com/net-agent/flex/v4/switcher"

s := switcher.NewServer("secret-password", nil, nil)

// 可选的生命周期钩子:
// s.OnContextStart = func(ctx *switcher.Context) { ... }
// s.OnContextStop  = func(ctx *switcher.Context, d time.Duration) { ... }

// 在你的 TCP/WS accept 循环中:
go s.ServeConn(pconn)
```

### 上下文与路由
当一个 Node 连接到 Switcher 时，它就成为一个 `Context`（上下文）。Switcher 维护着一张 Domain -> Contexts 的路由表。

---

## 公平性与调度

`link.Link` 内置公平写调度（per-SID 队列 + 控制优先 + 成本计费/包数预算），避免单条流独占物理链路；`switcher.Server` 与 `node.Session` 始终使用它。直连 `node.New` 也走 `Link`，只是保持明文 legacy wire。

当前实现两种策略：

| 策略 | 配置 | 每轮预算 | 公平单位 |
| --- | --- | --- | --- |
| **成本计费（B，默认）** | `SchedulerPolicyCostBudget` | 32KB（`QuantumBytes`）；每包按 `max(payload, 1KB)`（`MinChargeBytes`）计费，因此单轮最多 32 个包 | 近似线缆成本 |
| 包数 quantum（C） | `SchedulerPolicyPackets` | 每轮 `QuantumPackets` 个包（默认 2） | 包 |

成本计费避免 1B 流演变成数千包的连续占用，同时让大包摊薄单轮固定开销。代价是小包流的 payload 份额较低（但每个包都能及时得到服务）；当所有流的包长接近、且要求单轮延迟最小时，包数 quantum 更合适。字节 DRR 变体（A）目前只是设计候选，**未实现**。

```go
// Server：对调用之后接受的连接生效。
srv := switcher.NewServer(password, nil, nil)
srv.SetSchedulerConfig(switcher.SchedulerConfig{
    Policy:         switcher.SchedulerPolicyCostBudget, // 默认
    QuantumBytes:   32 * 1024,
    MinChargeBytes: 1024,
})

// Session：对每次（重）连重建的 Node 生效。
sess := node.NewSession(connector, cfg)
sess.SetSchedulerConfig(node.SchedulerConfig{
    Policy:         node.SchedulerPolicyCostBudget,
    QuantumBytes:   32 * 1024,
    MinChargeBytes: 1024,
})
```

切回历史包数 quantum：

```go
srv.SetSchedulerConfig(switcher.SchedulerConfig{
    Policy:         switcher.SchedulerPolicyPackets,
    QuantumPackets: 2,
})
```

`SetSchedulerConfig` 必须在 `Serve` 之前调用；已建立的连接保留创建时的策略。公平调度由 `link` 始终启用。Open/ACK/Ping/CloseAck、Presence 等控制包走高优先级控制通道，不计入数据预算。

---

## 可观测性

Flex 以编程方式暴露运行时状态，不内置 HTTP 服务——由你决定如何暴露
（JSON over HTTP、metrics、日志）。所有快照类型都带 JSON tag，
可直接用 `encoding/json` 序列化。

### Node：拉取式状态快照

```go
info := n.GetInfo()         // 域名、IP、网络类型、运行时长、累计收发字节
listeners := n.GetListeners()
running := n.IsRunning()    // dispatcher 是否正在服务

snap := n.Inspect()         // 某一时刻的一致性快照
```

`Inspect()` 返回 `Snapshot`：

| 字段 | 内容 |
| --- | --- |
| `at` | 采样时间（用于计算速率） |
| `info` | 节点身份与累计流量计数 |
| `running` | dispatcher 状态 |
| `listeners` | 活跃虚拟监听器（port、addr） |
| `streams` | 全部活跃流的状态 |
| `port_pools` | 虚拟端口池占用（`shared` 与 `pinger` 两个池：in_use/capacity） |
| `pending` | 等待对端应答的请求数（dial、ping） |
| `heartbeat` | 探活间隔、最近写入时间、最近测得的 RTT（`last_rtt`） |
| `failures` | 失败事件累计计数（见下表） |

`failures` 与一次性的 `Trace` 事件钩子互补——钩子漏接就丢了，计数器始终可查：

| 计数器 | 含义 |
| --- | --- |
| `dial_timeout` | Dial 等待应答超时 |
| `dial_rejected` | Dial 被对端拒绝 |
| `dial_write_failed` | Dial 请求写入底层连接失败 |
| `ping_failed` | Ping 超时、被拒或写失败 |
| `heartbeat_failed` | 心跳探活失败 |
| `port_exhausted` | 虚拟端口池耗尽（shared 与 pinger 合计） |

单条流的状态（`stream.State`）包含方向、双端 domain/IP/port、创建/关闭时间、
收发字节数、ACK 累计和在途 buffer 数。

```go
states := n.GetStreamStates() // hub 中可寻址的流；含已完全关闭但仍在滞留期
                              // （默认 2s，SetDetachRetention 可调）内的流，
                              // 其 IsClosed=true——只看活跃流请按 IsClosed 过滤

// 已关闭流保留在环形缓冲区（最近 1024 条），支持增量拉取；
// 记录在滞留期届满后写入，计数含晚到的 ack 终值：
var pos int64
closed, pos := n.GetClosedStates(pos) // 只返回比 pos 新的记录
```

### Node：速率

计数器是累计值，用两个快照计算速率：

```go
snap1 := n.Inspect()
time.Sleep(time.Second)
snap2 := n.Inspect()

rates := snap2.RatesSince(snap1) // 采样间隔非正时返回 nil
fmt.Println(rates.BytesReadPerSec, rates.BytesWrittenPerSec)
for _, sr := range rates.Streams { // 两个快照中都存在的流
    fmt.Printf("stream %d: %.0f B/s up\n", sr.Index, sr.BytesWrittenPerSec)
}
```

### Node：推送式事件钩子

```go
n.SetTrace(&node.Trace{ // 仅应在 Serve 之前调用
    StreamOpen:    func(st *stream.State) { /* ... */ },
    StreamClosed:  func(st *stream.State) { /* ... */ },
    HeartbeatFail: func(err error) { /* ... */ },
    PortExhausted: func(pool string, err error) { /* ... */ },
})
```

`StreamClosed` 在流双向关闭齐备（detach）时触发，不等待滞留期届满；载荷为该
时刻的状态快照，`IsClosed`/`Closed`/`CloseReason`/字节计数均已是终值，仅
`RecvBufferCount`/`RecvAckTotal` 可能因滞留期内晚到的包/ack 与历史终值微差。

### Node：主动探测

```go
rtt, err := n.PingDomain("target-agent", time.Second) // 到对端节点的 RTT
rtt, err = n.PingDomain("", time.Second)              // 到中转节点的 RTT
```

### Node：状态订阅（Presence）

相比轮询 `PingDomain`，Watch 让 switcher 在目标节点上下线时主动推送通知：

```go
// 订阅一组 named node 的上下线状态，返回当前状态快照
states, err := n.Watch(3*time.Second, "agent-1", "agent-2")

// 之后的状态迁移通过回调实时推送
n.SetPresenceHandler(func(ev packet.PresenceEvent) {
    log.Printf("%s -> online=%v ip=%v mac=%v version=%v",
        ev.Domain, ev.Online, ev.IP, ev.Mac, ev.Version)
})

// 本地状态视图：由订阅快照与后续事件增量维护
st, ok := n.GetPresence("agent-1") // 单个域名
all := n.ListPresence()            // 全部已订阅域名

// 取消订阅（同时从本地视图移除）
err = n.Unwatch(3*time.Second, "agent-1")
```

- 订阅应答携带当前状态快照，快照与后续事件在 switcher 侧原子衔接，不存在变更空洞。
- 事件按状态迁移发送，同一域名的多次变更严格保序；域名替换时按序收到 offline（旧 IP）+ online（新 IP）。
- 一致性由 per-domain version 承载：每个域名的 version 随每次状态迁移（含 offline）单调 +1，offline 后条目存续（保留最后已知 IP/MAC）。本地视图据此丢弃 stale 事件（`version <= 当前`），在发现 version 跳变（事件缺口）时自动重同步该域名，且更旧的快照不会回退本地视图。
- 通知仅为信息告知，协议栈不做自动动作；如需 fail-fast（如主动关闭指向 offline 节点的 stream、取消进行中的 Dial），在回调中自行组合。
- 回调在 dispatcher 的 goroutine 中同步执行，不得阻塞。

### Session：冷启动与连接超时

`Session` 采用懒连接：首次调用 `Listen`/`Dial`/`Watch`/`PingDomain` 才触发 `Serve` 开始连接。冷启动阶段（首次连接尚未建立），`Dial`/`Watch`/`PingDomain` 会阻塞等待首次连接完成再执行，而不是立即报错；等待的最长时间由 `SetConnectTimeout` 控制（默认 15s，设为 0 表示不等待），超时返回 `ErrSessionConnectTimeout`。

一旦成功连接过，语义转为 fail-fast：重连期间调用 `Dial`/`Watch`/`PingDomain` 会立即返回 `ErrSessionDisconnected`，需要等待重连完成时可配合状态回调（`OnStateChange`）或 `GetState` 自行组合，并按退避节奏重试而不是紧密循环。

### Session：可取消的 Dial / PingDomain

需要"等到连接恢复再执行"或精细控制超时的调用方，使用 `DialContext` / `PingDomainContext`：

```go
ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
defer cancel()

// 冷启动/重连期间阻塞等待可用连接，恢复后立即建流。
// ctx 同时约束等待与 OpenStream 应答等待。
st, err := sess.DialContext(ctx, "agent-a:80")
switch {
case err == nil:
    // ...
case errors.Is(err, node.ErrSessionClosed):
    // Session 已永久关闭
case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
    // 在预算内没有等到可用连接
default:
    // 对端拒绝、端口耗尽等业务错误：不会重试，原样返回
}

// 健康探测同理
rtt, err := sess.PingDomainContext(ctx, "agent-a", time.Second)
```

- 底层 Node 在调用过程中断开时，会自动等待下一次重连后重试；只对"连接已断开"重试，对端拒绝/协议超时原样返回。
- 冷启动等待不受 `SetConnectTimeout` 限制（该设置只作用于 `Dial`/`Watch`/`PingDomain` 等非 ctx 接口）；Session 关闭返回 `ErrSessionClosed`，ctx 先结束返回 `ctx.Err()`。
- `PingDomainContext` 的 `timeout` 仍是单次协议往返上限，与 ctx 谁先到期以谁为准。
- 与 `Dial` 一样，首次调用会触发懒连接；`DialContext` 重试的是"建流尚未成功"的请求，不保证对端不会收到重复 OpenStream。

### Session：状态订阅（跨重连）

`Session` 暴露与 Node 一致的 presence API（`Watch` / `Unwatch` / `SetPresenceHandler` / `GetPresence` / `ListPresence`），并消除了重连带来的订阅中断：

- 订阅意图跨重连存活：每次重连成功后自动重订阅全部域名，并用新快照 reconcile 本地视图（快照以权威重置语义应用——version 回退只可能来自 switcher 重启或离线条目淘汰，此时新快照即当前真相）。
- 冷启动（首次连接尚未建立）时调用 `Watch` 会阻塞等待首次连接完成（最长为 connect timeout）并返回真实快照；重连中调用会记录意图并返回 `ErrSessionDisconnected`，重连后自动生效；`Unwatch` 对称。
- 首次调用 `Watch` 与 `Listen`/`Dial`/`PingDomain` 一样会触发 Serve 开始连接。

```go
sess.SetPresenceHandler(func(ev packet.PresenceEvent) {
    log.Printf("%s -> online=%v version=%v", ev.Domain, ev.Online, ev.Version)
})
_, err := sess.Watch(3*time.Second, "agent-1") // 重连后无需再次调用
```

### Session 观测

`Session`（带自动重连的 Node 代理）暴露连接生命周期：

```go
state := sess.GetState()         // ready / idle / connecting / online / closed
errText := sess.GetLastErr()     // 最近一次错误，例如重连原因
n := sess.GetReconnectCount()    // 累计断线次数

sess.OnStateChange(func(old, new node.SessionState) { // 仅应在 Serve 之前调用
    log.Printf("session %v -> %v", old, new)
})

node := sess.GetNode() // 当前 *Node（可能为 nil），
                       // Node 的全部观测 API 对它适用
```

`sess.SetLogger` / `sess.SetTrace` 会在每次重连重建 Node 时自动注入，
配置跨重连存活。node 侧日志按 `scope=session/link/control/stream` 分层，
stream 日志带 `link_id`/`sid` 关联；事件目录、字段与 Debug 开关见
[node_logging_zh.md](node_logging_zh.md)；项目级日志模块与跨包字段约定见
[logging_design_zh.md](logging_design_zh.md)。

### Switcher 观测

```go
stats := srv.GetStats()     // active_connections、total_contexts、uptime_seconds、
                            // 以及 spoofed/route_miss/late_ack/send_failed/quota_denied 计数
clients := srv.GetClients() // 在线节点：域名、IP、mac、接入时间，
                            // 每节点的流数量、收发字节、最近 RTT

srv.OnContextStart = func(ctx *switcher.Context) { /* 节点接入 */ }
srv.OnContextStop  = func(ctx *switcher.Context, d time.Duration) { /* 节点断开 */ }
```

日志粒度可通过 `switcher.LogConfig` 按模块
（server/registry/router/context/presence）分别配置，作为参数传给
`NewServer`。运行期可用 `srv.SetLogLevel("router", slog.LevelDebug)` 临时调整；
完整事件目录见 [logging_zh.md](logging_zh.md)。

### 示例：通过 HTTP 暴露状态

仅用标准库：

```go
http.HandleFunc("/inspect", func(w http.ResponseWriter, r *http.Request) {
    w.Header().Set("Content-Type", "application/json")
    _ = json.NewEncoder(w).Encode(n.Inspect())
})
go http.ListenAndServe(":9091", nil)
```

`examples/ws-gate` 中有完整示例，将 Switcher 的 `GetStats()` 与
`GetClients()` 暴露为 `/api/stats` 和 `/api/clients`。

---

## 部署与安全

### 机密性边界

`flex` v4 把一条连接分成三个信任域：

- **握手**：X25519 ECDHE + Argon2id（人设口令，默认）或 HKDF（高熵 secret）派生 bootstrap key；固定 512B 帧；timestamp + 16B nonce 抗重放。握手完成后双方得到 `K_link`，具备前向保密。
- **控制面**：11B 头用 ChaCha20 逐包加密；Open/Ping/Presence 等控制 payload 用 ChaCha20-Poly1305 加密并填充到 64B 桶。Switcher 必须解密控制面才能按域名路由，因此它是控制面的可信点。
- **数据面**：`CmdPushStreamData` 的 payload 对 flex 完全不透明——不加密、不检查、不修改，relay 只读加密头。应用要机密性/完整性，必须在 stream 上自行套 TLS/AEAD：

```go
st, err := n.Dial("server:443")
if err != nil { ... }
tc := tls.Client(st, &tls.Config{ServerName: "server"})
if err := tc.Handshake(); err != nil { ... }
// 之后读写 tc
```

> `flex` 是多路复用/中继层，不是 VPN。数据面默认不加密；包长和时序也未隐藏。
> 完整契约见 [security_contract_zh.md](security_contract_zh.md)。

### 资源限制（Switcher）
### 资源限制（Switcher）

Switcher 对连接洪水、流洪水、订阅风暴与握手爆破做了配额，默认值宽松但有效：

```go
srv := switcher.NewServer(password, nil, nil)
srv.SetLimits(switcher.Limits{          // 必须在 Serve 之前调用
    MaxConnections:           4096,
    MaxStreamsPerContext:     8192,
    MaxPresenceSubscriptions: 1024,
    HandshakeRatePerIP:       20,       // 每秒令牌数
    HandshakeBurstPerIP:      40,
})
```

字段为 `0` 表示该维度不限制。每个节点只能使用分配给自己的虚拟 IP 作为源地址，
伪造 `SrcIP` 的数据包会被丢弃。

### 取消建连

`Session` 是懒连接。旧的 `ConnectFunc` 无法中断正在进行的拨号，
需要及时关闭时请使用支持 context 的连接器：

```go
sess := node.NewSession(nil, cfg)
sess.SetContextConnector(func(ctx context.Context) (packet.Conn, error) {
    d := net.Dialer{Timeout: 5 * time.Second}
    c, err := d.DialContext(ctx, "tcp", addr)
    if err != nil {
        return nil, err
    }
    return packet.NewWithConn(c), nil
})
go sess.Serve()
```

`Close()` 会取消该 context，并中断进行中的握手。
