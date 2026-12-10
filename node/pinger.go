package node

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/internal/pending"
	"github.com/net-agent/flex/v4/wire"
)

var (
	ErrPingDomainTimeout = errors.New("ping domain timeout")
)

type Pinger struct {
	host       *Node
	portm      *idpool.Pool
	pending    pending.Requests[struct{}]
	ignorePing bool // 为 true 时忽略所有 ping 请求
}

func newPinger(host *Node, portm *idpool.Pool) *Pinger {
	return &Pinger{host: host, portm: portm}
}

// SetIgnorePing 设置为 true 时，不响应任何 ping 请求，做丢包处理
func (p *Pinger) SetIgnorePing(val bool) { p.ignorePing = val }

// PingDomain 对指定的节点进行连通性测试并返回RTT。domain为空时，返回到中转节点的RTT
func (p *Pinger) PingDomain(domain string, timeout time.Duration) (time.Duration, error) {
	return p.pingDomainContext(context.Background(), domain, timeout)
}

// pingDomainContext 是 PingDomain 的 ctx 版本：ctx 约束等待应答的过程，
// 取消时立即返回 ctx.Err()，不再等待 timeout 到期。
func (p *Pinger) pingDomainContext(ctx context.Context, domain string, timeout time.Duration) (time.Duration, error) {
	start := time.Now()
	_, err := controlRoundTrip(p.host, p.portm, &p.pending, controlRequest{
		ctx:     ctx,
		cmd:     wire.CmdPingDomain,
		dst:     wire.SwitcherAddr,
		payload: []byte(domain),
		timeout: timeout,
	}, controlPolicy{
		poolName:   "pinger", // pinger 使用独立的端口池
		module:     modulePinger,
		op:         "ping",
		timeoutErr: ErrPingDomainTimeout,
		onFailure: func(stage callStage) {
			if stage == callCanceled || stage == callAborted {
				return
			}
			atomic.AddInt64(&p.host.failures.PingFailed, 1)
		},
	})
	if err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// handlePingFrame handles a PingDomain request. It is a control-lane handler:
// the dispatcher releases f after it returns.
func (p *Pinger) handlePingFrame(f *wire.Frame) error {
	if p.ignorePing {
		p.host.logAt(slog.LevelDebug, logging.ScopeLink, modulePinger, evFrameDropped, "ignore ping request",
			"reason", "ping_ignored", "srcip", f.Src().IP)
		return nil
	}
	probeDomain := string(f.Payload())
	var payload []byte
	if probeDomain != "" && probeDomain != p.host.GetDomain() {
		payload = []byte("domain not match")
	}
	reply, err := wire.NewControl(
		wire.AckPingDomain,
		wire.Addr{IP: p.host.GetIP()},
		f.Src(),
		payload,
	)
	if err != nil {
		return err
	}
	if err := p.host.SendFrame(reply); err != nil {
		p.host.logAt(slog.LevelWarn, logging.ScopeLink, modulePinger, evLinkWriteFailed, "write ping response failed",
			"reason", "ping_response_write_failed", "dest", f.Src().String(), "error", err)
	}
	return nil
}

// handleAckFrame handles a PingDomain response. It is a control-lane handler.
func (p *Pinger) handleAckFrame(f *wire.Frame) error {
	port := f.Dst().Port
	msg := string(f.Payload())
	if msg != "" {
		_ = p.pending.Complete(port, struct{}{}, errors.New(msg))
	} else {
		_ = p.pending.Complete(port, struct{}{}, nil)
	}
	return nil
}
