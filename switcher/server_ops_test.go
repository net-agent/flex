package switcher

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	domainpkg "github.com/net-agent/flex/v4/internal/domain"
	"github.com/net-agent/flex/v4/link"
	"github.com/stretchr/testify/require"
)

func TestServerLifecycleLogs(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.Serve(l) }()

	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvServerStarted)) == 1
	}, 2*time.Second, 10*time.Millisecond)
	started := findEvent(t, &out, string(EvServerStarted))
	require.NotEmpty(t, started["addr"])

	require.NoError(t, s.Close())
	require.Eventually(t, func() bool {
		return countEvent(t, &out, string(EvServerStopped)) == 1
	}, 2*time.Second, 10*time.Millisecond)
}

func TestServerAcceptErrorLog(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	err := s.Serve(&testAcceptErrListener{err: errors.New("accept boom")})
	require.Error(t, err)
	require.Equal(t, 1, countEvent(t, &out, string(EvServerAcceptError)))
}

func TestConfigChangeLogs(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { _ = s.Close() })

	s.SetLimits(Limits{MaxConnections: 10, MaxStreamsPerContext: 20, MaxPresenceSubscriptions: 30})
	s.SetSchedulerConfig(SchedulerConfig{Policy: SchedulerPolicyPackets, QuantumPackets: 2})

	require.Equal(t, 2, countEvent(t, &out, string(EvConfigChanged)))
}

func TestAuthFailureReason(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "invalid domain", err: domainpkg.ErrInvalidDomain, want: "invalid_domain"},
		{name: "replay", err: link.ErrHandshakeReplay, want: "replay"},
		{name: "version", err: link.ErrHandshakeVersion, want: "version"},
		{name: "rejected", err: link.ErrHandshakeRejected, want: "rejected"},
		{name: "generic", err: errors.New("boom"), want: "handshake"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, authFailureReason(tt.err))
		})
	}
}

func TestStatsDropCounters(t *testing.T) {
	var out captureBuffer
	s := NewServer("testpswd", testLogger(&out), nil)
	t.Cleanup(func() { s.presence.stop() })

	ctx := NewContext(1, nil, "stats", "", nil)
	ctx.IP = 5
	ctx.drops.spoofed.Add(2)
	ctx.drops.routeMiss.Add(3)
	ctx.drops.lateAck.Add(4)
	ctx.drops.sendFailed.Add(5)
	ctx.drops.quotaDenied.Add(6)

	s.registry.ipMu.Lock()
	s.registry.ipIndex[ctx.IP] = ctx
	s.registry.ipMu.Unlock()
	t.Cleanup(func() {
		s.registry.ipMu.Lock()
		delete(s.registry.ipIndex, ctx.IP)
		s.registry.ipMu.Unlock()
	})

	stats := s.GetStats()
	require.EqualValues(t, 2, stats.SpoofedFrames)
	require.EqualValues(t, 3, stats.RouteMisses)
	require.EqualValues(t, 4, stats.LateAcks)
	require.EqualValues(t, 5, stats.SendFailures)
	require.EqualValues(t, 6, stats.QuotaDenied)

	clients := s.GetClients()
	require.Len(t, clients, 1)
	require.EqualValues(t, 2, clients[0].Stats.SpoofedFrames)
	require.EqualValues(t, 6, clients[0].Stats.QuotaDenied)
}

func TestIPLimiterReasons(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := newIPLimiter(1, 1)
	l.now = func() time.Time { return now }

	ok, reason := l.allowReason("10.0.0.1")
	require.True(t, ok)
	require.Equal(t, limitReasonOK, reason)
	ok, reason = l.allowReason("10.0.0.1")
	require.False(t, ok)
	require.Equal(t, limitReasonRate, reason)

	full := newIPLimiter(1, 1)
	full.now = func() time.Time { return now }
	full.lastSweep = now
	for i := 0; i < ipLimiterMaxEntries; i++ {
		full.buckets[fmt.Sprintf("ip-%d", i)] = &ipBucket{tokens: 1, lastSeen: now}
	}
	ok, reason = full.allowReason("new-ip")
	require.False(t, ok)
	require.Equal(t, limitReasonTableFull, reason)
}
