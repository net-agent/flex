package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
)

var (
	ErrSessionClosed         = errors.New("session closed")
	ErrSessionDisconnected   = errors.New("session disconnected")
	ErrSessionConnectTimeout = errors.New("session connect timeout")
)

// defaultConnectTimeout 是冷启动阶段等待首次连接完成的默认时长。
const defaultConnectTimeout = 15 * time.Second

// SessionState 表示 Session 的连接状态
type SessionState int32

const (
	SessionReady      SessionState = iota // 已创建，Serve 尚未启动
	SessionIdle                           // 已进入 Serve loop，等待首次使用触发（懒连接）
	SessionConnecting                     // 连接中 / 重连中
	SessionOnline                         // 已连接
	SessionClosed                         // 已关闭
)

func (s SessionState) String() string {
	switch s {
	case SessionReady:
		return "ready"
	case SessionIdle:
		return "idle"
	case SessionConnecting:
		return "connecting"
	case SessionOnline:
		return "online"
	case SessionClosed:
		return "closed"
	default:
		return "unknown"
	}
}

type ConnectFunc func() (packet.Conn, error)

// ConnectContextFunc 是支持取消的连接器。相比 ConnectFunc，它让建立 TCP/WS
// 连接的过程（DNS、握手前 IO）也能响应 Session.Close：
// 传入的 ctx 在 Session 关闭时取消，实现方应把它传给 net.Dialer.DialContext。
type ConnectContextFunc func(ctx context.Context) (packet.Conn, error)

type SessionConfig struct {
	Domain   string
	Password string
	Mac      string
}

// Session 是一个带有断线重连能力的 Node 代理。
//
// 它由两部分组成：
//   - connManager：连接生命周期（连接/握手/退避/Node 创建与关闭/冷启动门控/
//     链路配置），以及当前 Node 上的监听重放；
//   - presenceState：跨重连存活的 presence 订阅意图与本地视图。
//
// Session 本身只做门面与装配，对外提供与 Node 一致的 Listen/Dial 语义。
type Session struct {
	conn *connManager
	pres *presenceState
}

func NewSession(connector ConnectFunc, cfg SessionConfig) *Session {
	s := &Session{}
	s.conn = newConnManager(connector, cfg)
	s.pres = newPresenceState(presenceDeps{
		waitNode:    s.conn.waitNode,
		currentNode: s.conn.current,
		epoch:       s.conn.epochValue,
		logger:      s.conn.logger,
	})
	s.conn.hooks = connHooks{
		configureNode: s.configureNode,
		onOnline:      s.pres.onNodeOnline,
	}
	return s
}

// configureNode 在每次建连后向新 Node 注入 Session 级配置。
// 每次重连都会重建 Node，所有注入配置必须在此统一接线，新增配置项时同步补充。
func (s *Session) configureNode(n *Node, ip uint16) {
	n.SetIP(ip)
	n.SetDomain(s.conn.config.Domain)
	n.SetLogger(s.conn.logger.Slog())
	n.SetTrace(s.conn.trace)
	n.SetPresenceHandler(s.pres.dispatch)
}

// SetFrameTap installs an optional plaintext frame observer on every Node
// rebuilt after a reconnect. It is intended for tests/observability.
func (s *Session) SetFrameTap(fn link.FrameTap) {
	s.conn.setFrameTap(fn)
}

// SetContextConnector 设置支持取消的连接器，优先于 NewSession 传入的 ConnectFunc。
// 必须在 Serve 之前调用。未设置时沿用 ConnectFunc，此时连接建立过程无法被 Close
// 中断（只能在其返回后放弃结果），实现方应自行设置 Dial 超时。
func (s *Session) SetContextConnector(fn ConnectContextFunc) {
	s.conn.setContextConnector(fn)
}

// SetConnectTimeout 设置冷启动阶段（首次连接尚未建立）Dial/Watch/PingDomain
// 等待首次连接完成的最长时间，默认 15s。设为 0 表示不等待（冷启动也 fail-fast）。
// 可在运行期间调整，对后续调用生效。
func (s *Session) SetConnectTimeout(timeout time.Duration) {
	s.conn.setConnectTimeout(timeout)
}

// SetLogger 设置 Session 日志器，每次重连新建 Node 时会自动注入。仅应在 Serve 之前调用。
func (s *Session) SetLogger(l *slog.Logger) {
	if l != nil {
		logger := logging.From(l)
		s.conn.setLogger(logger)
		s.pres.setLogger(logger)
	}
}

// SetTrace 设置节点级事件钩子，每次重连新建 Node 时会自动注入。仅应在 Serve 之前调用。
func (s *Session) SetTrace(t *Trace) {
	s.conn.setTrace(t)
}

// GetState 返回当前 Session 状态（lock-free）
func (s *Session) GetState() SessionState {
	return s.conn.getState()
}

// GetLastErr 返回最近一次错误信息
func (s *Session) GetLastErr() string {
	return s.conn.getLastErr()
}

// GetReconnectCount 返回累计断线次数（Online 后因断线回到 Connecting 的次数）。
// 首次建连失败不计入。
func (s *Session) GetReconnectCount() int64 {
	return s.conn.getReconnectCount()
}

// OnStateChange 注册状态变更回调。必须在 Serve 之前调用。
func (s *Session) OnStateChange(fn func(oldState, newState SessionState)) {
	s.conn.setOnStateChange(fn)
}

// Listen 注册一个端口监听。该监听跨重连存活，Node 重建后自动重新注册。
// 首次调用会触发 Serve 开始连接。
func (s *Session) Listen(port uint16) (net.Listener, error) {
	return s.conn.listen(port)
}

// Dial 通过当前 Node 发起连接。首次调用会触发 Serve 开始连接（懒连接）。
// 冷启动阶段（首次连接尚未建立）会阻塞等待首次连接完成，最长等待
// SetConnectTimeout 设定的时间，超时返回 ErrSessionConnectTimeout；
// 曾经连接过但当前断线（重连中）时立即返回 ErrSessionDisconnected。
func (s *Session) Dial(addr string) (*stream.Stream, error) {
	n, err := s.conn.waitNode()
	if err != nil {
		return nil, err
	}
	return n.Dial(addr)
}

// DialContext 是 Dial 的可取消版本，供需要等待重连或精细控制超时的调用方使用。
// 与 Dial 的语义差异：
//   - 冷启动与重连期间都会等待连接可用，不再 fail-fast；等待上限由 ctx 决定
//     （SetConnectTimeout 只作用于 Dial）；
//   - 若建流过程中底层 Node 断开，会等待下一次重连后重试；
//   - ctx 同时约束等待连接与 OpenStream 应答等待；
//   - 对端拒绝、端口耗尽、地址非法等业务错误不重试，原样返回。
//
// Session 关闭返回 ErrSessionClosed，ctx 先结束返回 ctx.Err()。
func (s *Session) DialContext(ctx context.Context, addr string) (*stream.Stream, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return callOnNode(s.conn, ctx, func(n *Node) (*stream.Stream, error) {
		return n.dialContext(ctx, addr)
	})
}

// PingDomain 对指定节点进行连通性测试并返回 RTT。domain 为空时返回到中转节点的 RTT。
// 首次调用会触发 Serve 开始连接；冷启动等待与 fail-fast 语义同 Dial。
func (s *Session) PingDomain(domain string, timeout time.Duration) (time.Duration, error) {
	n, err := s.conn.waitNode()
	if err != nil {
		return 0, err
	}
	return n.PingDomain(domain, timeout)
}

// PingDomainContext 是 PingDomain 的可取消版本：断线期间等待重连后重试，
// timeout 是单次协议往返的上限，与 ctx 谁先到期以谁为准。
// Session 关闭返回 ErrSessionClosed，ctx 先结束返回 ctx.Err()。
func (s *Session) PingDomainContext(ctx context.Context, domain string, timeout time.Duration) (time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return callOnNode(s.conn, ctx, func(n *Node) (time.Duration, error) {
		return n.pingDomainContext(ctx, domain, timeout)
	})
}

// GetNode 返回当前活跃的 Node，可能为 nil。
func (s *Session) GetNode() *Node {
	return s.conn.current()
}

// --- presence ---

// Watch 订阅一组域名的上下线事件，返回当前状态快照。
// 订阅意图跨重连存活：断线重连后 Session 自动重订阅并用新快照 reconcile 本地视图。
// 首次调用会触发 Serve 开始连接；冷启动阶段会阻塞等待首次连接完成
// （最长为 SetConnectTimeout 设定的时间），随后返回真实快照。
// 重连中调用返回 ErrSessionDisconnected，但意图已记录，重连后仍会生效。
func (s *Session) Watch(timeout time.Duration, domains ...string) ([]packet.PresenceState, error) {
	s.conn.enable()
	if len(domains) == 0 {
		return nil, ErrEmptyWatchDomains
	}
	return s.pres.watch(timeout, domains...)
}

// Unwatch 取消对一组域名的订阅，并将其从本地视图中移除。
// 离线时调用仅删除订阅意图，返回 ErrSessionDisconnected。
func (s *Session) Unwatch(timeout time.Duration, domains ...string) error {
	return s.pres.unwatch(timeout, domains...)
}

// SetPresenceHandler 设置 presence 事件回调，可在运行期间替换。
// 回调在 dispatcher 的 cmd goroutine 中同步执行，不得阻塞。
func (s *Session) SetPresenceHandler(fn func(packet.PresenceEvent)) {
	s.pres.setHandler(fn)
}

// GetPresence 返回指定域名的本地 presence 状态副本。
// 副本由 Watch 快照与后续事件增量维护，跨重连存活（重连后用新快照 reconcile）。
func (s *Session) GetPresence(domain string) (packet.PresenceState, bool) {
	return s.pres.get(domain)
}

// ListPresence 返回本地 presence 状态副本的全集。
func (s *Session) ListPresence() []packet.PresenceState {
	return s.pres.list()
}

// Serve 启动重连循环。阻塞直到 Close 被调用。
// 实际连接在首次 Listen/Dial/Watch/PingDomain 调用时才开始（懒连接）。
//
// 状态流转：
//
//	               ┌─────────────────────────────────────────┐
//	               │                  Close()                │
//	               ▼                                         │
//	NewSession → Ready → [Serve()] → Idle → Connecting → Online
//	                                            ▲   │
//	                                            └───┘  (断线自动重连)
//	                                            │
//	                                          Closed  (Close() 可在任意状态触发)
//
// 各状态说明：
//
//	Ready      — Session 已创建，Serve 尚未启动
//	Idle       — 已进入 Serve loop，等待首次使用触发（懒连接）
//	Connecting — 连接中或断线重连中
//	Online     — 与服务器成功建立连接，Node 可用
//	Closed     — Session 已永久关闭，不可复用
func (s *Session) Serve() error {
	return s.conn.serve()
}

func (s *Session) Close() error {
	return s.conn.close()
}
