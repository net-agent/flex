package node

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeLogScopeSeparatesLinkAndStream(t *testing.T) {
	h := &captureHandler{}
	n := New(nil)
	n.SetLogger(slog.New(h))
	n.SetDomain("log-node")
	n.SetIP(1)
	defer n.Close()

	src := wire.Addr{IP: 2, Port: 100}
	dst := wire.Addr{IP: 1, Port: 80}
	s := stream.NewDialStreamWithEndpoint(n, "log-node", 1, 50000, "peer", 2, 100, 1024)
	require.NoError(t, n.streamHub.attachStreamWithLabel(s, wire.SID{Src: src, Dst: dst}.Uint64(), "2:100->1:80"))

	// A stream-package log must inherit the Node logger and stream identity.
	empty, err := wire.NewData(src, dst, nil)
	require.NoError(t, err)
	s.HandleData(empty)

	// A dispatcher log is link-scope even though the frame carries a SID.
	f, err := wire.NewControl(wire.CmdPingDomain, src, dst, nil)
	require.NoError(t, err)
	_ = n.dispatcher.dispatchFrame(f) // dispatcher not running: frame_dropped

	linkRec, ok := h.recordForMsg("dispatch buffer on stopped node")
	require.True(t, ok, "link-scope record missing")
	assert.Equal(t, "link", linkRec.attrs["scope"])
	assert.Equal(t, "node", linkRec.attrs["component"])
	assert.Equal(t, "dispatcher", linkRec.attrs["module"])
	assert.Equal(t, string(evFrameDropped), linkRec.attrs["event"])

	opened, ok := h.recordForEvent(string(evStreamOpened))
	require.True(t, ok, "stream_opened record missing")
	assert.Equal(t, "stream", opened.attrs["scope"])
	assert.Equal(t, "streamhub", opened.attrs["module"])
	assert.Equal(t, "2:100->1:80", opened.attrs["sid"])
	assert.NotEmpty(t, opened.attrs["stream_index"])
	assert.Equal(t, opened.attrs["link_id"], linkRec.attrs["link_id"], "both scopes must carry the same link_id")

	drop, ok := h.recordForMsg("drop empty data packet")
	require.True(t, ok, "stream-package log missing")
	assert.Equal(t, "stream", drop.attrs["scope"], "stream logger must be injected by the node")
	assert.Equal(t, "stream", drop.attrs["component"], "stream-package records own component=stream")
	assert.Equal(t, "stream", drop.attrs["module"])
	assert.Equal(t, "2:100->1:80", drop.attrs["sid"])
	assert.Equal(t, opened.attrs["link_id"], drop.attrs["link_id"])
	assert.Equal(t, n.GetDomain(), drop.attrs["domain"])
}

func TestStreamLoggerHasSingleSIDKey(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	n := New(nil)
	n.SetLogger(logger)
	n.SetDomain("log-node")
	n.SetIP(1)
	defer n.Close()

	src := wire.Addr{IP: 2, Port: 100}
	dst := wire.Addr{IP: 1, Port: 80}
	s := stream.NewDialStreamWithEndpoint(n, "log-node", 1, 50000, "peer", 2, 100, 1024)
	require.NoError(t, n.streamHub.attachStreamWithLabel(s, wire.SID{Src: src, Dst: dst}.Uint64(), "2:100->1:80"))

	empty, err := wire.NewData(src, dst, nil)
	require.NoError(t, err)
	s.HandleData(empty)

	var line string
	for _, candidate := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if strings.Contains(candidate, `"msg":"drop empty data packet"`) {
			line = candidate
			break
		}
	}
	require.NotEmpty(t, line, "stream-package log line missing")
	assert.Equal(t, 1, strings.Count(line, `"sid":`), "stream logger must not emit duplicate sid keys")
	assert.Contains(t, line, `"sid":"2:100->1:80"`)
	assert.Contains(t, line, `"scope":"stream"`)
}

func TestSessionLifecycleLoggingAndCleanClose(t *testing.T) {
	h := &captureHandler{}
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())
	s.SetLogger(slog.New(h))

	done := make(chan error, 1)
	s.conn.enable()
	go func() { done <- s.Serve() }()
	require.NoError(t, s.WaitReady(5*time.Second))

	l, err := s.Listen(8080)
	require.NoError(t, err)
	_ = l
	require.Eventually(t, func() bool { return h.hasEvent(string(evListenerRegistered)) },
		2*time.Second, time.Millisecond)

	s.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Close")
	}
	time.Sleep(20 * time.Millisecond)

	assert.Equal(t, SessionClosed, s.GetState())
	assert.Equal(t, int64(0), s.GetReconnectCount())
	assert.False(t, h.hasEvent(string(evSessionOffline)), "clean close must not emit session_offline")
	assert.False(t, h.contains("node disconnected"), "clean close must not emit a reconnect warning")

	started, ok := h.recordForEvent(string(evSessionStarted))
	require.True(t, ok, "session_started record missing")
	assert.Equal(t, "session", started.attrs["scope"])
	assert.Equal(t, "1000", started.attrs["backoff_initial_ms"])

	online, ok := h.recordForEvent(string(evSessionOnline))
	require.True(t, ok, "session_online record missing")
	assert.Equal(t, "session", online.attrs["scope"])
	assert.Equal(t, "1", online.attrs["attempt"])
	assert.Equal(t, "0", online.attrs["reconnects"])
	assert.NotEmpty(t, online.attrs["link_id"])
	assert.NotEmpty(t, online.attrs["epoch"])
	assert.NotEmpty(t, online.attrs["elapsed_ms"])
	assert.Equal(t, "testclient", online.attrs["domain"])

	linkRec, ok := h.recordForEvent(string(evNodeStarted))
	require.True(t, ok, "node_started record missing")
	assert.Equal(t, "link", linkRec.attrs["scope"])
	assert.Equal(t, "node", linkRec.attrs["module"])
	assert.Equal(t, online.attrs["link_id"], linkRec.attrs["link_id"])

	listener, ok := h.recordForEvent(string(evListenerRegistered))
	require.True(t, ok, "listener_registered record missing")
	assert.Equal(t, "link", listener.attrs["scope"])
	assert.Equal(t, "8080", listener.attrs["port"])
	assert.Equal(t, "false", listener.attrs["replay"])

	stopped, ok := h.recordForEvent(string(evNodeStopped))
	require.True(t, ok, "node_stopped record missing")
	assert.Equal(t, "link", stopped.attrs["scope"])
	assert.Equal(t, "session_closed", stopped.attrs["reason"])

	closed, ok := h.recordForEvent(string(evSessionClosed))
	require.True(t, ok, "session_closed record missing")
	assert.Equal(t, "session", closed.attrs["scope"])
	assert.Equal(t, "0", closed.attrs["reconnects"])
	assert.Equal(t, "session_closed", closed.attrs["reason"])
}

func TestSessionOfflineLogging(t *testing.T) {
	h := &captureHandler{}
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())
	s.SetLogger(slog.New(h))

	done := make(chan error, 1)
	s.conn.enable()
	go func() { done <- s.Serve() }()
	require.NoError(t, s.WaitReady(5*time.Second))

	_, err := s.Listen(80)
	require.NoError(t, err)

	servers := getServers()
	require.NotEmpty(t, servers)
	servers[0].Close()

	require.Eventually(t, func() bool { return h.hasEvent(string(evSessionOffline)) },
		2*time.Second, time.Millisecond, "disconnect should emit session_offline")
	rec, _ := h.recordForEvent(string(evSessionOffline))
	assert.Equal(t, "session", rec.attrs["scope"])
	assert.NotEmpty(t, rec.attrs["link_id"])
	assert.NotEmpty(t, rec.attrs["reason"])
	assert.NotEmpty(t, rec.attrs["duration_ms"])
	assert.NotEmpty(t, rec.attrs["streams"])
	assert.Equal(t, "1", rec.attrs["listeners"], "offline record must report listeners alive at link end")
	assert.Contains(t, []slog.Level{slog.LevelInfo, slog.LevelWarn}, rec.level)

	s.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Close")
	}
}

func TestConnectFailureLogging(t *testing.T) {
	h := &captureHandler{}
	s := NewSession(func() (packet.Conn, error) {
		return nil, errors.New("connector boom")
	}, testSessionConfig())
	s.SetLogger(slog.New(h))

	done := make(chan error, 1)
	s.conn.enable()
	go func() { done <- s.Serve() }()

	require.Eventually(t, func() bool { return h.hasEvent(string(evConnectFailed)) },
		2*time.Second, time.Millisecond, "connector failure should emit connect_failed")
	rec, _ := h.recordForEvent(string(evConnectFailed))
	assert.Equal(t, slog.LevelWarn, rec.level)
	assert.Equal(t, "session", rec.attrs["scope"])
	assert.Equal(t, "1", rec.attrs["attempt"])
	assert.Equal(t, "connect", rec.attrs["stage"])
	assert.Equal(t, "connect_error", rec.attrs["reason"])
	assert.Equal(t, "1000", rec.attrs["retry_in_ms"])
	assert.Equal(t, "testclient", rec.attrs["domain"])
	assert.Contains(t, rec.attrs["error"], "connector boom")
	assert.NotContains(t, rec.attrs, "link_id", "a pre-link failure must not inherit the previous link identity")

	s.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Close")
	}
}

func TestLogFieldSanitizesControlCharacters(t *testing.T) {
	got := logging.Field("a\nb\tc")
	assert.Equal(t, "a?b?c", got)

	long := strings.Repeat("x", 100)
	trimmed := logging.Field(long)
	assert.LessOrEqual(t, len(trimmed), 67, "field should be bounded even with UTF-8 ellipsis")
	assert.True(t, strings.HasPrefix(trimmed, "xxxxxxxx"), "field should keep a readable prefix")
}

func TestLogGateSuppressesAndReportsCount(t *testing.T) {
	var g logging.Gate
	t0 := time.Unix(1700000000, 0)

	ok, suppressed := g.Allow(t0, time.Minute)
	require.True(t, ok)
	assert.Zero(t, suppressed)

	for i := 0; i < 3; i++ {
		ok, suppressed = g.Allow(t0.Add(time.Duration(i+1)*time.Second), time.Minute)
		require.False(t, ok)
		assert.Zero(t, suppressed)
	}

	ok, suppressed = g.Allow(t0.Add(time.Minute), time.Minute)
	require.True(t, ok)
	assert.EqualValues(t, 3, suppressed)
}

func TestListenerLossLogsError(t *testing.T) {
	h := &captureHandler{}
	n := New(nil)
	n.SetLogger(slog.New(h))
	n.SetDomain("log-node")
	n.SetIP(1)
	defer n.Close()

	// Occupy the port so replaying a listener intent fails.
	ln, err := n.Listen(80)
	require.NoError(t, err)
	defer ln.Close()

	ls := newListenerSet(make(chan struct{}), func(uint16) {})
	_, err = ls.add(80, nil)
	require.NoError(t, err)
	ls.attachAll(n)

	rec, ok := h.recordForEvent(string(evListenerLost))
	require.True(t, ok, "listener_lost record missing")
	assert.Equal(t, slog.LevelError, rec.level)
	assert.Equal(t, "link", rec.attrs["scope"])
	assert.Equal(t, "80", rec.attrs["port"])
	assert.Equal(t, "1:80", rec.attrs["addr"])
	assert.Contains(t, rec.attrs["error"], "listen port is used")
}

func TestListenerReplayLogging(t *testing.T) {
	h := &captureHandler{}
	n := New(nil)
	n.SetLogger(slog.New(h))
	n.SetDomain("log-node")
	n.SetIP(1)
	defer n.Close()

	ls := newListenerSet(make(chan struct{}), func(uint16) {})
	_, err := ls.add(80, nil) // intent only: no live link, no log yet
	require.NoError(t, err)

	ls.attachAll(n)
	require.Equal(t, 1, h.countEvent(string(evListenerRegistered)), "replay must emit exactly one registration record")
	rec, _ := h.recordForEvent(string(evListenerRegistered))
	assert.Equal(t, "link", rec.attrs["scope"])
	assert.Equal(t, "80", rec.attrs["port"])
	assert.Equal(t, "1:80", rec.attrs["addr"])
	assert.Equal(t, "true", rec.attrs["replay"])
}

func TestSessionReconnectLogging(t *testing.T) {
	h := &captureHandler{}
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())
	s.SetLogger(slog.New(h))

	done := make(chan error, 1)
	s.conn.enable()
	go func() { done <- s.Serve() }()
	require.NoError(t, s.WaitReady(5*time.Second))

	_, err := s.Listen(80)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return h.hasEvent(string(evListenerRegistered)) },
		2*time.Second, time.Millisecond)

	servers := getServers()
	require.NotEmpty(t, servers)
	servers[0].Close()
	require.Eventually(t, func() bool { return h.hasEvent(string(evSessionOffline)) },
		2*time.Second, time.Millisecond)

	require.Eventually(t, func() bool { return h.countEvent(string(evSessionOnline)) >= 2 },
		5*time.Second, 10*time.Millisecond, "reconnect should emit a second session_online")
	require.Eventually(t, func() bool { return h.countEvent(string(evListenerRegistered)) >= 2 },
		2*time.Second, time.Millisecond, "reconnect should replay listeners")

	var online []captureRecord
	for _, rec := range h.snapshot() {
		if rec.attrs["event"] == string(evSessionOnline) {
			online = append(online, rec)
		}
	}
	require.Len(t, online, 2)
	assert.NotEqual(t, online[0].attrs["link_id"], online[1].attrs["link_id"], "reconnect must get a new link identity")
	assert.Equal(t, "2", online[1].attrs["attempt"])
	assert.Equal(t, "1", online[1].attrs["reconnects"])

	var replays []captureRecord
	for _, rec := range h.snapshot() {
		if rec.attrs["event"] == string(evListenerRegistered) {
			replays = append(replays, rec)
		}
	}
	require.Len(t, replays, 2)
	assert.Equal(t, "false", replays[0].attrs["replay"], "listener added while online is not a replay")
	assert.Equal(t, "true", replays[1].attrs["replay"], "listener re-registered after reconnect must be replay=true")

	s.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Close")
	}
}
