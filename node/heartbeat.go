package node

import (
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
)

type Heartbeat struct {
	host          *Node
	lastWriteTime atomic.Int64 // unix nano
	lastRTTNano   atomic.Int64 // 最近一次探活 RTT（nano）
	interval      time.Duration
	checker       func() error
}

func newHeartbeat(host *Node, interval time.Duration, checker func() error) *Heartbeat {
	h := &Heartbeat{
		host:     host,
		interval: interval,
		checker:  checker,
	}
	h.lastWriteTime.Store(time.Now().UnixNano())
	return h
}

// Touch 更新最后写入时间
func (h *Heartbeat) Touch() {
	h.lastWriteTime.Store(time.Now().UnixNano())
}

// SetChecker 设置探活回调
func (h *Heartbeat) SetChecker(fn func() error) {
	h.checker = fn
}

func (h *Heartbeat) run(ticker *time.Ticker, done <-chan struct{}, closeFunc func()) {
	for {
		select {
		case <-done:
			return
		case _, ok := <-ticker.C:
			if !ok {
				return
			}
		}

		last := h.lastWriteTime.Load()
		if time.Since(time.Unix(0, last)) < h.interval {
			continue
		}

		if h.checker == nil {
			h.host.logAt(slog.LevelError, logging.ScopeLink, moduleHeartbeat, evInvariantViolation, "aliveChecker is nil",
				"reason", "checker_nil")
			return
		}

		err := h.checker()
		if err != nil {
			atomic.AddInt64(&h.host.failures.HeartbeatFailed, 1)
			h.host.trace.heartbeatFail(err)
			h.host.logAt(slog.LevelWarn, logging.ScopeLink, moduleHeartbeat, evHeartbeatFailed, "check alive failed",
				"reason", "probe_failed",
				"rtt_ms", h.host.GetLastRTT().Milliseconds(),
				"interval_ms", h.interval.Milliseconds(),
				"error", err)
			closeFunc()
			return
		}
	}
}
