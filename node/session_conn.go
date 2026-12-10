package node

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/internal/sched"
	"github.com/net-agent/flex/v4/link"
)

// connHooks 由 Session 装配时注入；连接生命周期只负责调用时机。
type connHooks struct {
	// configureNode 在 Node 创建后注入 Session 级配置
	// （Domain/IP/Logger/Trace/Presence）。
	configureNode func(*Node, uint16)
	// onOnline 在 Node 安装并就绪后异步调用（presence 重订阅）。
	onOnline func(*Node)
}

// connManager 管理"当前连接"的生命周期：connector、握手、退避重连、Node
// 安装与关闭、冷启动门控，以及跨重连的链路配置（调度/FrameTap/超时/日志）。
//
// 锁域：mu 保护 node、nodeChanged、firstReady 和 listeners。它们必须同锁——
// Node 的安装/关闭、监听重放与监听注册互为临界区，nodeChanged 的关闭/替换
// 也必须与 node 的读写原子完成，否则等待者会丢失或重复观测状态变更。
type connManager struct {
	connector    ConnectFunc
	connectorCtx ConnectContextFunc
	config       SessionConfig
	hooks        connHooks

	// ctx 在 Close 时取消，用于中断连接/握手阶段。
	ctx    context.Context
	cancel context.CancelFunc

	// schedMu / schedCfg 保护 link 写调度策略。
	schedMu  sync.RWMutex
	schedCfg sched.SchedulerConfig
	dialer   *link.Dialer
	frameTap atomic.Pointer[link.FrameTap]

	// connectTimeout 是冷启动阶段等待首次连接完成的最长时间（纳秒）。
	connectTimeout atomic.Int64

	mu          sync.RWMutex
	node        *Node
	nodeChanged chan struct{} // closed and replaced on every node install/clear
	listeners   *listenerSet
	firstReady  chan struct{} // closed once on first Online; never recreated

	trigger   chan struct{} // closed on first use to start connecting
	onceStart sync.Once
	onceReady sync.Once // 首次 Online 时关闭 firstReady

	done      chan struct{}
	onceClose sync.Once

	logger *logging.Logger
	trace  *Trace

	state         atomic.Int32 // SessionState，lock-free 读取
	lastErr       atomic.Value // string，最近一次错误
	reconnects    atomic.Int64 // 累计断线重连次数（Online→Connecting）
	onStateChange func(oldState, newState SessionState)

	// epoch 标记当前 Node 连接代数，presence 用它判断快照是否需要权威重置。
	epoch atomic.Uint64

	// attempts counts connection attempts for log correlation. It is not
	// reconnects: the latter only counts Online -> Connecting transitions.
	attempts atomic.Int64
}

func newConnManager(connector ConnectFunc, cfg SessionConfig) *connManager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &connManager{
		connector:   connector,
		ctx:         ctx,
		cancel:      cancel,
		config:      cfg,
		firstReady:  make(chan struct{}),
		trigger:     make(chan struct{}),
		done:        make(chan struct{}),
		nodeChanged: make(chan struct{}),
		logger:      logging.From(slog.Default()),
	}
	m.listeners = newListenerSet(m.done, m.removeListener)
	m.schedCfg = sched.DefaultSchedulerConfig()
	m.dialer = link.NewDialer(link.DialConfig{
		PSK:       cfg.Password,
		Domain:    cfg.Domain,
		Mac:       cfg.Mac,
		Scheduler: m.schedCfg,
	})
	m.connectTimeout.Store(int64(defaultConnectTimeout))
	return m
}

// enable 触发懒连接；可重复调用。
func (m *connManager) enable() {
	m.onceStart.Do(func() { close(m.trigger) })
}

// current 返回当前活跃的 Node，可能为 nil。
func (m *connManager) current() *Node {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.node
}

// setNodeLocked 更新当前 Node，并广播一次变更。
// 实现上 close 旧 channel 并换新：等待者 select 到关闭后重新读取状态，
// 不会因为"先检查后等待"的窗口丢掉一次变更。必须在 m.mu 写锁下调用。
func (m *connManager) setNodeLocked(n *Node) {
	m.node = n
	close(m.nodeChanged)
	m.nodeChanged = make(chan struct{})
}

// waitNodeContext 等待当前 Node 可用。与 waitNode 不同，它不做冷启动/Fail-fast
// 区分：未连接时一直等到下一次 Node 变更、ctx 结束或 Session 关闭。
// 返回的 Node 可能在返回后立刻断开（TOCTOU），需要原子语义的调用方应使用
// callOnNode，在 Node 断开时等待下一代重试。
func (m *connManager) waitNodeContext(ctx context.Context) (*Node, error) {
	return m.waitNodeFor(ctx, func(n *Node) bool { return n != nil })
}

// waitNodeAfter 等待 old 被替换后返回新 Node。用于 Node 在操作过程中断开：
// 只等"新一代连接"，不会把同一个旧 Node 再返回一次。
func (m *connManager) waitNodeAfter(ctx context.Context, old *Node) (*Node, error) {
	return m.waitNodeFor(ctx, func(n *Node) bool { return n != nil && n != old })
}

// waitNodeFor 是等待逻辑的唯一实现：任何一次 Node 变更都会唤醒等待者并
// 重新检查 ready，避免"先检查后等待"丢失唤醒。
func (m *connManager) waitNodeFor(ctx context.Context, ready func(*Node) bool) (*Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.enable()

	for {
		if m.stopped() {
			return nil, ErrSessionClosed
		}
		m.mu.RLock()
		n, changed := m.node, m.nodeChanged
		m.mu.RUnlock()
		if ready(n) {
			return n, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.done:
			return nil, ErrSessionClosed
		}
	}
}

func (m *connManager) epochValue() uint64 { return m.epoch.Load() }

// listen 注册一个端口监听。该监听跨重连存活，Node 重建后自动重新注册。
// 注册与 Node 安装在同一锁域内完成，避免重复注册或丢失重放。
func (m *connManager) listen(port uint16) (net.Listener, error) {
	m.enable()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listeners.add(port, m.node)
}

// removeListener 删除监听意图，并在 Node 在线时关闭底层 Listener。
func (m *connManager) removeListener(port uint16) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listeners.remove(port, m.node)
}

// waitNode 返回当前可用的 Node，必要时触发懒连接。
// 已连接时立即返回；冷启动阶段（首次连接尚未建立）阻塞等待首次连接完成，
// 超时返回 ErrSessionConnectTimeout，Session 关闭返回 ErrSessionClosed；
// 曾经连接过但当前断线（重连中）时立即返回 ErrSessionDisconnected。
func (m *connManager) waitNode() (*Node, error) {
	m.enable()

	m.mu.RLock()
	n := m.node
	firstReady := m.firstReady
	m.mu.RUnlock()
	if n != nil {
		return n, nil
	}

	select {
	case <-firstReady:
	case <-time.After(m.getConnectTimeout()):
		return nil, ErrSessionConnectTimeout
	case <-m.done:
		return nil, ErrSessionClosed
	}

	m.mu.RLock()
	n = m.node
	m.mu.RUnlock()
	if n == nil {
		// firstReady 已关闭但 node 为空：曾经连接成功，当前处于重连中
		return nil, ErrSessionDisconnected
	}
	return n, nil
}

// GetState 返回当前 Session 状态（lock-free）
func (m *connManager) getState() SessionState {
	return SessionState(m.state.Load())
}

// GetLastErr 返回最近一次错误信息
func (m *connManager) getLastErr() string {
	v := m.lastErr.Load()
	if v == nil {
		return ""
	}
	return v.(string)
}

// GetReconnectCount 返回累计断线次数（Online 后因断线回到 Connecting 的次数）。
// 首次建连失败不计入。
func (m *connManager) getReconnectCount() int64 {
	return m.reconnects.Load()
}

// OnStateChange 注册状态变更回调。必须在 Serve 之前调用。
func (m *connManager) setOnStateChange(fn func(oldState, newState SessionState)) {
	m.onStateChange = fn
}

// setState 更新状态，仅在状态实际变化时触发回调。
// 如果 err 非 nil，更新 lastErr；如果 err 为 nil，清空 lastErr。
// 必须在 m.mu 锁外调用，避免回调中调用 current() 死锁。
func (m *connManager) setState(newState SessionState, err error) {
	errText := ""
	if err != nil {
		errText = err.Error()
	}

	for {
		old := SessionState(m.state.Load())
		// SessionClosed is terminal. A late serve/attempt goroutine must never
		// move a closed session back to connecting (this is what produced the
		// spurious "reconnecting" warning after a normal Close).
		if old == SessionClosed && newState != SessionClosed {
			return
		}
		if old == newState {
			m.lastErr.Store(errText)
			return
		}
		if m.state.CompareAndSwap(int32(old), int32(newState)) {
			m.lastErr.Store(errText)
			if m.onStateChange != nil {
				m.onStateChange(old, newState)
			}
			return
		}
	}
}

func (m *connManager) setConnectTimeout(timeout time.Duration) {
	m.connectTimeout.Store(int64(timeout))
}

func (m *connManager) getConnectTimeout() time.Duration {
	return time.Duration(m.connectTimeout.Load())
}

func (m *connManager) setContextConnector(fn ConnectContextFunc) {
	m.connectorCtx = fn
}

func (m *connManager) setLogger(l *logging.Logger) {
	m.logger = l
}

func (m *connManager) setTrace(t *Trace) {
	m.trace = t
}

// setSchedulerConfig selects the link write scheduling policy used by the Node
// rebuilt after each connect/reconnect. Must be called before Serve.
func (m *connManager) setSchedulerConfig(cfg SchedulerConfig) {
	internal := cfg.toInternal()
	m.schedMu.Lock()
	m.schedCfg = internal
	m.schedMu.Unlock()
	if m.dialer != nil {
		m.dialer.SetSchedulerConfig(internal)
	}
}

// setFrameTap installs an optional plaintext frame observer on every Node
// rebuilt after a reconnect, and on the currently live Node.
func (m *connManager) setFrameTap(fn link.FrameTap) {
	if fn == nil {
		m.frameTap.Store(nil)
		// Also remove the tap from the currently live node; otherwise nil would
		// only affect nodes rebuilt after the next reconnect.
		m.mu.RLock()
		n := m.node
		m.mu.RUnlock()
		if n != nil && n.Link() != nil {
			n.Link().SetFrameTap(nil)
		}
		return
	}
	m.frameTap.Store(&fn)
	m.mu.RLock()
	n := m.node
	m.mu.RUnlock()
	if n != nil {
		n.Link().SetFrameTap(fn)
	}
}

// serve 是 Session.Serve 的实现：重连循环 + Node 安装/关闭。
// 状态流转与用户可见语义见 Session.Serve。
// 重连退避：从 initialBackoff 开始翻倍，封顶 maxBackoff。
const (
	initialBackoff = time.Second
	maxBackoff     = 30 * time.Second
)

// serve 是 Session.Serve 的实现：等待首次使用触发，然后循环执行一次次的
// 连接尝试。单次尝试的全部临时状态（conn/lnk/ip/node）由 connAttempt 持有，
// 状态流转与用户可见语义见 Session.Serve。
func (m *connManager) serve() error {
	if m.stopped() {
		return nil
	}
	m.setState(SessionIdle, nil) // ★ 已进入 Serve loop，等待首次触发
	m.logAt(slog.LevelInfo, logging.ScopeSession, moduleSession, evSessionStarted, "session started",
		"connect_timeout_ms", m.getConnectTimeout().Milliseconds(),
		"backoff_initial_ms", initialBackoff.Milliseconds(),
		"backoff_max_ms", maxBackoff.Milliseconds())

	// 等待首次使用触发
	select {
	case <-m.trigger:
	case <-m.done:
		return nil
	}

	m.setState(SessionConnecting, nil) // ★ 触发连接：Idle → Connecting

	backoff := initialBackoff
	for {
		attempt := &connAttempt{m: m, backoff: backoff}
		next, stop := attempt.run()
		if stop {
			return nil
		}
		backoff = next
	}
}

// stopped 报告 Session 是否已关闭。
func (m *connManager) stopped() bool {
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

// serveNode 在 conn.mu 下安装 Node、重放监听，然后运行到断线。
// 返回 false 表示 Session 已关闭（安装前或运行期间），调用方负责关闭 node。
func (m *connManager) serveNode(node *Node, attempt int64, started time.Time) bool {
	// 安装 node 与 Close 必须在同一临界区判定：
	// 否则 Close 后仍可能装入一个无人关闭的 Node，直到对端断线才释放。
	m.mu.Lock()
	select {
	case <-m.done:
		m.mu.Unlock()
		return false
	default:
	}
	// 新连接代数：下一次快照应用走权威重置路径
	m.epoch.Add(1)
	node.epoch = m.epoch.Load()
	m.listeners.attachAll(node)
	// 在解锁前广播，保证等待者拿到 Node 时监听已重放完毕。
	m.setNodeLocked(node)
	m.mu.Unlock()

	// Close may race with installation: it can close the Node between the
	// unlock above and the first use below. Do not announce Online (or start a
	// read loop) for a session that is already closing.
	if m.stopped() {
		return false
	}

	m.setState(SessionOnline, nil) // ★ 触发回调：Connecting → Online
	m.onceReady.Do(func() { close(m.firstReady) })

	node.logAt(slog.LevelInfo, logging.ScopeSession, moduleSession, evSessionOnline, "session online",
		"attempt", attempt,
		"elapsed_ms", time.Since(started).Milliseconds(),
		"reconnects", m.reconnects.Load())

	if m.hooks.onOnline != nil {
		go m.hooks.onOnline(node)
	}

	serveErr := node.Serve() // 阻塞直到断线

	m.mu.Lock()
	m.setNodeLocked(nil)
	m.mu.Unlock()

	// Close() 会先关闭 done，再关闭 Node；因此主动关闭时这里应静默退出，
	// 不能增加 reconnect 计数、迁移状态或打印“断线重连”。
	if m.stopped() {
		return false
	}

	m.reconnects.Add(1)
	m.setState(SessionConnecting, serveErr) // ★ 触发回调：Online → Connecting
	if m.stopped() {
		return false
	}

	reason, level := nodeStopReason(node, serveErr)
	summary, hasSummary := node.lastStopSummary()
	if hasSummary && summary.Reason != "" {
		reason = summary.Reason
	}
	info := node.GetInfo()
	attrs := []any{
		"reason", reason,
		"duration_ms", time.Since(node.startedAt).Milliseconds(),
		"bytes_in", info.BytesRead,
		"bytes_out", info.BytesWritten,
		"streams", node.activeStreamCount(),
		"listeners", len(node.GetListeners()),
	}
	if hasSummary {
		attrs = []any{
			"reason", reason,
			"duration_ms", summary.Uptime.Milliseconds(),
			"bytes_in", summary.BytesIn,
			"bytes_out", summary.BytesOut,
			"streams", summary.Streams,
			"listeners", summary.Listeners,
		}
	}
	if serveErr != nil && level >= slog.LevelWarn {
		attrs = append(attrs, "error", serveErr)
	}
	node.logAt(level, logging.ScopeSession, moduleSession, evSessionOffline, "node disconnected", attrs...)
	return true
}

func (m *connManager) close() error {
	m.onceClose.Do(func() {
		m.cancel() // 中断连接/握手阶段
		close(m.done)
		m.mu.Lock()
		node := m.node
		var streams, listeners int
		if node != nil {
			streams = node.activeStreamCount()
			listeners = len(node.GetListeners())
			node.setCloseReason("session_closed")
			node.Close()
			m.setNodeLocked(nil)
		}
		m.mu.Unlock()
		m.setState(SessionClosed, nil) // ★ 触发回调

		attrs := []any{
			"reason", "session_closed",
			"reconnects", m.reconnects.Load(),
		}
		if node != nil {
			attrs = append(attrs,
				"uptime_ms", time.Since(node.startedAt).Milliseconds(),
				"streams", streams,
				"listeners", listeners)
			node.logAt(slog.LevelInfo, logging.ScopeSession, moduleSession, evSessionClosed, "session closed", attrs...)
		} else {
			m.logAt(slog.LevelInfo, logging.ScopeSession, moduleSession, evSessionClosed, "session closed", attrs...)
		}
	})
	return nil
}
