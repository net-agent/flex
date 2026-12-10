package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/internal/pending"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/flex/v4/wire"
)

var (
	errInvalidIPNumber     = errors.New("invalid ip number")
	errInvalidPortNumber   = errors.New("invalid port number")
	ErrWaitResponseTimeout = errors.New("wait dial response timeout")
	ErrWriteDialPbufFailed = errors.New("write dial buffer failed")
)

type Dialer struct {
	host    *Node
	portm   *idpool.Pool
	timeout time.Duration
	pending pending.Requests[*stream.Stream]

	// ackErrGate samples Complete failures for an unsolicited ACK (for example
	// after the Dial caller timed out and released its port). attachGate samples
	// duplicate-SID attach failures. Both are peer-drivable at frame rate, so
	// each emits at most one Warn per second and reports the suppressed count.
	ackErrGate logging.Gate
	attachGate logging.Gate
}

func newDialer(host *Node, portm *idpool.Pool) *Dialer {
	return &Dialer{
		host:    host,
		portm:   portm,
		timeout: time.Second * 15,
	}
}

func (d *Dialer) SetDialTimeout(timeout time.Duration) { d.timeout = timeout }

// Dial 通过 address 信息创建新的连接
func (d *Dialer) Dial(addr string) (*stream.Stream, error) {
	return d.dialContext(context.Background(), addr)
}

// dialContext 是 Dial 的 ctx 版本：ctx 同时约束 OpenStream 应答等待，
// 取消后本地端口会被释放，迟到的 ACK 由 dialer 的 caller-gone 路径回收。
func (d *Dialer) dialContext(ctx context.Context, addr string) (*stream.Stream, error) {
	isDomain, domain, ip, port, err := parseAddress(addr)
	if err != nil {
		return nil, err
	}
	if isDomain {
		return d.dialDomainContext(ctx, domain, port)
	}
	return d.dialIPContext(ctx, ip, port)
}

// DialDomain 通过 domain 信息进行 dial
func (d *Dialer) DialDomain(domain string, port uint16) (*stream.Stream, error) {
	return d.dialDomainContext(context.Background(), domain, port)
}

func (d *Dialer) dialDomainContext(ctx context.Context, domain string, port uint16) (*stream.Stream, error) {
	if domain == d.host.GetDomain() || domain == "local" || domain == "localhost" {
		return d.dialIPContext(ctx, d.host.GetIP(), port)
	}

	req := packet.OpenStreamRequest{Domain: domain, WindowSize: uint32(d.host.effectiveWindowSize())}
	return d.dialPayload(ctx, wire.Addr{IP: wire.MaxIP, Port: port}, req.Encode(), domain)
}

// DialIP 通过 IP 信息进行 dial
func (d *Dialer) DialIP(ip, port uint16) (*stream.Stream, error) {
	return d.dialIPContext(context.Background(), ip, port)
}

func (d *Dialer) dialIPContext(ctx context.Context, ip, port uint16) (*stream.Stream, error) {
	req := packet.OpenStreamRequest{WindowSize: uint32(d.host.effectiveWindowSize())}
	remoteDomain := fmt.Sprintf("%v", ip)
	if ip == d.host.ip {
		remoteDomain = d.host.GetDomain()
	}
	return d.dialPayload(ctx, wire.Addr{IP: ip, Port: port}, req.Encode(), remoteDomain)
}

// dialPayload allocates a local port and sends the OpenStream control frame.
func (d *Dialer) dialPayload(ctx context.Context, dst wire.Addr, payload []byte, remoteDomain string) (*stream.Stream, error) {
	s, err := controlRoundTrip(d.host, d.portm, &d.pending, controlRequest{
		ctx:     ctx,
		cmd:     wire.CmdOpenStream,
		dst:     dst,
		payload: payload,
		timeout: d.timeout,
	}, controlPolicy{
		poolName:   "shared", // dialer/listenHub/streamHub 共用一个端口池
		module:     moduleDialer,
		op:         "dial",
		timeoutErr: ErrWaitResponseTimeout,
		writeErr:   ErrWriteDialPbufFailed,
		keepPort:   true, // 成功后端口所有权转移给 stream
		onFailure:  d.countFailure,
	})
	if err != nil {
		d.logDialFailure(dst, remoteDomain, err)
		return nil, err
	}
	s.SetRemoteDomain(remoteDomain)
	return s, nil
}

// logDialFailure records a synchronous Dial failure at Debug level: the caller
// already receives the error, so this is for diagnostics rather than paging.
// The stream scope starts only once the OpenStream ACK attaches a stream.
func (d *Dialer) logDialFailure(dst wire.Addr, remoteDomain string, err error) {
	reason := "rejected"
	switch {
	case errors.Is(err, ErrWaitResponseTimeout):
		reason = "timeout"
	case errors.Is(err, ErrWriteDialPbufFailed):
		reason = "write_failed"
	case errors.Is(err, ErrSidIsAttached):
		reason = "sid_in_use"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
	case errors.Is(err, errNodeClosed):
		reason = "node_closed"
	}
	d.host.logAt(slog.LevelDebug, logging.ScopeControl, moduleDialer, evDialFailed, "dial failed",
		"reason", reason,
		"remote_domain", logging.Field(remoteDomain),
		"remote_vip", dst.IP,
		"remote_port", dst.Port,
		"timeout_ms", d.timeout.Milliseconds(),
		"error", err)
}

// countFailure maps round-trip failure stages to the dial failure counters.
func (d *Dialer) countFailure(stage callStage) {
	switch stage {
	case callWriteFailed:
		atomic.AddInt64(&d.host.failures.DialWriteFailed, 1)
	case callTimeout:
		atomic.AddInt64(&d.host.failures.DialTimeout, 1)
	case callRejected:
		atomic.AddInt64(&d.host.failures.DialRejected, 1)
	}
}

// negotiateWindow 钳制对端应答的窗口值。
func (d *Dialer) negotiateWindow(raw uint32) int32 {
	local := d.host.effectiveWindowSize()
	if raw == 0 || raw > uint32(local) {
		return local
	}
	return int32(raw)
}

// handleAckOpenStreamFrame processes AckOpenStream. It owns f.
func (d *Dialer) handleAckOpenStreamFrame(f *wire.Frame) error {
	defer f.Release()

	evKey := f.Dst().Port
	sidLabel := f.SID().String()
	ack := packet.DecodeOpenStreamACK(f.Payload())

	if !ack.OK {
		// Nothing was attached yet: this is a failed control exchange, not a
		// stream event.
		err := d.pending.Complete(evKey, nil, errors.New(ack.Error))
		if err != nil {
			d.logAckProtocolViolation(&d.ackErrGate, logging.ScopeControl, "dispatch ack-msg failed",
				"ack_complete_failed", sidLabel, evKey, err)
		}
		return nil
	}

	negotiatedWindowSize := d.negotiateWindow(ack.WindowSize)

	s := stream.NewDialStreamWithEndpoint(
		d.host,
		d.host.GetDomain(), f.Dst().IP, f.Dst().Port,
		"", f.Src().IP, f.Src().Port,
		negotiatedWindowSize,
	)

	err := d.host.streamHub.attachStreamWithLabel(s, f.SID().Uint64(), sidLabel)
	if err != nil {
		// The stream was never attached, so both the attach failure and the
		// waiter failure stay in the control scope.
		d.logAckProtocolViolation(&d.attachGate, logging.ScopeControl, "attach stream to node failed",
			"attach_failed", sidLabel, evKey, err)
		err = d.pending.Complete(evKey, nil, err)
		if err != nil {
			d.logAckProtocolViolation(&d.ackErrGate, logging.ScopeControl, "dispatch ack-err failed",
				"ack_complete_failed", sidLabel, evKey, err)
		}
		return nil
	}

	err = d.pending.Complete(evKey, s, nil)
	if err != nil {
		if errors.Is(err, pending.ErrNotFound) {
			// Dial caller already timed out/cancelled and released the local
			// port. Reclaim the stream immediately, but clear its bound port so
			// cleanup does not release the same port a second time.
			s.SetBoundPort(0)
			_ = s.CloseRead()
			_ = s.CloseWrite()
			d.host.logAt(slog.LevelDebug, logging.ScopeStream, moduleDialer, evLateAck, "late open-stream ack discarded",
				"reason", "caller_gone",
				"sid", logging.Field(sidLabel),
				"port", evKey)
			return nil
		}
		// The stream is attached by now: report it in the stream scope.
		d.logAckProtocolViolation(&d.ackErrGate, logging.ScopeStream, "dispatch ack failed",
			"ack_complete_failed", sidLabel, evKey, err)
	}
	return nil
}

// logAckProtocolViolation emits a sampled AckOpenStream protocol-anomaly Warn.
// A peer can drive these paths at frame rate, so the gate allows one record per
// second and reports how many were suppressed since the last one.
func (d *Dialer) logAckProtocolViolation(gate *logging.Gate, scope logging.Scope, msg, reason, sid string, port uint16, err error) {
	if !d.host.logEnabled(slog.LevelWarn) {
		return
	}
	ok, suppressed := gate.Allow(time.Now(), time.Second)
	if !ok {
		return
	}
	d.host.logAt(slog.LevelWarn, scope, moduleDialer, evProtocolViolation, msg,
		"reason", reason,
		"sid", logging.Field(sid),
		"port", port,
		"suppressed", suppressed,
		"error", err)
}

// parseAddress 对字符串地址进行解析
func parseAddress(addr string) (isDomain bool, domain string, ip uint16, port uint16, err error) {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return
	}

	intPort, err := strconv.Atoi(p)
	if err != nil {
		return
	}
	if intPort < 0 || intPort > 0xffff {
		err = errInvalidPortNumber
		return
	}
	port = uint16(intPort)

	intIP, err := strconv.Atoi(h)
	if err != nil {
		// treat as domain
		return true, h, 0, port, nil
	}
	if intIP < 0 || intIP > int(packet.MaxIP) {
		err = errInvalidIPNumber
		return
	}
	return false, "", uint16(intIP), port, nil
}
