package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/internal/pending"
	"github.com/net-agent/flex/v4/wire"
)

// callStage identifies where a control exchange failed. Features map the
// stages to their own failure counters.
type callStage int

const (
	callWriteFailed callStage = iota // SendFrame failed
	callTimeout                      // no ack before the deadline (or the waiter was closed)
	callRejected                     // the peer answered with an error
	callCanceled                     // the caller's context ended before an ack arrived
	callAborted                      // the local Node closed while the request was in flight
)

// controlRequest describes one request/response exchange.
type controlRequest struct {
	ctx     context.Context // optional; nil means only timeout applies
	cmd     wire.ControlCmd
	dst     wire.Addr
	payload []byte
	timeout time.Duration
}

// controlPolicy captures the per-feature differences of an exchange.
type controlPolicy struct {
	poolName   string                // port pool name for Trace.PortExhausted
	module     string                // log module (dialer/pinger/presence)
	op         string                // log op (dial/ping/watch)
	timeoutErr error                 // returned when no ack arrives
	writeErr   error                 // optional wrapper for send failures
	keepPort   bool                  // dial: the stream owns the local port after success
	onFailure  func(stage callStage) // failure counter hook
}

func (p controlPolicy) fail(stage callStage) {
	if p.onFailure != nil {
		p.onFailure(stage)
	}
}

// controlRoundTrip runs one control-plane request/response exchange:
//
//	allocate a local port -> register a pending waiter -> send the frame ->
//	wait for the decoded ack (or timeout) -> release the port.
//
// The pending table belongs to the feature (keys are local ports drawn from
// independent pools) and the ack handler stays feature-specific. On success
// the local port is released unless policy.keepPort is set; on any failure it
// is always released.
func controlRoundTrip[T any](
	host *Node,
	ports *idpool.Pool,
	waiters *pending.Requests[T],
	req controlRequest,
	policy controlPolicy,
) (T, error) {
	var zero T

	if req.ctx != nil {
		if err := req.ctx.Err(); err != nil {
			return zero, err
		}
	}

	port, err := ports.Allocate()
	if err != nil {
		host.tracePortExhausted(policy.poolName, err)
		host.logAt(slog.LevelError, logging.ScopeControl, policy.module, evPortExhausted, "port exhausted",
			"reason", "port_exhausted",
			"op", policy.op,
			"pool", policy.poolName,
			"capacity", ports.Capacity(),
			"in_use", ports.InUse(),
			"error", err)
		return zero, err
	}
	release := true
	defer func() {
		if release {
			_ = ports.Release(port)
		}
	}()

	ch, err := waiters.Register(port)
	if err != nil {
		if errors.Is(err, pending.ErrClosed) {
			// 等待表已随 Node.Close 终止：这不是业务错误，按连接已关闭处理。
			return zero, errNodeClosed
		}
		return zero, err
	}
	defer waiters.Remove(port)

	f, err := wire.NewControl(req.cmd, wire.Addr{IP: host.GetIP(), Port: port}, req.dst, req.payload)
	if err != nil {
		return zero, err
	}
	if err := host.SendFrame(f); err != nil {
		policy.fail(callWriteFailed)
		if policy.writeErr != nil {
			return zero, fmt.Errorf("%w: %w", policy.writeErr, err)
		}
		return zero, err
	}

	// ctxDone 在有 ctx 时参与等待；nil channel 在 select 中永远阻塞。
	var ctxDone <-chan struct{}
	if req.ctx != nil {
		ctxDone = req.ctx.Done()
	}

	select {
	case res, ok := <-ch:
		if !ok {
			policy.fail(callTimeout)
			return zero, policy.timeoutErr
		}
		if res.Err != nil {
			if errors.Is(res.Err, errNodeClosed) {
				policy.fail(callAborted)
			} else {
				policy.fail(callRejected)
			}
			return zero, res.Err
		}
		release = !policy.keepPort
		return res.Val, nil
	case <-ctxDone:
		policy.fail(callCanceled)
		return zero, req.ctx.Err()
	case <-time.After(req.timeout):
		policy.fail(callTimeout)
		return zero, policy.timeoutErr
	}
}
