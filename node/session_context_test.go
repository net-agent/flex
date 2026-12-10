package node

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/stretchr/testify/require"
)

// newGatedConnectorWithGate 包装 newTestConnectorWithServerHook：第 2 次及之后的连接调用会
// 阻塞在 gate 上，直到调用 release。用于稳定地制造"重连中"状态。
func newGatedConnectorWithGate(hook func(*Node)) (connector func() (packet.Conn, error), getServers func() []*Node, release func()) {
	var once atomic.Bool
	gate := make(chan struct{})
	release = func() {
		if once.CompareAndSwap(false, true) {
			close(gate)
		}
	}

	var calls atomic.Int64
	inner, getServers := newTestConnectorWithServerHook(hook)
	connector = func() (packet.Conn, error) {
		if calls.Add(1) > 1 {
			<-gate
		}
		return inner()
	}
	return connector, getServers, release
}

func waitSessionNodeCleared(t *testing.T, s *Session) {
	t.Helper()
	require.Eventually(t, func() bool { return s.GetNode() == nil },
		2*time.Second, time.Millisecond, "session node did not clear after disconnect")
}

func TestSessionDialContextWaitsForReconnect(t *testing.T) {
	connector, getServers, release := newGatedConnectorWithGate(func(n *Node) {
		// hook 在 server goroutine 中执行：只做预注册，不在子 goroutine 断言。
		_, _ = n.Listen(80)
	})

	s := NewSession(connector, testSessionConfig())
	s.SetConnectTimeout(time.Second)
	s.conn.enable()
	go s.Serve()
	defer s.Close()

	waitSessionReady(t, s)
	servers := getServers()
	servers[0].Close()
	waitSessionNodeCleared(t, s)

	type dialResult struct {
		st  *stream.Stream
		err error
	}
	done := make(chan dialResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st, err := s.DialContext(ctx, "2:80")
		done <- dialResult{st: st, err: err}
	}()

	select {
	case r := <-done:
		t.Fatalf("DialContext returned before reconnect: %v", r.err)
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.NotNil(t, r.st)
		require.NoError(t, r.st.Close())
	case <-time.After(5 * time.Second):
		t.Fatal("DialContext did not resume after reconnect")
	}
}

func TestSessionDialContextDeadlineWhileReconnecting(t *testing.T) {
	connector, getServers, release := newGatedConnectorWithGate(nil)

	s := NewSession(connector, testSessionConfig())
	s.SetConnectTimeout(time.Second)
	s.conn.enable()
	go s.Serve()
	defer s.Close()

	waitSessionReady(t, s)
	servers := getServers()
	servers[0].Close()
	waitSessionNodeCleared(t, s)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := s.DialContext(ctx, "2:80")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	release()
	waitSessionReady(t, s)
}

func TestSessionDialContextSessionClosed(t *testing.T) {
	connector, getServers, release := newGatedConnectorWithGate(nil)

	s := NewSession(connector, testSessionConfig())
	s.SetConnectTimeout(time.Second)
	s.conn.enable()
	go s.Serve()
	defer s.Close()

	waitSessionReady(t, s)
	servers := getServers()
	servers[0].Close()
	waitSessionNodeCleared(t, s)

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.DialContext(ctx, "2:80")
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("DialContext returned before Session.Close: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, s.Close())
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrSessionClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("DialContext did not return after Session.Close")
	}
	release()
}

func TestSessionDialContextDoesNotRetryRejectedDial(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())
	s.conn.enable()
	go s.Serve()
	defer s.Close()

	waitSessionReady(t, s)

	// 对端节点没有监听 80：这是业务拒绝，不能等待重连重试。
	// 传 nil ctx 等价于 context.Background()，同时覆盖默认值路径。
	_, err := s.DialContext(nil, "2:80")
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrSessionDisconnected)
	require.ErrorContains(t, err, "listener not found")
}

func TestSessionDialContextColdStartUsesContext(t *testing.T) {
	// Serve 未启动：DialContext 只受 ctx 约束，不应套用 SetConnectTimeout。
	s := NewSession(nil, SessionConfig{})
	s.SetConnectTimeout(10 * time.Millisecond)
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := s.DialContext(ctx, "1:80")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestSessionPingDomainContext(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())
	s.conn.enable()
	go s.Serve()
	defer s.Close()

	waitSessionReady(t, s)

	rtt, err := s.PingDomainContext(context.Background(), "testclient", time.Second)
	require.NoError(t, err)
	require.Less(t, rtt, time.Second)

	// nil ctx 等价于 context.Background()，覆盖默认值路径。
	_, err = s.PingDomainContext(nil, "testclient", time.Second)
	require.NoError(t, err)
}

func TestSessionPingDomainContextCanceled(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.PingDomainContext(ctx, "", time.Second)
	require.ErrorIs(t, err, context.Canceled)
}
