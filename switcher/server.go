package switcher

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	domainpkg "github.com/net-agent/flex/v4/internal/domain"
	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/internal/sched"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
)

var (
	errHandlePCWriteFailed = errors.New("write to packet.Conn failed")
)

func linkTransport(pc packet.Conn) link.Transport {
	if lt, ok := pc.(link.Transport); ok {
		return lt
	}
	return link.NewPacketTransport(pc)
}

type OnContextStartHandler func(ctx *Context)
type OnContextStopHandler func(ctx *Context, duration time.Duration)

type Server struct {
	listenerMu   sync.Mutex
	listener     net.Listener
	shutdownOnce sync.Once
	password     string
	nextCtxID    atomic.Int32
	startedAt    time.Time

	// fairMu / fairCfg 保护新连接的 link 写调度策略（SetSchedulerConfig）。
	fairMu   sync.RWMutex
	fairCfg  sched.SchedulerConfig
	acceptor *link.Acceptor

	// limits 是准入与资源配额，必须在 Serve 之前通过 SetLimits 设置。
	limits    Limits
	connSem   chan struct{} // nil 表示不限连接数
	hsLimiter *ipLimiter

	OnContextStart OnContextStartHandler
	OnContextStop  OnContextStopHandler

	registry  *contextRegistry
	router    *packetRouter
	presence  *presenceCenter
	logger    *logging.Logger
	ctxLogger *logging.Logger

	// levels holds the runtime-adjustable minimum level per module
	// (server/registry/router/context/presence).
	levels map[string]*slog.LevelVar

	// Admission-control logs are attacker-triggerable before authentication,
	// so they are sampled per IP (or globally for the connection cap).
	authSampler   *logging.KeyedSampler
	rejectSampler *logging.KeyedSampler
}

type ServerError struct {
	Message  string // 错误描述信息
	RawError string // 产生的原始错误
}

// StatsResponse 汇总 Switcher 的运行时统计
type StatsResponse struct {
	ActiveConnections int   `json:"active_connections"`
	TotalContexts     int64 `json:"total_contexts"`
	UptimeSeconds     int64 `json:"uptime_seconds"`

	// Drop counters are exact totals over active connections. They are the
	// non-sampled counterpart of the sampled log events.
	SpoofedFrames int64 `json:"spoofed_frames"`
	RouteMisses   int64 `json:"route_misses"`
	LateAcks      int64 `json:"late_acks"`
	SendFailures  int64 `json:"send_failures"`
	QuotaDenied   int64 `json:"quota_denied"`
}

type ClientInfo struct {
	ID          int         `json:"id"`
	Domain      string      `json:"domain"`
	IP          uint16      `json:"ip"`
	Mac         string      `json:"mac"`
	ConnectedAt time.Time   `json:"connected_at"`
	Stats       ClientStats `json:"stats"`
}

type ClientStats struct {
	StreamCount   int32  `json:"active_streams"`
	BytesReceived int64  `json:"bytes_in"`
	BytesSent     int64  `json:"bytes_out"`
	LastRTT       string `json:"rtt"`
	LastRTTMs     int64  `json:"rtt_ms"`

	SpoofedFrames int64 `json:"spoofed_frames"`
	RouteMisses   int64 `json:"route_misses"`
	LateAcks      int64 `json:"late_acks"`
	SendFailures  int64 `json:"send_failures"`
	QuotaDenied   int64 `json:"quota_denied"`
}

func NewServer(password string, logger *slog.Logger, logCfg *LogConfig) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	cfg := DefaultLogConfig()
	if logCfg != nil {
		cfg = *logCfg
	}

	ipm, _ := idpool.New(1, packet.MaxIP-1)
	levels := levelVarsFor(cfg)
	base := logger.With("component", string(logging.ComponentSwitcher))
	regLogger := logging.NewModuleLogger(base, levels["registry"], "registry")
	presence := newPresenceCenter(logging.NewModuleLogger(base, levels["presence"], "presence").Slog())
	reg := newContextRegistry(ipm, regLogger.Slog(), presence)

	s := &Server{
		password:  password,
		startedAt: time.Now(),
		registry:  reg,
		presence:  presence,
		levels:    levels,
		logger:    logging.NewModuleLogger(base, levels["server"], "server"),
		ctxLogger: logging.NewModuleLogger(base, levels["context"], "context"),
	}
	s.fairCfg = sched.DefaultSchedulerConfig()
	s.acceptor = link.NewAcceptor(link.AcceptConfig{PSK: password, Scheduler: s.fairCfg})
	s.router = newPacketRouter(reg, logging.NewModuleLogger(base, levels["router"], "router").Slog())
	s.authSampler = logging.NewKeyedSampler(1.0/10.0, 1, 4096, 10*time.Minute)
	s.rejectSampler = logging.NewKeyedSampler(1.0/60.0, 1, 4096, 10*time.Minute)
	s.limits = DefaultLimits()
	s.applyLimits()
	return s
}

// SetLimits 覆盖默认的准入与资源配额。必须在 Serve 之前调用；
// 运行期修改不会同步已建立的连接。
func (s *Server) SetLimits(l Limits) {
	s.limits = l
	s.applyLimits()
	s.logger.Event(slog.LevelInfo, string(EvConfigChanged), "limits updated",
		"max_connections", l.MaxConnections,
		"max_streams_per_context", l.MaxStreamsPerContext,
		"max_presence_subscriptions", l.MaxPresenceSubscriptions,
		"handshake_rate_per_ip", l.HandshakeRatePerIP,
		"handshake_burst_per_ip", l.HandshakeBurstPerIP)
}

// SetLogLevel changes one module's minimum log level at runtime. It returns
// false for an unknown module. The base logger's handler must also allow the
// new level, otherwise records are still dropped by the handler.
//
// Module names: "server", "registry", "router", "context", "presence".
func (s *Server) SetLogLevel(module string, level slog.Level) bool {
	lv, ok := s.levels[module]
	if !ok {
		return false
	}
	lv.Set(level)
	return true
}

// LogLevel returns the current minimum level of a module.
func (s *Server) LogLevel(module string) (slog.Level, bool) {
	lv, ok := s.levels[module]
	if !ok {
		return 0, false
	}
	return lv.Level(), true
}

func (s *Server) applyLimits() {
	if n := s.limits.MaxConnections; n > 0 {
		s.connSem = make(chan struct{}, n)
	} else {
		s.connSem = nil
	}
	if s.limits.HandshakeRatePerIP > 0 {
		s.hsLimiter = newIPLimiter(s.limits.HandshakeRatePerIP, s.limits.HandshakeBurstPerIP)
	} else {
		s.hsLimiter = nil
	}
	if s.router != nil {
		s.router.maxStreams.Store(s.limits.MaxStreamsPerContext)
	}
	if s.presence != nil {
		s.presence.maxSubscriptions.Store(int32(s.limits.MaxPresenceSubscriptions))
	}
}

// acquireConnSlot 尝试占用一个连接名额。限流采用非阻塞语义：
// 超额直接拒绝，避免 accept 循环在满负载下堆积 goroutine。
func (s *Server) acquireConnSlot() bool {
	if s.connSem == nil {
		return true
	}
	select {
	case s.connSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *Server) releaseConnSlot() {
	if s.connSem == nil {
		return
	}
	select {
	case <-s.connSem:
	default:
	}
}

// SetEnableFairConn is retained for API compatibility. Every link now uses the
// fair writer; this method has no effect.
//
// Deprecated: fair scheduling is always enabled by link.Link.
func (s *Server) SetEnableFairConn(enable bool) {}

func (s *Server) GetStats() *StatsResponse {
	ctxs := s.registry.activeContexts()
	stats := &StatsResponse{
		ActiveConnections: len(ctxs),
		TotalContexts:     int64(s.nextCtxID.Load()),
		UptimeSeconds:     int64(time.Since(s.startedAt).Seconds()),
	}
	for _, ctx := range ctxs {
		stats.SpoofedFrames += ctx.drops.spoofed.Load()
		stats.RouteMisses += ctx.drops.routeMiss.Load()
		stats.LateAcks += ctx.drops.lateAck.Load()
		stats.SendFailures += ctx.drops.sendFailed.Load()
		stats.QuotaDenied += ctx.drops.quotaDenied.Load()
	}
	return stats
}

func (s *Server) GetClients() []ClientInfo {
	ctxs := s.registry.activeContexts()
	infos := make([]ClientInfo, 0, len(ctxs))

	for _, ctx := range ctxs {
		rttNs := atomic.LoadInt64(&ctx.Stats.LastRTT)
		rtt := time.Duration(rttNs)

		info := ClientInfo{
			ID:          ctx.id,
			Domain:      ctx.Domain,
			IP:          ctx.IP,
			Mac:         ctx.Mac,
			ConnectedAt: ctx.AttachTime,
			Stats: ClientStats{
				StreamCount:   atomic.LoadInt32(&ctx.Stats.StreamCount),
				BytesReceived: atomic.LoadInt64(&ctx.Stats.BytesReceived),
				BytesSent:     atomic.LoadInt64(&ctx.Stats.BytesSent),
				LastRTT:       rtt.String(),
				LastRTTMs:     rtt.Milliseconds(),

				SpoofedFrames: ctx.drops.spoofed.Load(),
				RouteMisses:   ctx.drops.routeMiss.Load(),
				LateAcks:      ctx.drops.lateAck.Load(),
				SendFailures:  ctx.drops.sendFailed.Load(),
				QuotaDenied:   ctx.drops.quotaDenied.Load(),
			},
		}
		infos = append(infos, info)
	}
	return infos
}

func (s *Server) Serve(l net.Listener) error {
	s.listenerMu.Lock()
	if s.listener != nil {
		s.listenerMu.Unlock()
		return nil
	}
	s.listener = l
	s.listenerMu.Unlock()

	s.logger.Event(slog.LevelInfo, string(EvServerStarted), "server started",
		"addr", listenerAddr(l),
		"max_connections", s.limits.MaxConnections,
		"max_streams_per_context", s.limits.MaxStreamsPerContext,
		"max_presence_subscriptions", s.limits.MaxPresenceSubscriptions,
		"handshake_rate_per_ip", s.limits.HandshakeRatePerIP,
		"handshake_burst_per_ip", s.limits.HandshakeBurstPerIP,
		"scheduler_policy", s.schedulerConfig().Policy.String())

	for {
		conn, err := l.Accept()
		if err != nil {
			s.listenerMu.Lock()
			closed := s.listener == nil
			s.listenerMu.Unlock()
			if closed {
				return nil
			}
			s.logger.Event(slog.LevelError, string(EvServerAcceptError), "server accept failed", "error", err)
			return err
		}

		// ServeConn 内部完成 v4 握手并创建 link；TCP 与 WebSocket
		// 路径行为一致。
		go s.ServeConn(packet.NewWithConn(conn))
	}
}

func listenerAddr(l net.Listener) string {
	if l == nil || l.Addr() == nil {
		return ""
	}
	return l.Addr().String()
}

func (s *Server) Close() error {
	s.listenerMu.Lock()
	l := s.listener
	s.listener = nil
	s.listenerMu.Unlock()

	active := s.registry.activeContexts()
	s.shutdownOnce.Do(func() {
		s.logger.Event(slog.LevelInfo, string(EvServerStopped), "server stopped", "active_conns", len(active))
	})

	// 断开所有活跃连接：detach 完成索引清理、presence purge 与 conn 释放
	// （不能只调 ctx.release——它会先置 attached=false，使后续 detach 空转）
	for _, ctx := range active {
		ctx.setCloseReason("server_shutdown")
		s.registry.detach(ctx)
	}
	s.presence.stop()

	if l != nil {
		return l.Close()
	}
	return nil
}

// ServeConn handles the full lifecycle of a single packet connection:
// handshake, context registration, packet loop, and cleanup.
//
// 该函数是单条连接的服务边界，必须对输入驱动的 panic 兜底：
// 任一客户端都可以发送任意字节，读路径上的越界/断言失败不得打崩整个进程。
// recover 只覆盖本连接的 goroutine，业务回调中的 panic 仍应视为 bug 向上暴露。
func (s *Server) ServeConn(pc packet.Conn) (err error) {
	var (
		ctx      *Context
		opened   bool
		panicked bool
		ip       string
	)

	defer pc.Close()
	// The close record must run after the recover defer below, so a panicking
	// connection is still reported with reason=panic instead of a nil error.
	defer func() {
		if ctx != nil && opened {
			s.logConnClose(ctx, ip, panicked, err)
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			err = fmt.Errorf("switcher: recovered from panic: %v", r)
			if ctx != nil {
				ctx.setCloseReason("panic")
			}
			attrs := []any{
				"remote_ip", ip,
				"panic", r,
				"stack", string(debug.Stack()),
			}
			if ctx != nil {
				attrs = append(attrs, "ctx_id", ctx.id, "domain", ctx.Domain)
			}
			s.logger.Event(slog.LevelError, string(EvPanicRecovered), "panic recovered in ServeConn", attrs...)
		}
	}()

	// 第零步：准入控制。握手在认证之前，是唯一可用的限流维度；
	// 连接数配额在握手前拦截，避免半开连接把 goroutine/内存吃满。
	ip = remoteIP(pc.GetRawConn())
	if s.hsLimiter != nil {
		if ok, reason := s.hsLimiter.allowReason(ip); !ok {
			event := EvConnRejected
			key := "rate:" + ip
			if reason == limitReasonTableFull {
				event = EvLimiterTableFull
				key = "table_full"
			}
			if logOK, suppressed := s.rejectSampler.Allow(key, time.Now()); logOK {
				s.logger.Event(slog.LevelWarn, string(event), "connection rejected",
					"reason", reason, "remote_ip", ip, "suppressed", suppressed)
			}
			return errRateLimited
		}
	}
	if !s.acquireConnSlot() {
		if logOK, suppressed := s.rejectSampler.Allow("limit", time.Now()); logOK {
			s.logger.Event(slog.LevelWarn, string(EvConnRejected), "connection rejected",
				"reason", "max_connections", "remote_ip", ip, "suppressed", suppressed)
		}
		return errTooManyConnections
	}
	defer s.releaseConnSlot()

	// 第一步：v4 握手（密钥协商 + 认证 + 抗重放）。握手失败时直接关闭，
	// 不返回错误响应，避免给探测者提供 oracle。
	tr := linkTransport(pc)
	pending, hs, err := s.acceptor.Accept(tr)
	if err != nil {
		reason := authFailureReason(err)
		if logOK, suppressed := s.authSampler.Allow("auth:"+ip+":"+reason, time.Now()); logOK {
			s.logger.Event(slog.LevelWarn, string(EvAuthFailed), "handshake failed",
				"reason", reason, "remote_ip", ip, "suppressed", suppressed, "error", err)
		}
		return err
	}

	// 第二步：注册 Context 并分配虚拟 IP。Context 尚未绑定 link/ready，
	// 其他节点此时命中它时会等待握手的应答窗口。
	ctx = newContext(int(s.nextCtxID.Add(1)), nil, hs.Domain, hs.Mac, s.ctxLogger.Slog())
	defer ctx.release()

	if err := s.registry.attach(ctx); err != nil {
		// The registry already logs the specific cause.
		return err
	}
	defer s.registry.detach(ctx)

	// 第三步：发送握手应答（含分配的 IP），然后切换到安全 Link。
	lnk, err := pending.Respond(ctx.IP)
	if err != nil {
		s.logger.Event(slog.LevelWarn, string(EvWriteFatal), "response client failed",
			"domain", logging.Field(ctx.Domain), "mac", logging.Field(ctx.Mac), "error", err)
		return fmt.Errorf("%w: %w", errHandlePCWriteFailed, err)
	}
	ctx.setLink(lnk)
	ctx.markReady()
	opened = true
	s.logConnOpen(ctx, ip)

	if s.OnContextStart != nil {
		s.OnContextStart(ctx)
	}

	err = s.router.serve(ctx)

	if s.OnContextStop != nil {
		s.OnContextStop(ctx, time.Since(ctx.AttachTime).Round(time.Second))
	}

	return err
}

func (s *Server) logConnOpen(ctx *Context, remoteIP string) {
	s.logger.Event(slog.LevelInfo, string(EvConnOpen), "connection opened",
		"ctx_id", ctx.id, "domain", ctx.Domain, "ip", ctx.IP,
		"mac", logging.Field(ctx.Mac), "remote_ip", remoteIP)
}

func (s *Server) logConnClose(ctx *Context, remoteIP string, panicked bool, err error) {
	reason, level := classifyCloseReason(ctx, panicked, err)
	attrs := []any{
		"ctx_id", ctx.id, "domain", ctx.Domain, "ip", ctx.IP,
		"remote_ip", remoteIP,
		"duration", time.Since(ctx.AttachTime),
		"bytes_in", atomic.LoadInt64(&ctx.Stats.BytesReceived),
		"bytes_out", atomic.LoadInt64(&ctx.Stats.BytesSent),
		"streams", atomic.LoadInt32(&ctx.Stats.StreamCount),
		"reason", reason,
		"spoofed", ctx.drops.spoofed.Load(),
		"route_miss", ctx.drops.routeMiss.Load(),
		"late_ack", ctx.drops.lateAck.Load(),
		"send_failed", ctx.drops.sendFailed.Load(),
		"quota_denied", ctx.drops.quotaDenied.Load(),
	}
	if err != nil && level >= slog.LevelWarn {
		attrs = append(attrs, "error", err)
	}
	s.logger.Event(level, string(EvConnClose), "connection closed", attrs...)
}

func authFailureReason(err error) string {
	switch {
	case errors.Is(err, domainpkg.ErrInvalidDomain):
		return "invalid_domain"
	case errors.Is(err, link.ErrHandshakeReplay):
		return "replay"
	case errors.Is(err, link.ErrHandshakeVersion):
		return "version"
	case errors.Is(err, link.ErrHandshakeRejected):
		return "rejected"
	default:
		return "handshake"
	}
}

func classifyCloseReason(ctx *Context, panicked bool, err error) (string, slog.Level) {
	if reason := ctx.getCloseReason(); reason != "" {
		switch reason {
		case "write_failed", "read_error", "panic":
			return reason, slog.LevelWarn
		default:
			return reason, slog.LevelInfo
		}
	}
	if panicked {
		return "panic", slog.LevelWarn
	}
	if err == nil {
		return "closed", slog.LevelInfo
	}
	switch {
	case errors.Is(err, link.ErrWriteFailed):
		return "write_failed", slog.LevelWarn
	case errors.Is(err, io.EOF):
		return "client_closed", slog.LevelInfo
	case errors.Is(err, net.ErrClosed):
		return "conn_closed", slog.LevelInfo
	case errors.Is(err, errContextClosed):
		return "context_closed", slog.LevelInfo
	}
	if strings.Contains(err.Error(), "use of closed network connection") ||
		strings.Contains(err.Error(), "closed pipe") {
		return "conn_closed", slog.LevelInfo
	}
	return "read_error", slog.LevelWarn
}
