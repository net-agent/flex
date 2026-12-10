# FLEX - 可靠的多路复用网络库

`flex` 是一个基于可靠连接（TCP、WebSocket）构建的高性能流式多路复用库。它将复杂的网络交互抽象为简单的 `Node`、`Switcher` 和 `Stream` 概念，使开发者能够轻松构建复杂的点对点或中继网络。

[![codecov](https://codecov.io/gh/net-agent/flex/branch/main/graph/badge.svg?token=9YSEZ3879Y)](https://codecov.io/gh/net-agent/flex)

## 核心特性

-   **流式多路复用**: 在单个物理连接（TCP、WebSocket）上运行几乎无限的逻辑流。
-   **Node & Switcher 架构**:
    -   **Node (节点)**: 作为客户端或代理。支持在虚拟端口上进行 Dial（拨号）或 Listen（监听）。
    -   **Switcher (交换机)**: 作为中继服务器。根据虚拟域名 (Domain) 和 IP 在节点间路由流量。
-   **Session 自动重连**: `node.Session` 在 Node 之上提供懒连接、指数退避自动重连，监听器在重连后自动恢复。
-   **Presence 状态订阅**: `Node.Watch()` 订阅一组 named node 的上下线状态，由 Switcher 实时推送变更事件（订阅应答携带状态快照，与后续事件无缝衔接），替代 `PingDomain` 轮询。
-   **公平调度**: 内置**公平队列**（`link` 的 fair writer，策略配置见 `internal/sched`）。默认 **成本计费（B）**：每包按 `max(payload, 1KB)` 计入 32KB/轮的预算，1B 小包无法独占链路，ACK/Ping 等控制信号保持通畅；历史包数 quantum（默认 2）仍可通过 `SetSchedulerConfig` 切回。`switcher.Server` 与 `node.Session` 默认启用。
-   **状态查询 API**: `Node.GetInfo()` / `Node.GetListeners()`、`Switcher.GetStats()` / `Switcher.GetClients()`、`Stream.GetState()` 可实时获取流量统计、活跃流与 RTT。
-   **可靠性**: 健壮的连接管理，拥有心跳保活及完善的主动/被动关闭处理机制。

## 架构图

```mermaid
graph LR
    A[Node: ClientA] -- Websocket --> S[Switcher]
    B[Node: ClientB] -- Websocket --> S

    A -- "虚拟流 (Dial)" --> B
    B -- "虚拟流 (Accept)" --> A
```

## 调度策略

`switcher.Server` 与 `node.Session` 的每条连接都是一个 `link.Link`，写路径由其中的 fair writer 调度。
默认是 **成本计费（B）**：每包按 `max(payload, MinChargeBytes)` 计入
`QuantumBytes`（默认 32KB / 1KB），因此即使是 1B 包，单轮也最多 32 个。

```go
// 默认（B）：成本计费，32KB/轮，每包最低计费 1KB。
srv := switcher.NewServer(password, nil, nil)

// 切回历史包数 quantum（C）。
srv.SetSchedulerConfig(switcher.SchedulerConfig{
    Policy:         switcher.SchedulerPolicyPackets,
    QuantumPackets: 2,
})
```

客户端侧使用 `node.Session.SetSchedulerConfig`。取舍与调参见
[公平性与调度](docs/manual_zh.md#公平性与调度)。

## 快速开始

### 安装

```bash
go get github.com/net-agent/flex/v4
```

### 1. 最小化 Node-to-Node（直连模式）

你可以使用 `flex` 对任何 `net.Conn` 进行多路复用。直连模式下两端各自设置域名和虚拟 IP：

```go
// 服务端
server := node.New(packet.NewWithConn(srvConn))
server.SetDomain("server-node")
server.SetIP(1)
go server.Serve()

ln, _ := server.Listen(80)
conn, _ := ln.Accept() // conn 是 *stream.Stream，实现了 net.Conn
```

```go
// 客户端
client := node.New(packet.NewWithConn(conn))
client.SetDomain("client-node")
client.SetIP(2)
go client.Serve()

s, err := client.Dial("server-node:80") // 或 client.DialIP(1, 80)
if err != nil {
    log.Fatal(err)
}
s.Write([]byte("Hello"))
```

### 2. 使用 Switcher（中继模式）

Switcher 通过密码认证节点、分配虚拟 IP，并在域名之间路由数据包：

```go
// 启动 Switcher
srv := switcher.NewServer("password", nil, nil)
ln, _ := net.Listen("tcp", ":8080")
log.Fatal(srv.Serve(ln))
```

节点使用 `node.Connect` 接入网络：它会完成认证握手并返回一个可直接 Serve 的 Node：

```go
conn, _ := net.Dial("tcp", "127.0.0.1:8080")
n, err := node.Connect(packet.NewWithConn(conn), "client-a", "", "password")
if err != nil {
    log.Fatal(err)
}
go n.Serve()

// 通过域名 Dial 另一个节点
s, err := n.Dial("client-b:80")
```

通过 WebSocket 运行 Switcher 的完整示例请参考 [examples/ws-gate](examples/ws-gate/main.go)。

### 3. Session（自动重连）

`node.Session` 让逻辑节点在网络故障后保持存活：按指数退避自动重连，并在每次重连后自动重新注册所有监听器。

```go
sess := node.NewSession(func() (packet.Conn, error) {
    conn, err := net.Dial("tcp", "127.0.0.1:8080")
    if err != nil {
        return nil, err
    }
    return packet.NewWithConn(conn), nil
}, node.SessionConfig{Domain: "client-a", Password: "password"})
go sess.Serve()

// 首次 Listen/Dial/Watch/PingDomain 触发连接（懒连接），冷启动期间
// 这些调用会等待首次连接完成（SetConnectTimeout，默认 15s）；
// 监听器在每次重连后自动恢复。
ln, err := sess.Listen(80)
```

需要等待重连或精细控制超时，可用 `sess.DialContext(ctx, addr)` /
`sess.PingDomainContext(ctx, domain, timeout)`：它们在冷启动/重连期间阻塞等待，
只对底层连接断开重试；对端拒绝、协议超时等业务错误原样返回，Session 关闭返回
`ErrSessionClosed`。

## 示例

| 示例 | 说明 |
| --- | --- |
| [examples/echo](examples/echo/main.go) | 最基本的 Switcher + 双 Node，虚拟流 echo |
| [examples/ping](examples/ping/main.go) | 通过 `PingDomain` 测量节点间 RTT |
| [examples/presence](examples/presence/main.go) | 通过 `Watch` 订阅节点上下线事件 |
| [examples/tcp-proxy](examples/tcp-proxy/main.go) | 经过 flex 网络做 TCP 端口转发 |
| [examples/ws-gate](examples/ws-gate/main.go) | WebSocket 上的 Switcher 网关 |
| [examples/web-client](examples/web-client) | 浏览器（Vue）通过 WebSocket 使用 flex 的演示 |

## 文档

关于详细的使用方法、配置和 API 参考，请参阅 **[开发者手册](docs/manual_zh.md)**。

- **[架构文档](docs/architecture_zh.md)** —— 分层、wire/link、Node/Session 的职责边界。
- **[node 审阅地图](docs/node_review_map_zh.md)** —— 面向贡献者的内部结构、锁域、不变量与改动影响面。
- **[FairConn 调度可视化](docs/fairconn_visualizer.html)** —— 单文件交互页：写路径架构、实时调度模拟、C/A/B 策略同场对比。

## 状态查询 API

Node 和 Switcher 都以编程方式暴露运行时状态：

```go
info := n.GetInfo()         // 节点域名、IP、网络类型、运行时长、收发字节数
listeners := n.GetListeners()

running := n.IsRunning()    // 节点 dispatcher 是否正在服务
snap := n.Inspect()         // 一致性快照：info、监听器、活跃流、端口池占用、
                            // 待应答请求、心跳状态（含最近 RTT）、失败累计计数

rates := snap2.RatesSince(snap1) // 两个快照之间的速率（节点级 + 单流级）

closed, pos := n.GetClosedStates(pos) // 增量拉取已关闭流记录
                                      // （环形缓冲，最多保留最近 1024 条；
                                      // 记录在滞留期届满后写入）

n.SetTrace(&node.Trace{     // 生命周期事件钩子（字段为 nil 即关闭）；
    StreamOpen:    func(st *stream.State) { /* ... */ }, // 仅应在 Serve 之前调用
    StreamClosed:  func(st *stream.State) { /* ... */ }, // 流双向关闭齐备（detach）时触发
    HeartbeatFail: func(err error) { /* ... */ },
    PortExhausted: func(pool string, err error) { /* ... */ },
})

stats := srv.GetStats()     // Switcher 活跃连接数、累计接入数、运行时长
clients := srv.GetClients() // 在线节点：域名、IP、流数量、流量、RTT
```

Session 通过 `GetState()`、`GetLastErr()`、`GetReconnectCount()` 和 `OnStateChange()` 暴露连接生命周期，并提供 `SetLogger`/`SetTrace`，会在每次重连重建 Node 时自动注入，配置跨重连存活。详见[开发者手册](docs/manual_zh.md#可观测性)。

## 安全与限制

`flex` v4 对**接入握手**和**控制面**做加密，数据面保持不透明：

- 握手：X25519 ECDHE + Argon2id（或 HKDF）派生 bootstrap key，固定 512B 帧，timestamp+nonce 抗重放。
- 每个包的 11B 头用 ChaCha20 加密；控制 payload 用 ChaCha20-Poly1305 并填充到 64B 桶。
- `CmdPushStreamData` 的 payload **不加密、不检查、不修改**。需要数据机密性/完整性的应用必须在 stream 上自行套 TLS/AEAD（`stream.Stream` 实现 `net.Conn`，可直接 `tls.Client(stream)`）。
- Switcher 仍能读控制面（域名、presence、MAC）以完成路由；不能读已加密的应用数据。
- **不隐藏**包长和时序；数据长度 padding 尚未实现。
- v4 与旧版本不兼容；直连模式 `node.New` 仍是明文 legacy 模式。

详见[安全契约](docs/security_contract_zh.md)与[部署与安全](docs/manual_zh.md#部署与安全)。

Switcher 按 `switcher.Limits` 拒绝超额的连接、流与 presence 订阅（可用 `SetLimits` 调整），
按 IP 限制握手速率，并丢弃源地址与认证节点不一致的数据包。

## 版本与 API 暴露面

发布版本规则与兼容契约见 [docs/versioning_zh.md](docs/versioning_zh.md)；
当前支持的 Go API 面与 v5 收敛计划见 [docs/api_surface_zh.md](docs/api_surface_zh.md)。

## 许可证

MIT，详见 [LICENSE](LICENSE)。
