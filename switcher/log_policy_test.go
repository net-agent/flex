package switcher

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/require"
)

type captureBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *captureBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *captureBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func countEvent(t *testing.T, out *captureBuffer, event string) int {
	t.Helper()
	n := 0
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		if rec["event"] == event {
			n++
		}
	}
	return n
}

func testLogger(out *captureBuffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestModuleLoggerLevelVar(t *testing.T) {
	var out captureBuffer
	base := testLogger(&out)
	lv := logging.NewLevelVar(slog.LevelInfo)
	logger := logging.NewModuleLogger(base, lv, "dyn")

	logger.Event(slog.LevelDebug, string(EvRouteMiss), "hidden")
	require.NotContains(t, out.String(), "hidden")

	lv.Set(slog.LevelDebug)
	logger.Event(slog.LevelDebug, string(EvRouteMiss), "shown")
	require.Contains(t, out.String(), "shown")
}

func TestServerSetLogLevel(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	require.True(t, s.SetLogLevel("router", slog.LevelDebug))
	level, ok := s.LogLevel("router")
	require.True(t, ok)
	require.Equal(t, slog.LevelDebug, level)

	require.False(t, s.SetLogLevel("missing", slog.LevelDebug))
	_, ok = s.LogLevel("missing")
	require.False(t, ok)
}

func TestDefaultLogConfig(t *testing.T) {
	cfg := DefaultLogConfig()
	require.Equal(t, slog.LevelInfo, cfg.Server)
	require.Equal(t, slog.LevelInfo, cfg.Registry)
	require.Equal(t, slog.LevelWarn, cfg.Router)
	require.Equal(t, slog.LevelWarn, cfg.Context)
	require.Equal(t, slog.LevelWarn, cfg.Presence)
}

func TestSendFailedLogSampled(t *testing.T) {
	var out captureBuffer
	logger := testLogger(&out)

	serverConn, peerConn := packet.Pipe()
	lnk := link.NewDirectWithConfig(linkTransport(serverConn), link.Config{LegacyWire: true})
	ctx := newContext(1, lnk, "broken", "", logger)
	ctx.IP = 10
	ctx.markReady()
	require.NoError(t, lnk.Close())
	t.Cleanup(func() {
		_ = peerConn.Close()
		ctx.release()
	})

	for i := 0; i < 2; i++ {
		f, err := wire.NewData(wire.Addr{IP: 10}, wire.Addr{IP: 20, Port: 1}, []byte("x"))
		require.NoError(t, err)
		require.Error(t, ctx.SendFrame(f))
	}

	require.Equal(t, 1, countEvent(t, &out, string(EvSendFailed)))
	require.EqualValues(t, 2, ctx.drops.sendFailed.Load())
}

func TestAuthFailedLogSampled(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	for i := 0; i < 5; i++ {
		c1, c2 := packet.Pipe()
		go s.ServeConn(c2)
		_ = c1.Close()
	}

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvAuthFailed)) >= 1
	}, 3*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, countEvent(t, &out, string(EvAuthFailed)),
		"auth failures from one IP must be sampled")
}

func assertAdmissionRemoteIP(t *testing.T, out *captureBuffer, event, wantIP string) {
	t.Helper()
	rec := findEvent(t, out, event)
	require.NotNil(t, rec, "missing %s record", event)
	got, ok := rec["remote_ip"].(string)
	require.True(t, ok, "%s must carry a string remote_ip: %v", event, rec)
	require.Equal(t, wantIP, got)
	require.NotContains(t, rec, "ip", "%s must not carry a virtual ip field", event)
}

// TestAdmissionLogsUseRemoteIP covers the P0 schema: records emitted before a
// virtual IP exists must label the peer address remote_ip, never ip.
func TestAdmissionLogsUseRemoteIP(t *testing.T) {
	const remote = "192.0.2.10"
	newRawConn := func() *testRawConn {
		return &testRawConn{remote: &net.TCPAddr{IP: net.ParseIP(remote), Port: 40000}}
	}

	t.Run("auth_failed", func(t *testing.T) {
		var out captureBuffer
		s := NewServer("testpswd", testLogger(&out), nil)
		t.Cleanup(func() { _ = s.Close() })

		require.Error(t, s.ServeConn(newTestPacketConn(newRawConn())))
		assertAdmissionRemoteIP(t, &out, string(EvAuthFailed), remote)
	})

	t.Run("conn_rejected", func(t *testing.T) {
		var out captureBuffer
		s := NewServer("testpswd", testLogger(&out), nil)
		t.Cleanup(func() { _ = s.Close() })
		s.SetLimits(Limits{MaxConnections: 1})
		require.True(t, s.acquireConnSlot())

		require.ErrorIs(t, s.ServeConn(newTestPacketConn(newRawConn())), errTooManyConnections)
		assertAdmissionRemoteIP(t, &out, string(EvConnRejected), remote)
	})

	t.Run("limiter_table_full", func(t *testing.T) {
		var out captureBuffer
		s := NewServer("testpswd", testLogger(&out), nil)
		t.Cleanup(func() { _ = s.Close() })
		s.SetLimits(Limits{HandshakeRatePerIP: 1, HandshakeBurstPerIP: 1})

		now := time.Now()
		s.hsLimiter.mu.Lock()
		for i := 0; i < ipLimiterMaxEntries; i++ {
			s.hsLimiter.buckets[fmt.Sprintf("full-%d", i)] = &ipBucket{tokens: 1, lastSeen: now}
		}
		s.hsLimiter.mu.Unlock()

		require.ErrorIs(t, s.ServeConn(newTestPacketConn(newRawConn())), errRateLimited)
		assertAdmissionRemoteIP(t, &out, string(EvLimiterTableFull), remote)
	})
}

func TestQuotaDeniedLogSampled(t *testing.T) {
	var out captureBuffer
	ctx := newContext(1, nil, "quota", "", testLogger(&out))
	ctx.IP = 10
	ctx.markReady()
	ctx.addStream(10)

	rt := newPacketRouter(nil, testLogger(&out))
	rt.maxStreams.Store(1)

	req := packet.OpenStreamRequest{Domain: "target"}
	for i := 0; i < 3; i++ {
		f, err := wire.NewControl(
			wire.CmdOpenStream,
			wire.Addr{IP: ctx.IP},
			wire.Addr{IP: wire.MaxIP, Port: uint16(i + 1)},
			req.Encode(),
		)
		require.NoError(t, err)
		rt.handleOpenStream(ctx, f)
	}

	require.Equal(t, 1, countEvent(t, &out, string(EvQuotaDenied)))
	require.EqualValues(t, 3, ctx.drops.quotaDenied.Load())
}

func sendHotPathFrames(t *testing.T, lnk *link.Link, ip uint16) {
	t.Helper()
	for i := 0; i < 200; i++ {
		f, err := wire.NewData(wire.Addr{IP: ip + 1, Port: 1}, wire.Addr{IP: 900, Port: 2}, []byte("x"))
		require.NoError(t, err)
		require.NoError(t, lnk.SendFrame(f))
	}
	for i := 0; i < 200; i++ {
		f, err := wire.NewData(wire.Addr{IP: ip, Port: 1}, wire.Addr{IP: 901, Port: 2}, []byte("x"))
		require.NoError(t, err)
		require.NoError(t, lnk.SendFrame(f))
	}
	for i := 0; i < 200; i++ {
		f, err := wire.NewControl(
			wire.AckPingDomain,
			wire.Addr{IP: ip},
			wire.Addr{IP: wire.MaxIP, Port: uint16(i + 1)},
			nil,
		)
		require.NoError(t, err)
		require.NoError(t, lnk.SendFrame(f))
	}
}

func TestHotPathLogVolumeDefaultConfig(t *testing.T) {
	var out captureBuffer
	cfg := DefaultLogConfig()
	s := NewServer("testpswd", testLogger(&out), &cfg)
	t.Cleanup(func() { _ = s.Close() })

	pc1, pc2 := packet.Pipe()
	go s.ServeConn(pc2)
	lnk, ip := testDialLink(t, pc1, "hot", "testpswd")
	t.Cleanup(func() { _ = lnk.Close() })

	sendHotPathFrames(t, lnk, ip)

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvSpoofedSource)) >= 1
	}, 3*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)

	require.Equal(t, 1, countEvent(t, &out, string(EvSpoofedSource)),
		"spoofed source must be sampled to one record per connection per minute")
	require.Zero(t, countEvent(t, &out, string(EvRouteMiss)),
		"route miss is debug-only by default")
	require.Zero(t, countEvent(t, &out, string(EvLateAck)),
		"late ack is debug-only by default")
	require.Zero(t, countEvent(t, &out, string(EvSendFailed)))
}

func TestHotPathLogVolumeDebugConfig(t *testing.T) {
	var out captureBuffer
	cfg := DefaultLogConfig()
	cfg.Router = slog.LevelDebug
	s := NewServer("testpswd", testLogger(&out), &cfg)
	t.Cleanup(func() { _ = s.Close() })

	pc1, pc2 := packet.Pipe()
	go s.ServeConn(pc2)
	lnk, ip := testDialLink(t, pc1, "hotdbg", "testpswd")
	t.Cleanup(func() { _ = lnk.Close() })

	sendHotPathFrames(t, lnk, ip)

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvRouteMiss)) >= 1 &&
			countEvent(t, &out, string(EvLateAck)) >= 1
	}, 3*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)

	require.LessOrEqual(t, countEvent(t, &out, string(EvRouteMiss)), 5)
	require.LessOrEqual(t, countEvent(t, &out, string(EvLateAck)), 5)
}
