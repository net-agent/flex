package switcher

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/wire"
)

var (
	errResolveDomainFailed = errors.New("resolve domain failed")
)

type packetRouter struct {
	registry *contextRegistry
	logger   *logging.Logger

	// maxStreams 是单节点活跃流数量上限（0=不限），由 Server 的 Limits 注入。
	maxStreams atomic.Int32
}

func newPacketRouter(registry *contextRegistry, logger *slog.Logger) *packetRouter {
	return &packetRouter{
		registry: registry,
		logger:   logging.From(logger),
	}
}

// serve reads frames from ctx and routes them.
func (rt *packetRouter) serve(ctx *Context) error {
	for {
		f, err := ctx.readFrame()
		if err != nil {
			return err
		}
		if err := rt.checkSource(ctx, f); err != nil {
			ctx.drops.spoofed.Add(1)
			if ok, suppressed := ctx.spoofedGate.Allow(time.Now(), time.Minute); ok {
				rt.logger.Event(slog.LevelWarn, string(EvSpoofedSource), "drop packet with spoofed source",
					"ctx_id", ctx.id, "domain", ctx.Domain, "ip", ctx.IP,
					"src_ip", f.Src().IP, "dst_ip", f.Dst().IP, "cmd", f.Cmd().String(),
					"suppressed", suppressed)
			}
			f.Release()
			continue
		}
		ctx.recordIncoming(f)

		if f.Dst().IP != wire.MaxIP {
			// 需要保证发送顺序，不能使用协程并行
			rt.forward(ctx, f)
			continue
		}

		// 无需保证顺序
		go rt.dispatch(ctx, f)
	}
}

// checkSource 校验入站包的源虚拟 IP 是否等于认证上下文分配的 IP。
// 没有这一步时，任意已认证节点都能伪造 SrcIP/SrcPort，向其他节点的既有流
// 注入数据（SID 由地址四元组构成，虚拟端口按序分配、可枚举）。
func (rt *packetRouter) checkSource(ctx *Context, f *wire.Frame) error {
	if f.Src().IP != ctx.IP {
		return errSourceAddress
	}
	return nil
}

// forward forwards a frame to its destination by IP lookup. On success the
// destination's Context.SendFrame takes ownership; on failure it is released.
func (rt *packetRouter) forward(ctx *Context, f *wire.Frame) {
	dist, err := rt.registry.lookupByIP(f.Dst().IP)
	if err != nil {
		ctx.drops.routeMiss.Add(1)
		if rt.logger.Enabled(context.Background(), slog.LevelDebug) {
			if ok, suppressed := ctx.routeMissGate.Allow(time.Now(), time.Second); ok {
				rt.logger.Event(slog.LevelDebug, string(EvRouteMiss), "route frame failed",
					"ctx_id", ctx.id, "domain", ctx.Domain, "src_ip", f.Src().IP, "dst_ip", f.Dst().IP,
					"cmd", f.Cmd().String(), "suppressed", suppressed, "error", err)
			}
		}
		f.Release()
		return
	}
	// A send failure is logged once in Context.SendFrame (event=send_failed),
	// so no per-call "forward failed" record is emitted here.
	_ = dist.SendFrame(f)
}

// dispatch handles frames addressed to the switcher itself. It owns f.
func (rt *packetRouter) dispatch(ctx *Context, f *wire.Frame) {
	switch f.Cmd().Type() {
	case wire.Cmd(wire.CmdOpenStream):
		if !f.IsAck() {
			rt.handleOpenStream(ctx, f)
			return
		}
	case wire.Cmd(wire.CmdPingDomain):
		if f.IsAck() {
			rt.handleAckPingDomain(ctx, f)
		} else {
			rt.handlePingDomain(ctx, f)
		}
		return
	case wire.Cmd(wire.CmdSubscribePresence):
		if !f.IsAck() {
			rt.handleSubscribePresence(ctx, f)
			return
		}
	}
	f.Release()
}

// handleSubscribePresence 处理节点的 presence 订阅/退订请求。
// SrcPort 原样回传给调用方，用于请求-应答关联。
func (rt *packetRouter) handleSubscribePresence(caller *Context, f *wire.Frame) {
	req := packet.DecodeSubscribeRequest(f.Payload())
	ackPort := f.Src().Port
	f.Release()
	rt.registry.presence.handleSubscribe(caller, req, ackPort)
}

// handlePingDomain resolves a domain and forwards the ping, or responds
// directly for an empty domain. It owns f.
func (rt *packetRouter) handlePingDomain(caller *Context, f *wire.Frame) {
	domain := string(f.Payload())
	if domain == "" {
		reply, err := wire.NewControl(wire.AckPingDomain, f.Dst(), f.Src(), nil)
		if err != nil {
			f.Release()
			return
		}
		f.Release()
		// Failed writes are reported by Context.SendFrame (send_failed).
		_ = caller.SendFrame(reply)
		return
	}

	dist, err := rt.registry.lookupByDomain(domain)
	if err != nil {
		reply, buildErr := wire.NewControl(wire.AckPingDomain, f.Dst(), f.Src(), []byte(err.Error()))
		f.Release()
		if buildErr != nil {
			return
		}
		_ = caller.SendFrame(reply)
		return
	}

	fwd, err := wire.NewControl(
		wire.CmdPingDomain,
		f.Src(),
		wire.Addr{IP: dist.IP, Port: f.Dst().Port},
		f.Payload(),
	)
	f.Release()
	if err != nil {
		return
	}
	_ = dist.SendFrame(fwd)
}

// handleAckPingDomain delivers a ping response back to the waiting caller.
// 投递成功时所有权转移给 ping 等待方；未投递（无等待者或等待方已超时）在此归还。
func (rt *packetRouter) handleAckPingDomain(caller *Context, f *wire.Frame) {
	if !caller.deliverPingResponse(f.Dst().Port, f) {
		caller.drops.lateAck.Add(1)
		if rt.logger.Enabled(context.Background(), slog.LevelDebug) {
			if ok, suppressed := caller.lateAckGate.Allow(time.Now(), time.Second); ok {
				rt.logger.Event(slog.LevelDebug, string(EvLateAck), "late ping ack dropped",
					"ctx_id", caller.id, "domain", caller.Domain,
					"port", f.Dst().Port, "suppressed", suppressed)
			}
		}
		f.Release()
	}
}

// handleOpenStream resolves the destination domain and forwards the open-stream
// request. It owns f.
func (rt *packetRouter) handleOpenStream(caller *Context, f *wire.Frame) {
	if limit := rt.maxStreams.Load(); limit > 0 && caller.streamCount() > limit {
		caller.drops.quotaDenied.Add(1)
		if ok, suppressed := caller.quotaGate.Allow(time.Now(), time.Minute); ok {
			rt.logger.Event(slog.LevelWarn, string(EvQuotaDenied), "stream quota exceeded",
				"ctx_id", caller.id, "domain", caller.Domain,
				"active", caller.streamCount(), "limit", limit,
				"suppressed", suppressed)
		}
		ack := packet.OpenStreamACK{Error: errStreamQuota.Error()}
		reply, err := wire.NewControl(wire.AckOpenStream, f.Dst(), f.Src(), ack.Encode())
		f.Release()
		if err != nil {
			return
		}
		_ = caller.SendFrame(reply)
		return
	}

	req := packet.DecodeOpenStreamRequest(f.Payload())

	distCtx, err := rt.registry.lookupByDomain(req.Domain)
	if err != nil {
		caller.drops.routeMiss.Add(1)
		if rt.logger.Enabled(context.Background(), slog.LevelDebug) {
			if ok, suppressed := caller.routeMissGate.Allow(time.Now(), time.Second); ok {
				rt.logger.Event(slog.LevelDebug, string(EvRouteMiss), "resolve domain failed",
					"ctx_id", caller.id, "domain", caller.Domain,
					"target_domain", logging.Field(req.Domain),
					"suppressed", suppressed, "error", err)
			}
		}
		ack := packet.OpenStreamACK{Error: errResolveDomainFailed.Error()}
		reply, buildErr := wire.NewControl(wire.AckOpenStream, f.Dst(), f.Src(), ack.Encode())
		f.Release()
		if buildErr != nil {
			return
		}
		_ = caller.SendFrame(reply)
		return
	}

	fwd := packet.OpenStreamRequest{Domain: caller.Domain, WindowSize: req.WindowSize}
	next, err := wire.NewControl(
		wire.CmdOpenStream,
		f.Src(),
		wire.Addr{IP: distCtx.IP, Port: f.Dst().Port},
		fwd.Encode(),
	)
	f.Release()
	if err != nil {
		return
	}
	_ = distCtx.SendFrame(next)
}
