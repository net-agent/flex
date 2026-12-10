package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestConnManager(t *testing.T) *connManager {
	t.Helper()
	m := newConnManager(nil, SessionConfig{})
	t.Cleanup(func() { _ = m.close() })
	return m
}

func setTestNode(t *testing.T, m *connManager, n *Node) {
	t.Helper()
	m.mu.Lock()
	m.setNodeLocked(n)
	m.mu.Unlock()
}

func TestCallOnNodeSuccess(t *testing.T) {
	m := newTestConnManager(t)
	n := New(nil)
	defer n.Close()
	setTestNode(t, m, n)

	v, err := callOnNode(m, nil, func(got *Node) (int, error) {
		require.Same(t, n, got)
		return 7, nil
	})
	require.NoError(t, err)
	require.Equal(t, 7, v)
}

func TestCallOnNodeReturnsBusinessError(t *testing.T) {
	m := newTestConnManager(t)
	n := New(nil)
	defer n.Close()
	setTestNode(t, m, n)

	want := errors.New("listener not found")
	var calls atomic.Int32
	_, err := callOnNode(m, context.Background(), func(*Node) (int, error) {
		calls.Add(1)
		return 0, want
	})
	require.ErrorIs(t, err, want)
	require.Equal(t, int32(1), calls.Load(), "business errors must not be retried")
}

func TestCallOnNodeRetriesAfterNodeGone(t *testing.T) {
	m := newTestConnManager(t)
	oldNode := New(nil)
	newNode := New(nil)
	defer oldNode.Close()
	defer newNode.Close()
	setTestNode(t, m, oldNode)

	firstAttempt := make(chan struct{})
	go func() {
		<-firstAttempt
		m.mu.Lock()
		m.setNodeLocked(nil)
		m.setNodeLocked(newNode)
		m.mu.Unlock()
	}()

	var calls atomic.Int32
	v, err := callOnNode(m, context.Background(), func(n *Node) (int, error) {
		calls.Add(1)
		if n == oldNode {
			close(firstAttempt)
			return 0, errNodeClosed
		}
		return 42, nil
	})
	require.NoError(t, err)
	require.Equal(t, 42, v)
	require.Equal(t, int32(2), calls.Load())
}

func TestCallOnNodeStopsWhenContextEndsWhileWaiting(t *testing.T) {
	m := newTestConnManager(t)
	n := New(nil)
	defer n.Close()
	setTestNode(t, m, n)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := callOnNode(m, ctx, func(*Node) (int, error) {
		return 0, errNodeClosed
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestNodeGoneClassification(t *testing.T) {
	open := New(nil)
	defer open.Close()
	closed := New(nil)
	require.NoError(t, closed.Close())

	tests := []struct {
		name string
		node *Node
		err  error
		want bool
	}{
		{name: "nil node", node: nil, err: nil, want: true},
		{name: "closed node", node: closed, err: errors.New("read failed"), want: true},
		{name: "node closed sentinel", node: open, err: errNodeClosed, want: true},
		{name: "dispatcher stopped", node: open, err: ErrNodeIsStopped, want: true},
		{name: "writer nil", node: open, err: ErrWriterIsNil, want: true},
		{name: "link writer closed", node: open, err: fmt.Errorf("send: %w", link.ErrWriterClosed), want: true},
		{name: "net closed", node: open, err: fmt.Errorf("send: %w", net.ErrClosed), want: true},
		{name: "closed pipe", node: open, err: io.ErrClosedPipe, want: true},
		{name: "context canceled is not node gone", node: open, err: context.Canceled, want: false},
		{name: "business error", node: open, err: errors.New("listener not found"), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, nodeGone(tc.node, tc.err))
		})
	}
}

func TestWaitNodeContextReturnsCurrentNode(t *testing.T) {
	m := newTestConnManager(t)
	n := New(nil)
	defer n.Close()
	setTestNode(t, m, n)

	got, err := m.waitNodeContext(context.Background())
	require.NoError(t, err)
	require.Same(t, n, got)
}

func TestWaitNodeContextClosedSession(t *testing.T) {
	m := newTestConnManager(t)
	require.NoError(t, m.close())

	_, err := m.waitNodeContext(context.Background())
	require.ErrorIs(t, err, ErrSessionClosed)
}

func TestWaitNodeContextCanceled(t *testing.T) {
	m := newTestConnManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := m.waitNodeContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestWaitNodeAfterReturnsReplacement(t *testing.T) {
	m := newTestConnManager(t)
	oldNode := New(nil)
	newNode := New(nil)
	defer oldNode.Close()
	defer newNode.Close()

	setTestNode(t, m, oldNode)
	setTestNode(t, m, newNode)

	got, err := m.waitNodeAfter(context.Background(), oldNode)
	require.NoError(t, err)
	require.Same(t, newNode, got)
}

func TestWaitNodeAfterWaitsForReplacement(t *testing.T) {
	m := newTestConnManager(t)
	oldNode := New(nil)
	newNode := New(nil)
	defer oldNode.Close()
	defer newNode.Close()
	setTestNode(t, m, oldNode)

	type result struct {
		node *Node
		err  error
	}
	done := make(chan result, 1)
	go func() {
		node, err := m.waitNodeAfter(context.Background(), oldNode)
		done <- result{node: node, err: err}
	}()

	setTestNode(t, m, nil)
	setTestNode(t, m, newNode)

	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.Same(t, newNode, r.node)
	case <-time.After(2 * time.Second):
		t.Fatal("waitNodeAfter did not observe the replacement")
	}
}

func TestWaitNodeAfterContextAndClosed(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		m := newTestConnManager(t)
		oldNode := New(nil)
		defer oldNode.Close()
		setTestNode(t, m, oldNode)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := m.waitNodeAfter(ctx, oldNode)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("context ends while waiting", func(t *testing.T) {
		m := newTestConnManager(t)
		oldNode := New(nil)
		defer oldNode.Close()
		setTestNode(t, m, oldNode)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := m.waitNodeAfter(ctx, oldNode)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("session closed", func(t *testing.T) {
		m := newTestConnManager(t)
		oldNode := New(nil)
		defer oldNode.Close()
		setTestNode(t, m, oldNode)

		require.NoError(t, m.close())
		_, err := m.waitNodeAfter(context.Background(), oldNode)
		require.ErrorIs(t, err, ErrSessionClosed)
	})
}

func TestControlRoundTripContextCanceled(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		n, _ := newTappedNode(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := controlRoundTrip(n, n.dialer.portm, &n.dialer.pending, controlRequest{
			ctx:     ctx,
			cmd:     wire.CmdOpenStream,
			dst:     wire.SwitcherAddr,
			timeout: time.Second,
		}, controlPolicy{
			poolName:   "test",
			module:     "test",
			op:         "test",
			timeoutErr: ErrWaitResponseTimeout,
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 0, n.dialer.portm.InUse(), "canceled before allocation must not leak a port")
	})

	t.Run("canceled while waiting for ack", func(t *testing.T) {
		n, _ := newTappedNode(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := controlRoundTrip(n, n.dialer.portm, &n.dialer.pending, controlRequest{
				ctx:     ctx,
				cmd:     wire.CmdOpenStream,
				dst:     wire.SwitcherAddr,
				timeout: 5 * time.Second,
			}, controlPolicy{
				poolName:   "test",
				module:     "test",
				op:         "test",
				timeoutErr: ErrWaitResponseTimeout,
			})
			errCh <- err
		}()

		require.Eventually(t, func() bool { return n.dialer.pending.Len() == 1 },
			2*time.Second, time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("control round trip did not return on context cancellation")
		}
		require.Equal(t, 0, n.dialer.portm.InUse())
	})
}

func TestNodeCloseAbortsInflightControlCalls(t *testing.T) {
	// Node.Close 与在途请求存在竞态：请求可能先看到 pending 被 drain
	// （errNodeClosed），也可能正在写 link 而先看到写失败（link.ErrWriterClosed）。
	// 两者都属于"连接已消亡"，调用方只需确保立即返回而不是挂到超时。
	requireGoneError := func(t *testing.T, err error) {
		t.Helper()
		ok := errors.Is(err, errNodeClosed) ||
			errors.Is(err, link.ErrWriterClosed) ||
			errors.Is(err, net.ErrClosed) ||
			errors.Is(err, io.ErrClosedPipe)
		require.True(t, ok, "expected a connection-gone error, got %v", err)
	}

	t.Run("dial", func(t *testing.T) {
		n, _ := newTappedNode(t)
		errCh := make(chan error, 1)
		go func() {
			_, err := n.DialIP(2, 80)
			errCh <- err
		}()

		require.Eventually(t, func() bool { return n.dialer.pending.Len() == 1 },
			2*time.Second, time.Millisecond)
		require.NoError(t, n.Close())

		select {
		case err := <-errCh:
			requireGoneError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight dial did not return after Node.Close")
		}
		require.Equal(t, 0, n.dialer.portm.InUse(), "port must be released")
	})

	t.Run("dial after close", func(t *testing.T) {
		n, _ := newTappedNode(t)
		require.NoError(t, n.Close())

		_, err := n.DialIP(2, 80)
		require.ErrorIs(t, err, errNodeClosed)
	})

	t.Run("ping", func(t *testing.T) {
		n, _ := newTappedNode(t)
		errCh := make(chan error, 1)
		go func() {
			_, err := n.PingDomain("", time.Second)
			errCh <- err
		}()

		require.Eventually(t, func() bool { return n.pinger.pending.Len() == 1 },
			2*time.Second, time.Millisecond)
		require.NoError(t, n.Close())

		select {
		case err := <-errCh:
			requireGoneError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight ping did not return after Node.Close")
		}
		require.Equal(t, 0, n.pinger.portm.InUse(), "port must be released")
	})
}
