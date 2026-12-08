package switcher

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
	"github.com/stretchr/testify/require"
)

func findEvent(t *testing.T, out *captureBuffer, event string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		if rec["event"] == event {
			return rec
		}
	}
	return nil
}

func TestConnLifecycleLogs(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	pc1, pc2 := packet.Pipe()
	go s.ServeConn(pc2)
	lnk, ip := testDialLink(t, pc1, "lifecycle", "testpswd")
	require.NotZero(t, ip)

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvConnOpen)) == 1
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, lnk.Close())

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvConnClose)) == 1
	}, 2*time.Second, 10*time.Millisecond)

	require.Equal(t, 1, countEvent(t, &out, string(EvConnOpen)))
	require.Equal(t, 1, countEvent(t, &out, string(EvConnClose)))
	require.NotContains(t, out.String(), "context serve ended")
	require.NotContains(t, out.String(), "context attached")
	require.NotContains(t, out.String(), "context detached")

	rec := findEvent(t, &out, string(EvConnClose))
	require.NotNil(t, rec)
	require.Equal(t, "switcher", rec["component"])
	require.EqualValues(t, ip, rec["ip"])
	require.Contains(t, []string{"client_closed", "conn_closed"}, rec["reason"])
	require.NotEmpty(t, rec["duration"])
}

func TestConnCloseRecordFields(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	ctx := newContext(7, nil, "counters", "", testLogger(&out))
	ctx.IP = 42
	ctx.AttachTime = time.Now().Add(-2 * time.Second)
	atomic.AddInt64(&ctx.Stats.BytesReceived, 100)
	atomic.AddInt64(&ctx.Stats.BytesSent, 200)
	atomic.StoreInt32(&ctx.Stats.StreamCount, 3)
	ctx.drops.spoofed.Add(4)
	ctx.drops.routeMiss.Add(5)
	ctx.drops.lateAck.Add(6)
	ctx.drops.sendFailed.Add(7)
	ctx.drops.quotaDenied.Add(8)

	s.logConnClose(ctx, "203.0.113.9", false, io.EOF)

	rec := findEvent(t, &out, string(EvConnClose))
	require.NotNil(t, rec)
	require.Equal(t, "client_closed", rec["reason"])
	require.EqualValues(t, 42, rec["ip"])
	require.Equal(t, float64(100), rec["bytes_in"])
	require.Equal(t, float64(200), rec["bytes_out"])
	require.Equal(t, float64(3), rec["streams"])
	require.Equal(t, float64(4), rec["spoofed"])
	require.Equal(t, float64(5), rec["route_miss"])
	require.Equal(t, float64(6), rec["late_ack"])
	require.Equal(t, float64(7), rec["send_failed"])
	require.Equal(t, float64(8), rec["quota_denied"])
}

func TestClassifyCloseReason(t *testing.T) {
	tests := []struct {
		name       string
		reason     string
		panicked   bool
		err        error
		wantReason string
		wantLevel  slog.Level
	}{
		{name: "nil", err: nil, wantReason: "closed", wantLevel: slog.LevelInfo},
		{name: "eof", err: io.EOF, wantReason: "client_closed", wantLevel: slog.LevelInfo},
		{name: "net closed", err: net.ErrClosed, wantReason: "conn_closed", wantLevel: slog.LevelInfo},
		{name: "context closed", err: errContextClosed, wantReason: "context_closed", wantLevel: slog.LevelInfo},
		{name: "write failed", err: link.ErrWriteFailed, wantReason: "write_failed", wantLevel: slog.LevelWarn},
		{name: "wrapped write failed", err: errors.Join(link.ErrWriteFailed, io.ErrClosedPipe), wantReason: "write_failed", wantLevel: slog.LevelWarn},
		{name: "generic read error", err: errors.New("protocol boom"), wantReason: "read_error", wantLevel: slog.LevelWarn},
		{name: "panic", panicked: true, err: nil, wantReason: "panic", wantLevel: slog.LevelWarn},
		{name: "override takeover", reason: "domain_replaced", err: io.EOF, wantReason: "domain_replaced", wantLevel: slog.LevelInfo},
		{name: "override shutdown", reason: "server_shutdown", err: io.EOF, wantReason: "server_shutdown", wantLevel: slog.LevelInfo},
		{name: "override panic", reason: "panic", err: nil, wantReason: "panic", wantLevel: slog.LevelWarn},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := newContext(1, nil, "classify", "", nil)
			if tt.reason != "" {
				ctx.setCloseReason(tt.reason)
			}
			reason, level := classifyCloseReason(ctx, tt.panicked, tt.err)
			require.Equal(t, tt.wantReason, reason)
			require.Equal(t, tt.wantLevel, level)
		})
	}
}

func TestConnCloseReasonPanic(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	s.OnContextStart = func(*Context) { panic("boom") }
	t.Cleanup(func() { _ = s.Close() })

	pc1, pc2 := packet.Pipe()
	go s.ServeConn(pc2)
	lnk, _ := testDialLink(t, pc1, "panicky", "testpswd")
	t.Cleanup(func() { _ = lnk.Close() })

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvConnClose)) == 1
	}, 2*time.Second, 10*time.Millisecond)

	require.Equal(t, 1, countEvent(t, &out, string(EvPanicRecovered)))
	rec := findEvent(t, &out, string(EvConnClose))
	require.NotNil(t, rec)
	require.Equal(t, "panic", rec["reason"])
}

func TestConnCloseReasonServerShutdown(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	pc1, pc2 := packet.Pipe()
	go s.ServeConn(pc2)
	lnk, _ := testDialLink(t, pc1, "shutdown", "testpswd")
	t.Cleanup(func() { _ = lnk.Close() })

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvConnOpen)) == 1
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, s.Close())

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvConnClose)) == 1
	}, 2*time.Second, 10*time.Millisecond)
	rec := findEvent(t, &out, string(EvConnClose))
	require.NotNil(t, rec)
	require.Equal(t, "server_shutdown", rec["reason"])
}

func TestConnCloseReasonDomainReplaced(t *testing.T) {
	var out captureBuffer
	cfg := DefaultLogConfig()
	cfg.Registry = slog.LevelInfo
	s := NewServer("testpswd", testLogger(&out), &cfg)
	s.registry.domainPingTimeout = 50 * time.Millisecond
	t.Cleanup(func() { _ = s.Close() })

	handshakeOnly(t, s, "dup")
	handshakeOnly(t, s, "dup")

	require.Eventually(t, func() bool {
		rec := findEvent(t, &out, string(EvConnClose))
		return rec != nil && rec["reason"] == "domain_replaced"
	}, 3*time.Second, 10*time.Millisecond)
	require.NotNil(t, findEvent(t, &out, string(EvDomainTakeover)))
}
