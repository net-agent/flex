# flex 项目级日志模块设计

> 实现：`internal/logging`（Go 包 `github.com/net-agent/flex/v4/internal/logging`）。
> 事件目录：node 见 [node_logging_zh.md](node_logging_zh.md)，switcher 见 [logging_zh.md](logging_zh.md)。
> 本文只描述**跨包日志基础设施**，不重复各包的领域事件表。

## 1. 目标

- 把原先分散在 `node/log.go` 与 `switcher/log.go` 的重复原语收敛为一份：
  - 级别过滤（按模块的 `slog.LevelVar`）
  - 热路径限频（`Gate`）
  - 有界键控采样（`KeyedSampler`）
  - 对端可控字段清洗（`Field`）
- 提供一个项目级 `Logger`，统一“事件字段 + 级别检查 + 基础字段”的写法。
- 各子模块只保留自己的**领域事件目录**和**身份字段**，不再复制日志原语。
- 保持公共 API 不变：node/switcher/stream 对外仍然接收 `*slog.Logger`，调用方不需要依赖内部包。

## 2. 分层

```text
应用进程
  └─ *slog.Logger（handler / LevelVar / JSON|Text，由调用方提供）
       └─ internal/logging.Logger
            ├─ node.Session / node.Node
            │    ├─ component=node  scope=session/link/control
            │    └─ stream logger 注入 → stream 包 component=stream scope=stream
            ├─ switcher.Server
            │    ├─ component=switcher
            │    └─ 每模块 module=server/registry/router/context/presence
            └─ stream.Stream（独立使用时也可直接使用 logging.Logger）
```

`link`、`wire`、`packet`、`internal/framing`、`internal/sched` 仍然**不持有 logger**：它们是纯传输/编解码/调度层，错误以 `error` 返回，由 node/switcher 决定是否记录以及记录级别。这不是遗漏，而是分层约束。

## 3. Logger API

`internal/logging` 包（实现拆分为 `logger.go`、`sampling.go`、`field.go`、`scope.go`）：

```go
type Logger struct{ *slog.Logger }

func From(base *slog.Logger) *Logger
func (l *Logger) With(args ...any) *Logger
func (l *Logger) Slog() *slog.Logger
func (l *Logger) Event(level slog.Level, event, msg string, attrs ...any)
func (l *Logger) EventContext(ctx context.Context, level slog.Level, event, msg string, attrs ...any)
```

约定：

- `Event` 负责追加 `event` 属性，并先检查 `Enabled`；调用方不要手动传 `"event", ...`。
- 需要输出“没有稳定事件名”的历史/兼容消息时，可以直接使用嵌入的 `Info/Warn/Debug/Error` 方法，但新代码应优先使用 `Event`。
- `With` 返回新的 `*logging.Logger`，保留级别过滤器和所有 base attrs；`Slog()` 用于与仍接收 `*slog.Logger` 的 API（如 `stream.SetLogger`）对接。
- `From(nil)` 回退到 `slog.Default()`；这与原有 node/stream 的默认行为一致。

### 模块级别

```go
lv := logging.NewLevelVar(slog.LevelInfo)
logger := logging.NewModuleLogger(base, lv, "router") // module=router
lv.Set(slog.LevelDebug)                              // 运行期调整
```

- `NewModuleLogger` 在 base handler 之上包一层 `levelHandler`；base handler 自己的级别仍然生效（模块级别只能收紧/放宽到 base 允许的范围内）。
- `NewLevelVars(map[string]slog.Level)` 用于 switcher 的多模块配置；`Server.SetLogLevel`/`LogLevel` 继续操作这些 `LevelVar`。
- node 目前不引入 per-module 配置：仍通过调用方传入的 `slog.LevelVar` 控制 Debug。后续如需要，可复用同一套 `levelHandler`，不必再写第二份。

## 4. 事件与字段

### 4.1 事件目录仍属于各包

`logging` 包**不定义全局事件枚举**。原因：

- node 和 switcher 的事件语义不同（例如 `late_ack`、`invariant_violation`）；
- 事件名是各包的领域契约，集中到一个枚举会让两个无关模块耦合；
- 各包已有稳定的 `node/event.go` / `switcher/event.go` / `stream/event.go`。

`logging.Logger.Event` 接收 `string`，因此各包可以保留自己的 `eventName`/`Event` 类型，调用时转换即可。

### 4.2 项目级公共字段

| 字段 | 来源 | 说明 |
|---|---|---|
| `component` | node/switcher/stream | `node` / `switcher` / `stream`，解决同进程命名空间 |
| `module` | 各包 | 组件内子模块；node 为 session/node/dispatcher/...，switcher 为 server/registry/... |
| `scope` | node | `session` / `link` / `control` / `stream`；switcher 可省略 |
| `event` | `logging.Logger.Event` | 稳定事件名 |
| `link_id` / `epoch` | node | 物理连接 ID / 连接代数 |
| `ctx_id` | switcher | 服务端连接 ID |
| `domain` / `ip` | 两端 | 节点身份；`ip` 是虚拟 IP（数字） |
| `remote_ip` | switcher | 真实对端 IP 字符串；node 不使用这个语义 |
| `sid` / `stream_index` | node/stream | 流身份 |
| `suppressed` | 采样行 | 上次输出以来被抑制的同类事件数 |

字段类型/单位约定：

- 虚拟 IP 用 `uint16`（JSON number），真实 IP 用字符串；
- 时间度量统一用 `*_ms`（int64）；保留 switcher 既有 `duration`（JSON 纳秒）作为兼容字段，新字段不再使用裸 `duration`；
- `error` 统一用 error 对象或截断后的字符串，不要拼接进 `msg`；
- 客户端可控字符串统一经 `logging.Field`（64B + 控制字符替换）。
- `component` 是新增字段，不替代 `module`；查询应按 `component + module + event` 组合。

### 4.3 各包接入状态

| 包 | logger 所有权 | 事件 | 采样 | 备注 |
|---|---|---|---|---|
| `node` | `Node`/`connManager`/`presenceState` 持有 `*logging.Logger` | `node/event.go` | `logging.Gate` | `component=node`；stream 子 logger 注入 stream 包 |
| `switcher` | `Server` 及各组件持有 `*logging.Logger` | `switcher/event.go` | `logging.Gate` + `logging.KeyedSampler` | `component=switcher`；模块级别可调 |
| `stream` | `Stream`/`ackTracker` 持有 `*logging.Logger` | `stream/event.go` | `logging.Gate`（丢弃/ack） | `component=stream`；`SetLogger(*slog.Logger)` 公共 API 不变 |
| `link`/`wire`/`packet`/`internal` | 无 | 无 | 无 | 只返回 error；由上层分类和记录 |

## 5. 采样与安全

### 5.1 Gate

```go
var gate logging.Gate
if ok, suppressed := gate.Allow(time.Now(), time.Second); ok {
    logger.Event(slog.LevelWarn, "protocol_violation", "unknown cmd",
        "suppressed", suppressed, "cmd", ...)
}
```

- `Gate` 零值可用；首次事件必出，窗口内抑制并计数。
- 每个 Node/连接/事件类型使用独立 Gate；不要在全局共享一个 Gate，否则一个连接会抑制另一个连接的告警。
- 先检查 `Logger.Enabled(level)` 再更新 Gate 的地方，必须明确：关闭级别时 Gate 不累积。对需要“关闭日志也能计数”的路径，应使用独立 atomic 计数器，而不是依赖 Gate。

### 5.2 KeyedSampler

```go
sampler := logging.NewKeyedSampler(1.0/10.0, 1, 4096, 10*time.Minute)
if ok, suppressed := sampler.Allow("auth:"+ip+":"+reason, time.Now()); ok { ... }
```

- 用于准入/订阅等“连接还没有自己的 Gate”的场景。
- 有 TTL 和最大条目数；攻击者控制的 IP/域名不能无界增长内存。
- 每个采样行应带 `suppressed`。

### 5.3 Field

```go
attrs = append(attrs, "domain", logging.Field(domain))
```

- 64B 截断 + 控制字符替换；标准 Text/JSON handler 的转义仍然保留。
- 只处理字符串；对端可控的 `error` 字符串需要调用方另行截断，或使用自定义 `slog.LogValuer`。
- 不要记录 payload、密码、PSK。

## 6. 接入规则

新增/修改日志时：

1. 先确定事件属于哪个包、哪个 `component`/`scope`/`module`；使用该包的 `event.go` 常量，不要写裸字符串。
2. 新代码使用 `logging.Logger.Event`，让 shared logger 统一加 `event`；不要手动拼 `"event", ...`。
3. 对端可按包/按流/按连接触发的路径必须使用 `Gate` 或 `KeyedSampler`，并输出 `suppressed`。
4. 客户端可控字符串用 `logging.Field`。
5. 不要新增包级 `logField`/`logGate`/`keyedSampler` 副本；原语只在 `internal/logging` 维护。
6. 生命周期/Error 事件不采样；Debug 逐流/逐包事件要评估打开后的量级，必要时用 `Trace` 而非日志。
7. 更新对应事件目录（`docs/node_logging_zh.md` / `docs/logging_zh.md`）和测试；事件表与代码常量应保持一致。

## 7. 公共 API 与默认值

- `switcher.NewServer(password, logger, logCfg)`：`logger == nil` 回退 `slog.Default()`；`logCfg == nil` 用 `DefaultLogConfig()`；`LogConfig{}` 零值不是默认值。
- `node.Session.SetLogger(l)` / `node.Node.SetLogger(l)`：`nil` 为 no-op；应在 `Serve` 前调用。`Session` 会在每次重连新建 Node 时重新注入。
- `stream.Stream.SetLogger(l)`：`nil` 为 no-op；独立使用时默认 `slog.Default()`。
- 要彻底关闭库日志，传入 `slog.New(slog.DiscardHandler)`；`nil` 不表示关闭。

## 8. 测试

- `internal/logging` 单测覆盖 Gate/KeyedSampler/Field/LevelVar/Event 级别过滤与 base attrs 保留。
- node/switcher/stream 各自保留事件级测试：断言 `event`、关键字段、级别和采样行为，不断言消息文本。
- 新增/调整日志原语时，只改 `internal/logging` 与其单测；不要在业务包里复制第三份实现。
