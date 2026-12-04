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
)

// connAttempt 是一次连接尝试的临时状态：连接、握手结果与 Node。
// 它只在 connManager.serve 的单次循环内存在，由 serve goroutine 独占，
// 自身不加锁；需要修改 Session 级状态时通过 connManager 的方法完成。
type connAttempt struct {
	m       *connManager
	backoff time.Duration
	attempt int64
	started time.Time

	conn packet.Conn
	lnk  *link.Link
	ip   uint16
	node *Node
}

// run 完成一次连接周期：连接 → 握手 → 建 Node → 交给 connManager 安装并运行。
// 返回下一轮退避时长；stop 表示 Session 已关闭。
func (a *connAttempt) run() (next time.Duration, stop bool) {
	if a.m.stopped() {
		return 0, true
	}

	a.attempt = a.m.attempts.Add(1)
	a.started = time.Now()
	reason := "initial"
	switch {
	case a.m.reconnects.Load() > 0:
		reason = "reconnect"
	case a.attempt > 1:
		reason = "retry"
	}
	a.m.logAt(slog.LevelDebug, logging.ScopeSession, moduleSession, evSessionConnecting, "connecting",
		"attempt", a.attempt, "reason", reason)

	if err := a.connect(); err != nil {
		return a.retry("connect failed", "connect", err)
	}
	// 连接建立后，若 Close 已发生则不得继续占用该连接。
	if a.m.stopped() {
		a.closeConn()
		return 0, true
	}

	if err := a.handshake(); err != nil {
		return a.retry("handshake failed", "handshake", err)
	}
	if err := a.buildNode(); err != nil {
		return a.retry("create node failed", "build_node", err)
	}

	// 握手成功后连接所有权已转交给 Link/Node，避免安装失败时误关。
	a.conn = nil
	if !a.m.serveNode(a.node, a.attempt, a.started) {
		a.node.Close()
		return 0, true
	}
	return initialBackoff, false
}

// connect 调用 connector（优先支持取消的版本）并校验返回值。
func (a *connAttempt) connect() error {
	var err error
	if a.m.connectorCtx != nil {
		a.conn, err = a.m.connectorCtx(a.m.ctx)
	} else {
		a.conn, err = a.m.connector()
	}
	if err == nil && a.conn == nil {
		err = errors.New("connector returned nil connection")
	}
	return err
}

// handshake 在已建立的连接上完成 v4 握手。
// 握手可能阻塞 10s：用看护协程在 Close 时主动关连接，使 Dial 立即返回，
// 而不是让 serve 卡到握手超时。
func (a *connAttempt) handshake() error {
	done := make(chan struct{})
	go func() {
		select {
		case <-a.m.done:
			a.conn.Close()
		case <-done:
		}
	}()
	defer close(done)

	lnk, ip, err := a.m.dialer.Dial(transportFor(a.conn))
	if err != nil {
		return err
	}
	a.lnk, a.ip = lnk, ip
	return nil
}

// buildNode 创建 Node 并注入 Session 级配置。
func (a *connAttempt) buildNode() error {
	node, err := newNodeWithLink(a.lnk, 1000, 0xFFFF, DefaultHeartbeatInterval)
	if err != nil {
		return err
	}
	if p := a.m.frameTap.Load(); p != nil {
		node.Link().SetFrameTap(*p)
	}
	a.m.hooks.configureNode(node, a.ip)
	a.node = node
	return nil
}

// retry 关闭失败连接（如有）、记录错误与状态、等待退避。
// 返回下一轮退避时长；stop 表示 Session 已关闭。
func (a *connAttempt) retry(msg string, stage string, err error) (next time.Duration, stop bool) {
	a.closeConn()
	if a.m.ctx.Err() != nil {
		// Close 取消了正在进行的连接，属于正常退出
		return 0, true
	}
	a.m.logAt(slog.LevelWarn, logging.ScopeSession, moduleSession, evConnectFailed, msg,
		"attempt", a.attempt,
		"stage", stage,
		"reason", connectFailureReason(stage, err),
		"retry_in_ms", a.backoff.Milliseconds(),
		"elapsed_ms", time.Since(a.started).Milliseconds(),
		"error", err)
	a.m.setState(SessionConnecting, err) // 状态不变，仅更新 lastErr
	select {
	case <-a.m.done:
		return 0, true
	case <-time.After(a.backoff):
	}
	return min(a.backoff*2, maxBackoff), false
}

// connectFailureReason classifies the failure so dashboards can distinguish
// transport errors from handshake rejection/version/replay failures without
// parsing error strings.
func connectFailureReason(stage string, err error) string {
	switch {
	case err == nil:
		return "unknown"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, link.ErrHandshakeVersion):
		return "version"
	case errors.Is(err, link.ErrHandshakeReplay):
		return "replay"
	case errors.Is(err, link.ErrHandshakeRejected):
		return "rejected"
	}
	if stage == "connect" {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			return "dns"
		}
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			if opErr.Timeout() {
				return "timeout"
			}
			return "transport"
		}
		return "connect_error"
	}
	if stage == "handshake" {
		return "handshake_error"
	}
	return stage + "_error"
}

func (a *connAttempt) closeConn() {
	if a.conn != nil {
		a.conn.Close()
		a.conn = nil
	}
}
