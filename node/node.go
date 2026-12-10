package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/internal/sched"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/flex/v4/wire"
)

var (
	ErrSidIsAttached = errors.New("sid is attached")
	ErrWriterIsNil   = errors.New("writer is nil")
	ErrNodeIsStopped = errors.New("node is stopped")
	ErrRepeatRun     = errors.New("repeat run detected")

	// errNodeClosed 结束 Node 关闭时仍在等待控制面应答的请求。
	// 不导出：Session 的 ctx 接口会在看到该错误后等待下一代连接重试，
	// fail-fast 接口仍沿用原有错误面。
	errNodeClosed = errors.New("node closed")
)

var (
	DefaultHeartbeatInterval = time.Second * 15

	// nextLinkID gives every Node a process-local identity. A Node owns exactly
	// one physical link; logs from the link and from its streams carry this id
	// so they can be correlated after a reconnect.
	nextLinkID atomic.Uint64
)

// nodeStopSummary is captured before Node.Close tears down streams/listeners,
// so session-level offline records can report the same end-of-link counters as
// the link-level node_stopped record.
type nodeStopSummary struct {
	Reason    string
	Uptime    time.Duration
	BytesIn   int64
	BytesOut  int64
	Streams   int
	Listeners int
}

type FlowConfig struct {
	Bandwidth     int64 // bytes per second
	RTT           time.Duration
	MaxWindowSize int32
}

type Node struct {
	lnk *link.Link

	dispatcher *Dispatcher
	heartbeat  *Heartbeat
	listenHub  *ListenHub
	dialer     *Dialer
	pinger     *Pinger
	watcher    *Watcher
	streamHub  *StreamHub
	logger     *logging.Logger

	network  string
	domainMu sync.RWMutex
	domain   string
	ip       uint16

	// linkID is assigned at construction and is immutable. epoch is assigned
	// when a Session installs the Node; both are log correlation fields.
	linkID uint64
	epoch  uint64

	done      chan struct{}
	onceClose sync.Once

	closeReasonMu sync.Mutex
	closeReason   string

	stopMu      sync.Mutex
	stopSummary nodeStopSummary

	startedAt time.Time
	trace     *Trace
	failures  FailureStats

	writtenDataSize atomic.Int64
	readDataSize    atomic.Int64

	flowConfig FlowConfig
}

type NodeInfo struct {
	Domain       string `json:"domain"`
	IP           uint16 `json:"ip"`
	Network      string `json:"network"`
	Uptime       int64  `json:"uptime_seconds"`
	BytesRead    int64  `json:"bytes_read"`
	BytesWritten int64  `json:"bytes_written"`
}

type ListenerInfo struct {
	Port uint16 `json:"port"`
	Addr string `json:"addr"`
}

func New(conn packet.Conn) *Node {
	// 端口范围是合法常量，error 只会来自非法范围，此处可安全忽略
	n, _ := NewWithOptions(conn, 1000, 0xFFFF, DefaultHeartbeatInterval)
	return n
}

// NewWithOptions 创建 Node，并允许自定义虚拟端口分配范围与心跳间隔。
// 端口范围非法（portMin > portMax）时返回 idpool.ErrInvalidRange。
func NewWithOptions(conn packet.Conn, portMin, portMax uint16, heartbeatInterval time.Duration) (*Node, error) {
	return newWithConfig(conn, portMin, portMax, heartbeatInterval, sched.DefaultSchedulerConfig())
}

// newWithConfig is the internal constructor used by NewWithOptions (direct,
// plaintext mode). Session and Connect build a secure link themselves and call
// newNodeWithLink.
func newWithConfig(conn packet.Conn, portMin, portMax uint16, heartbeatInterval time.Duration, cfg sched.SchedulerConfig) (*Node, error) {
	var lnk *link.Link
	if conn != nil {
		lnk = link.NewDirectWithConfig(transportFor(conn), link.Config{
			Scheduler:  cfg,
			LegacyWire: true,
		})
	}
	return newNodeWithLink(lnk, portMin, portMax, heartbeatInterval)
}

// NewFromLink creates a Node around an already-established link (secure or
// direct). It is primarily useful for tests and advanced integrations that
// perform the handshake themselves.
func NewFromLink(lnk *link.Link) *Node {
	n, _ := newNodeWithLink(lnk, 1000, 0xFFFF, DefaultHeartbeatInterval)
	return n
}

// pinger 与 watcher 各自使用独立端口域，与 shared 域（dial/listen/stream）
// 分离，避免与流的本地端口争用。
const (
	pingPortMin, pingPortMax   uint16 = 1, 0xFFFF
	watchPortMin, watchPortMax uint16 = 1, 0xFFFF
)

func newNodeWithLink(lnk *link.Link, portMin, portMax uint16, heartbeatInterval time.Duration) (*Node, error) {
	sharedPorts, err := idpool.New(portMin, portMax)
	if err != nil {
		return nil, err
	}
	// ping/watch 的端口域固定为 1..0xFFFF，idpool.New 不会失败。
	pingPorts, _ := idpool.New(pingPortMin, pingPortMax)
	watchPorts, _ := idpool.New(watchPortMin, watchPortMax)

	node := &Node{
		lnk:       lnk,
		done:      make(chan struct{}),
		logger:    logging.From(slog.Default()),
		linkID:    nextLinkID.Add(1),
		startedAt: time.Now(),
	}

	// 构造顺序即依赖顺序：dispatcher 把其余组件的 handler 注册进命令表，
	// 因此必须最后构造。
	node.listenHub = newListenHub(node, sharedPorts)
	node.dialer = newDialer(node, sharedPorts)
	node.pinger = newPinger(node, pingPorts)
	node.watcher = newWatcher(node, watchPorts)
	node.streamHub = newStreamHub(node, sharedPorts)
	node.heartbeat = newHeartbeat(node, heartbeatInterval, node.probeSwitcher)
	node.dispatcher = newDispatcher(node)

	return node, nil
}

// probeSwitcher 是心跳探活回调：经 pinger 测量到中转节点的 RTT。
// 心跳在 ticker 触发后才执行，此时 node.heartbeat 必然已经赋值。
func (node *Node) probeSwitcher() error {
	rtt, err := node.PingDomain("", time.Second*2)
	if err == nil {
		node.heartbeat.setLastRTT(rtt)
	}
	return err
}

// transportFor returns the shared framing view of a packet.Conn.
func transportFor(conn packet.Conn) link.Transport {
	if lt, ok := conn.(link.Transport); ok {
		return lt
	}
	return link.NewPacketTransport(conn)
}

// SetNetwork 设置网络类型标识。仅应在 Serve 之前调用。
func (node *Node) SetNetwork(n string) { node.network = n }
func (node *Node) GetNetwork() string  { return node.network }

// SetDomain 设置节点域名。推荐在 Serve 之前调用；运行期间修改会破坏路由身份。
// 域名读取与日志记录使用 RWMutex 保护，避免与调试/测试中的运行期修改产生数据竞争。
func (node *Node) SetDomain(domain string) {
	node.domainMu.Lock()
	node.domain = domain
	node.domainMu.Unlock()
}

func (node *Node) GetDomain() string {
	node.domainMu.RLock()
	defer node.domainMu.RUnlock()
	return node.domain
}

// SetIP 设置节点虚拟 IP。仅应在 Serve 之前调用，运行期间修改会破坏路由身份。
func (node *Node) SetIP(ip uint16) { node.ip = ip }
func (node *Node) GetIP() uint16   { return node.ip }

// Link returns the node's link. Exposed for advanced integrations and tests.
func (node *Node) Link() *link.Link { return node.lnk }

// SetLogger 设置节点日志器。各组件经 host 指针惰性读取，调用后即对全组件生效；
// 新建的 stream 也会继承该 logger（带 scope=stream、link_id、sid 等字段）。
// 仅应在 Serve 之前调用。
func (node *Node) SetLogger(l *slog.Logger) {
	if l != nil {
		node.logger = logging.From(l)
	}
}
func (node *Node) GetReadWriteSize() (read, written int64) {
	return node.readDataSize.Load(), node.writtenDataSize.Load()
}

func (node *Node) GetInfo() *NodeInfo {
	read, written := node.GetReadWriteSize()
	return &NodeInfo{
		Domain:       node.GetDomain(),
		IP:           node.GetIP(),
		Network:      node.GetNetwork(),
		Uptime:       int64(time.Since(node.startedAt).Seconds()),
		BytesRead:    read,
		BytesWritten: written,
	}
}

func (node *Node) GetListeners() []ListenerInfo {
	listeners := node.listenHub.getActiveListeners()
	infos := make([]ListenerInfo, 0, len(listeners))
	for _, l := range listeners {
		infos = append(infos, ListenerInfo{
			Port: l.port,
			Addr: l.str,
		})
	}
	return infos
}

func (node *Node) SetFlowConfig(cfg FlowConfig) {
	node.flowConfig = cfg
}

func (node *Node) getWindowSize() int32 {
	if node.flowConfig.MaxWindowSize > 0 {
		return node.flowConfig.MaxWindowSize
	}
	if node.flowConfig.Bandwidth > 0 && node.flowConfig.RTT > 0 {
		bdp := node.flowConfig.Bandwidth * int64(node.flowConfig.RTT) / int64(time.Second)
		return int32(bdp)
	}
	return 0 // uses default in stream package
}

// effectiveWindowSize 返回本端实际使用的流控窗口：未配置时取默认值，
// 并钳制到协议硬上限。Dial 请求必须携带该确定值，而不是 0——
// 否则双方对"0 的含义"理解不一致（本地默认 vs 对端默认）会导致窗口不对称，
// 接收端缓冲上限小于发送端窗口时会误触发溢出保护。
func (node *Node) effectiveWindowSize() int32 {
	w := node.getWindowSize()
	if w <= 0 {
		w = stream.DefaultWindowSize
	}
	if w > stream.MaxWindowSize {
		w = stream.MaxWindowSize
	}
	return w
}

//
// 面向用户的转发方法：底层能力由 listenHub/dialer/pinger/streamHub 提供
//

// Listen 在虚拟端口上监听，返回标准 net.Listener。
// Accept 得到的连接是 *stream.Stream，实现了 net.Conn。
func (node *Node) Listen(port uint16) (net.Listener, error) {
	return node.listenHub.Listen(port)
}

// Dial 通过 "domain:port" 或 "ip:port" 地址创建虚拟流。
// "local"/"localhost" 表示本节点。
func (node *Node) Dial(addr string) (*stream.Stream, error) {
	return node.dialer.Dial(addr)
}

// dialContext 是 Dial 的 ctx 版本，供 Session 的重试内核使用：ctx 同时约束
// OpenStream 应答等待，取消后本地端口会被释放，迟到 ACK 由 dialer 回收。
func (node *Node) dialContext(ctx context.Context, addr string) (*stream.Stream, error) {
	return node.dialer.dialContext(ctx, addr)
}

// DialDomain 通过域名创建虚拟流。
func (node *Node) DialDomain(domain string, port uint16) (*stream.Stream, error) {
	return node.dialer.DialDomain(domain, port)
}

// DialIP 通过虚拟 IP 创建虚拟流。
func (node *Node) DialIP(ip, port uint16) (*stream.Stream, error) {
	return node.dialer.DialIP(ip, port)
}

// SetDialTimeout 设置 Dial 等待应答的超时时间。
func (node *Node) SetDialTimeout(timeout time.Duration) {
	node.dialer.SetDialTimeout(timeout)
}

// SetDetachRetention 设置流完全关闭后的滞留时长：滞留期内流仍可按 SID 寻址，
// 用于消化晚到的包；设为 0 表示立即清理。仅应在 Serve 之前调用。
// 滞留期只影响资源清理与 closedStates 历史写入时机，
// 不影响 Trace.StreamClosed 的触发时机（detach 时即触发）。
func (node *Node) SetDetachRetention(d time.Duration) {
	node.streamHub.detachRetention = d
}

// PingDomain 对指定节点进行连通性测试并返回 RTT。domain 为空时返回到中转节点的 RTT。
func (node *Node) PingDomain(domain string, timeout time.Duration) (time.Duration, error) {
	return node.pinger.PingDomain(domain, timeout)
}

// pingDomainContext 是 PingDomain 的 ctx 版本，供 Session 的重试内核使用。
func (node *Node) pingDomainContext(ctx context.Context, domain string, timeout time.Duration) (time.Duration, error) {
	return node.pinger.pingDomainContext(ctx, domain, timeout)
}

// Watch 订阅一组 named node 的上下线状态，返回这些节点的当前状态快照。
// 订阅生效后，后续状态迁移通过 SetPresenceHandler 注册的回调实时推送；
// 快照与推送在 switcher 侧原子衔接，不存在中间空洞。
// 通知仅为信息告知，协议栈不会对 offline 节点做任何自动动作（如关闭 stream、
// 取消 Dial），需要 fail-fast 语义的应用可在回调中自行组合。
func (node *Node) Watch(timeout time.Duration, domains ...string) ([]packet.PresenceState, error) {
	return node.watcher.Watch(timeout, domains...)
}

// Unwatch 取消对一组 named node 的状态订阅。
func (node *Node) Unwatch(timeout time.Duration, domains ...string) error {
	return node.watcher.Unwatch(timeout, domains...)
}

// SetPresenceHandler 设置 presence 事件回调，可在运行期间替换。
// 回调在 dispatcher 的 cmd goroutine 中同步执行，不得阻塞。
func (node *Node) SetPresenceHandler(fn func(packet.PresenceEvent)) {
	node.watcher.SetHandler(fn)
}

// GetPresence 返回指定域名的本地 presence 状态副本。
// 副本由 Watch 快照与后续事件增量维护；未订阅或已 Unwatch 的域名返回 ok=false。
func (node *Node) GetPresence(domain string) (packet.PresenceState, bool) {
	return node.watcher.view.get(domain)
}

// ListPresence 返回本地 presence 状态副本的全集。
func (node *Node) ListPresence() []packet.PresenceState {
	return node.watcher.view.list()
}

// GetStreamStates 返回当前所有活跃流的状态快照。
func (node *Node) GetStreamStates() []*stream.State {
	return node.streamHub.GetStreamStates()
}

// GetClosedStates 增量拉取已关闭流的状态快照（环形缓冲区，最多保留最近 1024 条）。
// pos 为上次拉取返回的 nextPos（首次传 0），返回新增的状态与新的 nextPos。
// 写入速度过快导致旧记录被覆盖时，会从最早可用的记录开始返回，调用方可通过
// nextPos 的跳变感知中间存在缺口。
func (node *Node) GetClosedStates(pos int64) ([]*stream.State, int64) {
	return node.streamHub.GetClosedStates(pos)
}

// CloseStream 按 State.Index 关闭一条活跃流（手动关闭，CloseReason 记为 "manual"）。
// 找不到返回 false。关闭通过 CloseRead+CloseWrite 完成，走正常协议关闭流程。
func (node *Node) CloseStream(index int32) bool {
	return node.streamHub.closeStreamByIndex(index)
}

// Serve 启动节点的读循环、分发与心跳，阻塞直到连接断开或 Close 被调用。
//
// 读循环直接处理来自网络的不可信字节，必须对输入驱动的 panic 兜底，
// 否则一条畸形连接即可打崩进程。recover 只覆盖 Serve 所在的 goroutine
// （读循环与调用栈上的 handler）；dispatcher/heartbeat 等派生 goroutine
// 中的 panic 不在覆盖范围内，仍应作为 bug 暴露。
func (node *Node) Serve() (err error) {
	if err = node.dispatcher.start(); err != nil {
		return err
	}
	defer node.Close()
	defer func() { node.logStop(err) }()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("node: recovered from panic: %v", r)
			node.setCloseReason("panic")
			node.logAt(slog.LevelError, logging.ScopeLink, moduleNode, evPanicRecovered,
				"panic recovered in Node.Serve", "panic", r, "stack", string(debug.Stack()))
		}
	}()

	node.logAt(slog.LevelInfo, logging.ScopeLink, moduleNode, evNodeStarted, "node started")

	go node.dispatcher.processCmdChan()
	go node.dispatcher.processDataChan()

	ticker := time.NewTicker(node.heartbeat.interval)
	defer ticker.Stop()
	go node.heartbeat.run(ticker, node.done, func() { node.closeWithReason("heartbeat_failed") })

	return node.readLoop()
}

// logStop records the link-level end of a Node. It runs before the deferred
// Close, so stream/listener counts and byte counters are still meaningful.
func (node *Node) logStop(err error) {
	reason, level := nodeStopReason(node, err)
	read, written := node.GetReadWriteSize()
	summary := nodeStopSummary{
		Reason:    reason,
		Uptime:    time.Since(node.startedAt),
		BytesIn:   read,
		BytesOut:  written,
		Streams:   node.activeStreamCount(),
		Listeners: len(node.GetListeners()),
	}
	node.setStopSummary(summary)
	attrs := []any{
		"reason", summary.Reason,
		"uptime_ms", summary.Uptime.Milliseconds(),
		"bytes_in", summary.BytesIn,
		"bytes_out", summary.BytesOut,
		"streams", summary.Streams,
		"listeners", summary.Listeners,
	}
	if err != nil && level >= slog.LevelWarn {
		attrs = append(attrs, "error", err)
	}
	node.logAt(level, logging.ScopeLink, moduleNode, evNodeStopped, "node stopped", attrs...)
}

func (node *Node) setStopSummary(s nodeStopSummary) {
	node.stopMu.Lock()
	node.stopSummary = s
	node.stopMu.Unlock()
}

func (node *Node) lastStopSummary() (nodeStopSummary, bool) {
	node.stopMu.Lock()
	defer node.stopMu.Unlock()
	return node.stopSummary, node.stopSummary.Reason != ""
}

func (node *Node) closeWithReason(reason string) error {
	node.setCloseReason(reason)
	return node.Close()
}

func (node *Node) setCloseReason(reason string) {
	if reason == "" {
		return
	}
	node.closeReasonMu.Lock()
	if node.closeReason == "" {
		node.closeReason = reason
	}
	node.closeReasonMu.Unlock()
}

func (node *Node) getCloseReason() string {
	node.closeReasonMu.Lock()
	defer node.closeReasonMu.Unlock()
	return node.closeReason
}

func (node *Node) Close() error {
	node.onceClose.Do(func() {
		node.setCloseReason("node_closed")
		// 1. 广播关闭信号，通知 Heartbeat 等 goroutine 退出
		close(node.done)

		// 2. 停止 Dispatcher，不再接受新的 dispatch
		node.dispatcher.stop()

		// 3. 结束所有在途控制面请求，避免 Dial/Ping/Watch 挂到各自超时。
		//    Session 的 ctx 接口据此立即感知断线并等待下一次重连。
		node.dialer.pending.CloseAll(errNodeClosed)
		node.pinger.pending.CloseAll(errNodeClosed)
		node.watcher.pending.CloseAll(errNodeClosed)

		// 4. 关闭所有 Listener，解除阻塞在 Accept() 上的 goroutine
		node.listenHub.closeAllListeners()

		// 5. 关闭所有活跃 Stream，释放本地资源（不走网络协商）
		node.streamHub.closeAllStreams()

		// 6. 关闭底层连接，使 readLoop 退出
		if node.lnk != nil {
			_ = node.lnk.Close()
		}
	})
	return nil
}

// WriteBuffer implements packet.Writer for compatibility with existing
// callers. New code should use SendFrame. It copies the payload, so the caller
// may PutBuffer immediately after return.
func (node *Node) WriteBuffer(pbuf *packet.Buffer) error {
	if pbuf == nil {
		return nil
	}
	cmd := wire.Cmd(pbuf.Cmd() &^ 0x80)
	class, ok := wire.ClassOf(cmd)
	if !ok {
		return fmt.Errorf("node: unknown command 0x%02x", byte(cmd))
	}
	var payload []byte
	var ackSize uint16
	if cmd == wire.Cmd(wire.AckPushStreamData) {
		ackSize = pbuf.DataACKSize()
	} else {
		payload = append([]byte(nil), pbuf.Payload...)
	}
	f, err := wire.NewFrame(
		class, cmd,
		wire.Addr{IP: pbuf.SrcIP(), Port: pbuf.SrcPort()},
		wire.Addr{IP: pbuf.DistIP(), Port: pbuf.DistPort()},
		payload, ackSize,
	)
	if err != nil {
		return err
	}
	return node.sendFrameOwned(f)
}

// SendFrame consumes f and routes it: frames addressed to this node go to the
// local dispatcher, everything else goes to the link. The payload is copied so
// callers may reuse their buffer as soon as SendFrame returns. It is the
// stream.Endpoint implementation.
func (node *Node) SendFrame(f *wire.Frame) error {
	if f == nil {
		return nil
	}
	payload := append([]byte(nil), f.Payload()...)
	nf, err := wire.NewFrame(f.Class(), f.Cmd(), f.Src(), f.Dst(), payload, f.AckSize())
	f.Release()
	if err != nil {
		return err
	}
	return node.sendFrameOwned(nf)
}

// sendFrameOwned takes ownership of f and does not copy its payload.
func (node *Node) sendFrameOwned(f *wire.Frame) error {
	if f.Dst().IP == 0 || f.Dst().IP == node.ip {
		// Local dispatch keeps the historical fire-and-forget semantics: a
		// stopped node drops the frame; callers rely on their own timeouts.
		_ = node.dispatcher.dispatchFrame(f)
		return nil
	}
	if node.lnk == nil {
		f.Release()
		return ErrWriterIsNil
	}
	node.heartbeat.Touch()
	node.writtenDataSize.Add(int64(f.PayloadSize()))
	if f.Class() == wire.ClassControl || f.Class() == wire.ClassHandshake {
		// Close/AckClose share the per-stream queue with data; sending them
		// synchronously would let the close overtake queued data.
		switch f.Cmd() {
		case wire.Cmd(wire.CmdCloseStream), wire.Cmd(wire.AckCloseStream):
			return node.lnk.SendFrame(f)
		default:
			return node.lnk.SendFrameSync(f)
		}
	}
	return node.lnk.SendFrame(f)
}

func (node *Node) readLoop() error {
	if node.lnk == nil {
		return ErrWriterIsNil
	}
	for {
		_ = node.lnk.SetReadTimeout(time.Minute * 15)
		f, err := node.lnk.ReadFrame()
		if err != nil {
			return err
		}

		node.readDataSize.Add(int64(f.PayloadSize()))

		if err := node.dispatcher.dispatchFrame(f); err != nil {
			return err
		}
	}
}
