package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/sched"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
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
// 锁域：mu 保护 node、ready、firstReady 和 listeners。这四者必须同锁——
// Node 的安装/关闭、监听重放与监听注册互为临界区。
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

	mu         sync.RWMutex
	node       *Node
	listeners  *listenerSet
	ready      chan struct{} // closed when node is ready; recreated each reconnect
	firstReady chan struct{} // closed once on first Online; never recreated

	trigger   chan struct{} // closed on first use to start connecting
	onceStart sync.Once
	onceReady sync.Once // 首次 Online 时关闭 firstReady

	done      chan struct{}
	onceClose sync.Once

	logger *slog.Logger
	trace  *Trace

	state         atomic.Int32 // SessionState，lock-free 读取
	lastErr       atomic.Value // string，最近一次错误
	reconnects    atomic.Int64 // 累计断线重连次数（Online→Connecting）
	onStateChange func(oldState, newState SessionState)

	// epoch 标记当前 Node 连接代数，presence 用它判断快照是否需要权威重置。
	epoch atomic.Uint64
}

func newConnManager(connector ConnectFunc, cfg SessionConfig) *connManager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &connManager{
		connector:  connector,
		ctx:        ctx,
		cancel:     cancel,
		config:     cfg,
		ready:      make(chan struct{}),
		firstReady: make(chan struct{}),
		trigger:    make(chan struct{}),
		done:       make(chan struct{}),
		logger:     slog.Default(),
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

// WaitReady 阻塞等待 Node 就绪（已连接）。可用于在 Dial 前等待重连完成。
func (m *connManager) waitReady(timeout time.Duration) error {
	m.mu.RLock()
	if m.node != nil {
		m.mu.RUnlock()
		return nil
	}
	ready := m.ready
	m.mu.RUnlock()

	select {
	case <-ready:
		return nil
	case <-time.After(timeout):
		return ErrSessionDisconnected
	case <-m.done:
		return ErrSessionClosed
	}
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
	if err != nil {
		m.lastErr.Store(err.Error())
	} else {
		m.lastErr.Store("")
	}

	old := SessionState(m.state.Swap(int32(newState)))
	if old != newState && m.onStateChange != nil {
		m.onStateChange(old, newState)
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

func (m *connManager) setLogger(l *slog.Logger) {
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
func (m *connManager) serve() error {
	m.setState(SessionIdle, nil) // ★ 已进入 Serve loop，等待首次触发

	// 等待首次使用触发
	select {
	case <-m.trigger:
	case <-m.done:
		return nil
	}

	m.setState(SessionConnecting, nil) // ★ 触发连接：Idle → Connecting

	backoff := time.Second

	for {
		select {
		case <-m.done:
			return nil
		default:
		}

		var (
			conn packet.Conn
			err  error
		)
		if m.connectorCtx != nil {
			conn, err = m.connectorCtx(m.ctx)
		} else {
			conn, err = m.connector()
		}
		if err == nil && conn == nil {
			err = errors.New("connector returned nil connection")
		}
		if err != nil {
			if m.ctx.Err() != nil {
				// Close 取消了正在进行的连接，属于正常退出
				return nil
			}
			m.logger.Warn("connect failed", "error", err, "retry_in", backoff)
			m.setState(SessionConnecting, err) // 状态不变，仅更新 lastErr
			select {
			case <-m.done:
				return nil
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		// 连接建立后，若 Close 已发生则不得继续占用该连接
		select {
		case <-m.done:
			conn.Close()
			return nil
		default:
		}

		// 握手是可能阻塞 10s 的 IO：用 watcher 在 Close 时主动关连接，
		// 使 Dial 立即返回，而不是让 Serve 卡到握手超时。
		handshakeDone := make(chan struct{})
		go func() {
			select {
			case <-m.done:
				conn.Close()
			case <-handshakeDone:
			}
		}()
		lnk, ip, err := m.dialer.Dial(transportFor(conn))
		close(handshakeDone)
		if err != nil {
			conn.Close()
			if m.ctx.Err() != nil {
				return nil
			}
			m.logger.Warn("handshake failed", "error", err, "retry_in", backoff)
			m.setState(SessionConnecting, err) // 状态不变，仅更新 lastErr
			select {
			case <-m.done:
				return nil
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		node, err := newNodeWithLink(lnk, 1000, 0xFFFF, DefaultHeartbeatInterval)
		if err != nil {
			conn.Close()
			m.logger.Warn("create node failed", "error", err)
			select {
			case <-m.done:
				return nil
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		if p := m.frameTap.Load(); p != nil {
			node.Link().SetFrameTap(*p)
		}
		m.hooks.configureNode(node, ip)

		backoff = time.Second // 连接成功，重置退避

		// 安装 node 与 Close 必须在同一临界区判定：
		// 否则 Close 后仍可能装入一个无人关闭的 Node，直到对端断线才释放。
		m.mu.Lock()
		select {
		case <-m.done:
			m.mu.Unlock()
			node.Close()
			return nil
		default:
		}
		m.node = node
		// 新连接代数：下一次快照应用走权威重置路径
		m.epoch.Add(1)
		m.listeners.attachAll(node, m.logger)
		ready := m.ready
		m.mu.Unlock()

		m.setState(SessionOnline, nil) // ★ 触发回调：Connecting → Online
		close(ready)                   // 状态就绪后再唤醒等待者，保证 WaitReady 返回时已 Online
		m.onceReady.Do(func() { close(m.firstReady) })

		if m.hooks.onOnline != nil {
			go m.hooks.onOnline(node)
		}

		serveErr := node.Serve() // 阻塞直到断线

		m.mu.Lock()
		m.node = nil
		m.ready = make(chan struct{}) // 为下一轮重连准备新的 ready channel
		m.mu.Unlock()

		m.reconnects.Add(1)
		m.setState(SessionConnecting, serveErr) // ★ 触发回调：Online → Connecting

		m.logger.Warn("node disconnected, reconnecting...", "error", serveErr)
	}
}

func (m *connManager) close() error {
	m.onceClose.Do(func() {
		m.cancel() // 中断连接/握手阶段
		close(m.done)
		m.mu.Lock()
		if m.node != nil {
			m.node.Close()
			m.node = nil
		}
		m.mu.Unlock()
		m.setState(SessionClosed, nil) // ★ 触发回调
	})
	return nil
}
