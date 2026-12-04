package node

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/pending"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/flex/v4/wire"
)

var (
	errInvalidIPNumber       = errors.New("invalid ip number")
	errInvalidPortNumber     = errors.New("invalid port number")
	ErrLocalPortUsed         = errors.New("local port used")
	ErrWaitResponseTimeout   = errors.New("wait dial response timeout")
	ErrWriteDialPbufFailed   = errors.New("write dial buffer failed")
	ErrUnexpectedNilResponse = errors.New("unexpected nil response")
)

type Dialer struct {
	host    *Node
	portm   *idpool.Pool
	timeout time.Duration
	pending pending.Requests[*stream.Stream]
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
	isDomain, domain, ip, port, err := parseAddress(addr)
	if err != nil {
		return nil, err
	}
	if isDomain {
		return d.DialDomain(domain, port)
	}
	return d.DialIP(ip, port)
}

// DialDomain 通过 domain 信息进行 dial
func (d *Dialer) DialDomain(domain string, port uint16) (*stream.Stream, error) {
	if domain == d.host.domain || domain == "local" || domain == "localhost" {
		return d.DialIP(d.host.GetIP(), port)
	}

	req := packet.OpenStreamRequest{Domain: domain, WindowSize: uint32(d.host.effectiveWindowSize())}
	return d.dialPayload(wire.Addr{IP: wire.MaxIP, Port: port}, req.Encode(), domain)
}

// DialIP 通过 IP 信息进行 dial
func (d *Dialer) DialIP(ip, port uint16) (*stream.Stream, error) {
	req := packet.OpenStreamRequest{WindowSize: uint32(d.host.effectiveWindowSize())}
	remoteDomain := fmt.Sprintf("%v", ip)
	if ip == d.host.ip {
		remoteDomain = d.host.domain
	}
	return d.dialPayload(wire.Addr{IP: ip, Port: port}, req.Encode(), remoteDomain)
}

// dialPayload allocates a local port and sends the OpenStream control frame.
func (d *Dialer) dialPayload(dst wire.Addr, payload []byte, remoteDomain string) (*stream.Stream, error) {
	s, err := controlRoundTrip(d.host, d.portm, &d.pending, controlRequest{
		cmd:     wire.CmdOpenStream,
		dst:     dst,
		payload: payload,
		timeout: d.timeout,
	}, controlPolicy{
		poolName:   "shared", // dialer/listenHub/streamHub 共用一个端口池
		timeoutErr: ErrWaitResponseTimeout,
		writeErr:   ErrWriteDialPbufFailed,
		keepPort:   true, // 成功后端口所有权转移给 stream
		onFailure:  d.countFailure,
	})
	if err != nil {
		return nil, err
	}
	s.SetRemoteDomain(remoteDomain)
	return s, nil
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
	ack := packet.DecodeOpenStreamACK(f.Payload())

	if !ack.OK {
		err := d.pending.Complete(evKey, nil, errors.New(ack.Error))
		if err != nil {
			d.host.logger.Warn("dispatch ack-msg failed", "error", err)
		}
		return nil
	}

	negotiatedWindowSize := d.negotiateWindow(ack.WindowSize)

	s := stream.NewDialStreamWithEndpoint(
		d.host,
		d.host.domain, f.Dst().IP, f.Dst().Port,
		"", f.Src().IP, f.Src().Port,
		negotiatedWindowSize,
	)

	err := d.host.streamHub.attachStream(s, f.SID().Uint64())
	if err != nil {
		d.host.logger.Warn("attach stream to node failed", "error", err)
		err = d.pending.Complete(evKey, nil, err)
		if err != nil {
			d.host.logger.Warn("dispatch ack-err failed", "error", err)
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
			d.host.logger.Warn("late open-stream ack discarded", "sid", f.SID().String())
			return nil
		}
		d.host.logger.Warn("dispatch ack failed", "error", err)
	}
	return nil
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
