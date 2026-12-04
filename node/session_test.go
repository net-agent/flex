// Session 单元测试方案
//
// 测试策略：
//   - 使用 newTestConnector 创建可控的 connector，每次调用返回一对通过 packet.Pipe 互联的 packet.Conn
//   - server 端在 goroutine 中完成 v4 握手并创建 Node
//   - 使用 fakeListener 直接测试 bridge 内部的 select 分支（sl.done / sessionDone）
//   - 通过关闭 server 端 Node 触发断线，验证自动重连和 Listener 重新注册
//
// 覆盖目标（按函数）：
//   NewSession       — 基本创建
//   SetLogger        — nil 不变 / 非 nil 替换
//   GetNode          — nil / 非 nil
//   Listen           — Serve 前注册 | 端口重复 | 运行中注册+桥接 | 运行中 node.Listen 失败
//   Dial             — 冷启动等待首次连接 | 连接超时 | 已关闭 | 重连中 fail-fast | 正常委托
//   PingDomain       — 冷启动等待首次连接并代理到底层 Node
//   Watch            — 冷启动等待首次连接 | 超时返回错误但意图已记录 | 离线 Unwatch
//   WaitReady        — 已就绪 | 超时 | Session 已关闭 | 等待后就绪
//   Serve            — 启动前已关闭 | connector 失败+backoff 中 Close | 断线重连
//   Close            — 有活跃 Node | 无 Node | 幂等
//   bridge           — nl.Accept 错误退出 | 正常转发 | sl.done 退出 | session.done 退出
//   removeListener   — node 为 nil 仅删 map | 有 Node 时同时关闭底层 Listener
//   SessionListener  — Accept 正常 | Listener 关闭唤醒 | Session 关闭唤醒 | channel 关闭
//                      Close 正常+幂等 | 有 Node 时关闭底层 | Addr/Network/String
//
// 未覆盖：Serve 中 backoff 翻倍逻辑（需等待 ≥1s，性价比低）

package node

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/assert"
)

const testPassword = "testpass"

func testSessionConfig() SessionConfig {
	return SessionConfig{
		Domain:   "testclient",
		Password: testPassword,
		Mac:      "testmac",
	}
}

// newTestConnector 创建一个测试用的 connector，每次调用返回 packet.Conn。
// server 端在 goroutine 中完成握手并创建 Node。
// getServers 会等待所有 pending 的 server 创建完成后返回。
func newTestConnector() (connector func() (packet.Conn, error), getServers func() []*Node) {
	var mu sync.Mutex
	var servers []*Node
	var wg sync.WaitGroup

	acceptor := link.NewAcceptor(link.AcceptConfig{PSK: testPassword})
	connector = func() (packet.Conn, error) {
		c1, c2 := packet.Pipe()
		wg.Add(1)
		go func() {
			defer wg.Done()
			pending, hs, err := acceptor.Accept(transportFor(c2))
			if err != nil {
				c2.Close()
				return
			}
			lnk, err := pending.Respond(1)
			if err != nil {
				c2.Close()
				return
			}

			server := NewFromLink(lnk)
			server.SetIP(2)
			server.SetDomain(hs.Domain)
			go server.Serve()

			mu.Lock()
			servers = append(servers, server)
			mu.Unlock()
		}()
		return c1, nil
	}

	getServers = func() []*Node {
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		cp := make([]*Node, len(servers))
		copy(cp, servers)
		return cp
	}

	return
}

func TestNewSession(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	assert.NotNil(t, s)
	assert.Nil(t, s.conn.node)
	assert.NotNil(t, s.conn.listeners)
	assert.NotNil(t, s.conn.ready)
	assert.NotNil(t, s.conn.done)
	assert.NotNil(t, s.pres)
}

func TestSessionSetLogger(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	original := s.conn.logger

	// nil 不应改变 logger
	s.SetLogger(nil)
	assert.Same(t, original.Slog(), s.conn.logger.Slog())

	// 非 nil 应替换
	l := slog.Default()
	s.SetLogger(l)
	assert.Same(t, l, s.conn.logger.Slog())
}

func TestSessionGetNode(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	assert.Nil(t, s.GetNode())

	n := New(nil)
	s.conn.node = n
	assert.Equal(t, n, s.GetNode())
}

// --- Listen ---

func TestSessionListenBeforeServe(t *testing.T) {
	s := NewSession(nil, SessionConfig{})

	sl, err := s.Listen(80)
	assert.Nil(t, err)
	assert.NotNil(t, sl)
	assert.Equal(t, 1, s.conn.listeners.len())
}

func TestSessionListenDuplicatePort(t *testing.T) {
	s := NewSession(nil, SessionConfig{})

	_, err := s.Listen(80)
	assert.Nil(t, err)

	_, err = s.Listen(80)
	assert.Equal(t, ErrListenPortIsUsed, err)
}

func TestSessionListenWhileRunning(t *testing.T) {
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	s.conn.enable()
	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))

	// 在运行中注册 Listener
	sl, err := s.Listen(80)
	assert.Nil(t, err)

	// 从 server 端 dial 到 client 的 80 端口，验证桥接生效
	servers := getServers()
	st, err := servers[0].DialIP(1, 80)
	assert.Nil(t, err)

	conn, err := sl.Accept()
	assert.Nil(t, err)
	assert.NotNil(t, conn)

	conn.Close()
	st.Close()
}

// --- Dial ---

func TestSessionDialConnectTimeout(t *testing.T) {
	s := NewSession(nil, SessionConfig{}) // Serve 未启动，连接永远不会建立
	s.SetConnectTimeout(50 * time.Millisecond)

	_, err := s.Dial("1:80")
	assert.Equal(t, ErrSessionConnectTimeout, err)
}

func TestSessionDialClosed(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	s.Close()

	_, err := s.Dial("1:80")
	assert.Equal(t, ErrSessionClosed, err)
}

func TestSessionDialConnected(t *testing.T) {
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	s.conn.enable()
	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))

	servers := getServers()
	_, err := servers[0].Listen(80)
	assert.Nil(t, err)

	st, err := s.Dial("2:80")
	assert.Nil(t, err)
	assert.NotNil(t, st)
	st.Close()
}

// Dial 作为首个调用：触发懒连接并阻塞等待首次连接完成
func TestSessionDialWaitsInitialConnect(t *testing.T) {
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())
	s.SetConnectTimeout(2 * time.Second)
	go s.Serve()
	defer s.Close()

	// 对端尚未监听 80 端口：预期收到对端 ack 错误，证明首次连接已建立，
	// 而不是返回"未连接/连接超时"类错误
	_, err := s.Dial("2:80")
	assert.NotNil(t, err)
	assert.NotEqual(t, ErrSessionConnectTimeout, err)
	assert.NotEqual(t, ErrSessionDisconnected, err)
	assert.NotNil(t, s.GetNode())

	servers := getServers()
	_, err = servers[0].Listen(80)
	assert.Nil(t, err)

	st, err := s.Dial("2:80")
	assert.Nil(t, err)
	assert.NotNil(t, st)
	st.Close()
}

// PingDomain 作为首个调用：触发懒连接并等待首次连接完成
func TestSessionPingDomain(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())
	s.SetConnectTimeout(2 * time.Second)
	go s.Serve()
	defer s.Close()

	// server 节点的 domain 在握手中被设为客户端域名（见 newTestConnector）
	_, err := s.PingDomain("testclient", time.Second)
	assert.Nil(t, err)
}

// 重连中（曾经连接过）Dial 应 fail-fast
func TestSessionDialFailFastWhenReconnecting(t *testing.T) {
	gate := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	inner, getServers := newTestConnector()
	connector := func() (packet.Conn, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n > 1 {
			<-gate // 重连阻塞，模拟重连迟迟不成功
		}
		return inner()
	}

	s := NewSession(connector, testSessionConfig())
	s.SetConnectTimeout(time.Second)
	s.conn.enable()
	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))
	servers := getServers()
	servers[0].Close() // 触发断线

	// 等待 session 进入重连中（node 被清空）
	deadline := time.Now().Add(time.Second)
	for s.GetNode() != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	assert.Nil(t, s.GetNode())

	_, err := s.Dial("2:80")
	assert.Equal(t, ErrSessionDisconnected, err)

	// 放行重连，session 恢复
	close(gate)
	assert.Nil(t, s.WaitReady(5*time.Second))
}

// --- WaitReady ---

func TestSessionWaitReadyAlreadyReady(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	s.conn.node = New(nil) // 模拟已连接
	assert.Nil(t, s.WaitReady(time.Millisecond))
}

func TestSessionWaitReadyTimeout(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	err := s.WaitReady(50 * time.Millisecond)
	assert.Equal(t, ErrSessionDisconnected, err)
}

func TestSessionWaitReadySessionClosed(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	s.Close()
	err := s.WaitReady(5 * time.Second)
	assert.Equal(t, ErrSessionClosed, err)
}

func TestSessionWaitReadyBecomesReady(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	s.conn.enable()
	go s.Serve()
	defer s.Close()

	err := s.WaitReady(5 * time.Second)
	assert.Nil(t, err)
	assert.NotNil(t, s.GetNode())
}

// --- Serve ---

func TestSessionServeAlreadyClosed(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	s.Close()
	err := s.Serve()
	assert.Nil(t, err)
}

func TestSessionServeConnectorFails(t *testing.T) {
	connector := func() (packet.Conn, error) {
		return nil, errors.New("connect failed")
	}
	s := NewSession(connector, testSessionConfig())

	done := make(chan error, 1)
	go func() { done <- s.Serve() }()

	// 触发连接并等待进入 backoff
	s.conn.enable()
	time.Sleep(50 * time.Millisecond)

	// Close 应中断 backoff 等待
	s.Close()

	select {
	case err := <-done:
		assert.Nil(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Close")
	}
}

// --- Reconnect ---

func TestSessionReconnect(t *testing.T) {
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	// 先注册 Listener
	sl, err := s.Listen(80)
	assert.Nil(t, err)

	go s.Serve()
	defer s.Close()

	// 等待首次连接
	assert.Nil(t, s.WaitReady(5*time.Second))
	assert.Equal(t, int64(0), s.GetReconnectCount(), "no reconnect before first disconnect")

	servers := getServers()
	server1 := servers[0]

	// 通过 server1 dial 到 client，验证 Listener 工作
	st1, err := server1.DialIP(1, 80)
	assert.Nil(t, err)
	conn1, err := sl.Accept()
	assert.Nil(t, err)
	assert.NotNil(t, conn1)
	conn1.Close()
	st1.Close()

	// 关闭 server1 触发断线
	server1.Close()

	// 等待重连
	time.Sleep(100 * time.Millisecond)
	assert.Nil(t, s.WaitReady(5*time.Second))

	// 验证重连发生
	servers = getServers()
	assert.GreaterOrEqual(t, len(servers), 2)
	assert.Equal(t, int64(1), s.GetReconnectCount(), "disconnect should be counted")
	server2 := servers[1]

	// 通过 server2 dial，验证 Listener 被重新注册
	st2, err := server2.DialIP(1, 80)
	assert.Nil(t, err)
	conn2, err := sl.Accept()
	assert.Nil(t, err)
	assert.NotNil(t, conn2)
	conn2.Close()
	st2.Close()
}

// wireNode：Session 级 logger/trace 应注入每个新建的 Node，重连后依然生效
func TestSessionWiresLoggerAndTrace(t *testing.T) {
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	h := &captureHandler{}
	s.SetLogger(slog.New(h))

	opens := make(chan *stream.State, 8)
	closes := make(chan *stream.State, 8)
	s.SetTrace(&Trace{
		StreamOpen:   func(st *stream.State) { opens <- st },
		StreamClosed: func(st *stream.State) { closes <- st },
	})
	waitOpen := func(msg string) {
		t.Helper()
		select {
		case <-opens:
		case <-time.After(5 * time.Second):
			t.Fatal(msg)
		}
	}
	waitClose := func(msg string) {
		t.Helper()
		select {
		case <-closes:
		case <-time.After(5 * time.Second):
			t.Fatal(msg)
		}
	}

	sl, err := s.Listen(80)
	assert.Nil(t, err)
	defer sl.Close()

	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))

	// 首个 Node：logger/trace 已接线
	n1 := s.GetNode()
	assert.NotNil(t, n1)
	assert.Same(t, s.conn.logger.Slog(), n1.logger.Slog(), "session logger should be injected into node")
	assert.NotNil(t, n1.trace, "session trace should be injected into node")

	servers := getServers()
	st1, err := servers[0].DialIP(1, 80)
	assert.Nil(t, err)
	c1, err := sl.Accept()
	assert.Nil(t, err)
	waitOpen("StreamOpen should fire on session-wired node")
	c1.Close()
	st1.Close()
	waitClose("StreamClosed should fire at detach on session-wired node")

	// 断线重连后：重建的 Node 同样完成接线
	servers[0].Close()
	time.Sleep(100 * time.Millisecond)
	assert.Nil(t, s.WaitReady(5*time.Second))

	n2 := s.GetNode()
	assert.NotNil(t, n2)
	assert.NotSame(t, n1, n2, "reconnect should rebuild node")
	assert.Same(t, s.conn.logger.Slog(), n2.logger.Slog(), "session logger should be re-injected after reconnect")
	assert.NotNil(t, n2.trace, "session trace should be re-injected after reconnect")

	servers = getServers()
	assert.GreaterOrEqual(t, len(servers), 2)
	st2, err := servers[1].DialIP(1, 80)
	assert.Nil(t, err)
	c2, err := sl.Accept()
	assert.Nil(t, err)
	waitOpen("StreamOpen should still fire after reconnect")
	c2.Close()
	st2.Close()
	waitClose("StreamClosed should still fire at detach after reconnect")
}

// --- Close ---

func TestSessionCloseWithActiveNode(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	done := make(chan error, 1)
	s.conn.enable()
	go func() { done <- s.Serve() }()

	assert.Nil(t, s.WaitReady(5*time.Second))
	assert.NotNil(t, s.GetNode())

	s.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Close")
	}

	assert.Nil(t, s.GetNode())
}

func TestSessionCloseNilNode(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	assert.Nil(t, s.Close())
}

func TestSessionDoubleClose(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	assert.Nil(t, s.Close())
	assert.Nil(t, s.Close())
}

// --- SessionListener ---

func TestSessionListenerAccept(t *testing.T) {
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	sl, _ := s.Listen(80)
	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))

	servers := getServers()
	st, err := servers[0].DialIP(1, 80)
	assert.Nil(t, err)

	conn, err := sl.Accept()
	assert.Nil(t, err)
	assert.NotNil(t, conn)
	conn.Close()
	st.Close()
}

func TestSessionListenerAcceptOnListenerClose(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl, _ := s.Listen(80)

	done := make(chan error, 1)
	go func() {
		_, err := sl.Accept()
		done <- err
	}()

	time.Sleep(20 * time.Millisecond)
	sl.Close()

	select {
	case err := <-done:
		assert.Equal(t, ErrListenerClosed, err)
	case <-time.After(time.Second):
		t.Fatal("Accept did not return after listener Close")
	}
}

func TestSessionListenerAcceptOnSessionClose(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl, _ := s.Listen(80)

	done := make(chan error, 1)
	go func() {
		_, err := sl.Accept()
		done <- err
	}()

	time.Sleep(20 * time.Millisecond)
	s.Close()

	select {
	case err := <-done:
		assert.Equal(t, ErrSessionClosed, err)
	case <-time.After(time.Second):
		t.Fatal("Accept did not return after session Close")
	}
}

func TestSessionListenerAcceptChannelClosed(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl := &SessionListener{
		port:        80,
		sessionDone: s.conn.done,
		remove:      s.conn.removeListener,
		streams:     make(chan *stream.Stream, 1),
		done:        make(chan struct{}),
	}
	close(sl.streams)
	_, err := sl.Accept()
	assert.Equal(t, ErrListenerClosed, err)
}

func TestSessionListenerClose(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl, _ := s.Listen(80)
	assert.Equal(t, 1, s.conn.listeners.len())

	err := sl.Close()
	assert.Nil(t, err)
	assert.Equal(t, 0, s.conn.listeners.len())
}

func TestSessionListenerDoubleClose(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl, _ := s.Listen(80)

	assert.Nil(t, sl.Close())
	assert.Nil(t, sl.Close())
}

func TestSessionListenerCloseWithActiveNode(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	sl, _ := s.Listen(80)
	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))

	// 关闭 SessionListener 应同时关闭底层 node.Listener
	sl.Close()

	s.conn.mu.RLock()
	n := s.conn.node
	s.conn.mu.RUnlock()

	_, err := n.listenHub.getListenerByPort(80)
	assert.Equal(t, ErrListenerNotFound, err)
}

func TestSessionListenerAddr(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl, _ := s.Listen(80)

	assert.Equal(t, "flex", sl.(*SessionListener).Network())
	assert.Equal(t, "session:80", sl.(*SessionListener).String())
	assert.Equal(t, sl, sl.(*SessionListener).Addr())
}

func TestSessionListenWhileRunningNodeListenFails(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	s.conn.enable()
	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))

	// 先在底层 Node 上占用 port 80
	s.conn.mu.RLock()
	n := s.conn.node
	s.conn.mu.RUnlock()
	_, err := n.Listen(80)
	assert.Nil(t, err)

	// Session.Listen(80) 应失败并清理
	_, err = s.Listen(80)
	assert.Equal(t, ErrListenPortIsUsed, err)
	assert.Equal(t, 0, s.conn.listeners.len())
}

// --- bridge ---

// fakeListener 用于直接测试 bridge 的各个 select 分支
type fakeListener struct {
	ch   chan net.Conn
	done chan struct{}
}

func (f *fakeListener) Accept() (net.Conn, error) {
	select {
	case c := <-f.ch:
		return c, nil
	case <-f.done:
		return nil, errors.New("closed")
	}
}
func (f *fakeListener) Close() error   { close(f.done); return nil }
func (f *fakeListener) Addr() net.Addr { return nil }

func TestSessionBridgeListenerDone(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl := &SessionListener{
		port:        80,
		sessionDone: s.conn.done,
		remove:      s.conn.removeListener,
		streams:     make(chan *stream.Stream), // 0 容量，发送必阻塞
		done:        make(chan struct{}),
	}

	fl := &fakeListener{ch: make(chan net.Conn, 1), done: make(chan struct{})}

	bridgeDone := make(chan struct{})
	go func() {
		s.conn.listeners.bridge(sl, fl)
		close(bridgeDone)
	}()

	// 先关闭 sl.done，再送入 stream
	close(sl.done)
	st1, st2 := stream.Pipe()
	// st2 在后台响应 CmdClose，避免 st1.Close() 等待 CloseAck 超时
	go func() {
		buf := make([]byte, 1)
		st2.Read(buf)
		st2.CloseWrite()
	}()
	fl.ch <- st1

	select {
	case <-bridgeDone:
	case <-time.After(time.Second):
		t.Fatal("bridge did not exit on sl.done")
	}
}

func TestSessionBridgeSessionDone(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	sl := &SessionListener{
		port:        80,
		sessionDone: s.conn.done,
		remove:      s.conn.removeListener,
		streams:     make(chan *stream.Stream), // 0 容量
		done:        make(chan struct{}),
	}

	fl := &fakeListener{ch: make(chan net.Conn, 1), done: make(chan struct{})}

	bridgeDone := make(chan struct{})
	go func() {
		s.conn.listeners.bridge(sl, fl)
		close(bridgeDone)
	}()

	// 先关闭 session.done，再送入 stream
	s.Close()
	st1, st2 := stream.Pipe()
	// st2 在后台响应 CmdClose，避免 st1.Close() 等待 CloseAck 超时
	go func() {
		buf := make([]byte, 1)
		st2.Read(buf)
		st2.CloseWrite()
	}()
	fl.ch <- st1

	select {
	case <-bridgeDone:
	case <-time.After(time.Second):
		t.Fatal("bridge did not exit on s.conn.done")
	}
}

// --- removeListener ---

func TestSessionRemoveListenerNilNode(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	s.Listen(80)
	assert.Equal(t, 1, s.conn.listeners.len())

	s.conn.removeListener(80)
	assert.Equal(t, 0, s.conn.listeners.len())
}

// --- SessionState ---

func TestSessionStateString(t *testing.T) {
	assert.Equal(t, "ready", SessionReady.String())
	assert.Equal(t, "idle", SessionIdle.String())
	assert.Equal(t, "connecting", SessionConnecting.String())
	assert.Equal(t, "online", SessionOnline.String())
	assert.Equal(t, "closed", SessionClosed.String())
	assert.Equal(t, "unknown", SessionState(99).String())
}

func TestSessionInitialState(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	assert.Equal(t, SessionReady, s.GetState())
	assert.Equal(t, "", s.GetLastErr())
}

func TestSessionStateConnectingToOnline(t *testing.T) {
	connector, _ := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	var mu sync.Mutex
	var transitions []struct{ old, new_ SessionState }

	s.OnStateChange(func(old, new_ SessionState) {
		mu.Lock()
		transitions = append(transitions, struct{ old, new_ SessionState }{old, new_})
		mu.Unlock()
	})

	s.conn.enable()
	go s.Serve()

	assert.Nil(t, s.WaitReady(5*time.Second))
	assert.Equal(t, SessionOnline, s.GetState())
	assert.Equal(t, "", s.GetLastErr())

	mu.Lock()
	// Ready→Idle, Idle→Connecting, Connecting→Online
	assert.Len(t, transitions, 3)
	assert.Equal(t, SessionIdle, transitions[1].old)
	assert.Equal(t, SessionOnline, transitions[2].new_)
	mu.Unlock()

	s.Close()
}

func TestSessionStateOnlineToConnectingOnDisconnect(t *testing.T) {
	connector, getServers := newTestConnector()
	s := NewSession(connector, testSessionConfig())

	var mu sync.Mutex
	var transitions []struct{ old, new_ SessionState }

	s.OnStateChange(func(old, new_ SessionState) {
		mu.Lock()
		transitions = append(transitions, struct{ old, new_ SessionState }{old, new_})
		mu.Unlock()
	})

	s.conn.enable()
	go s.Serve()
	defer s.Close()

	assert.Nil(t, s.WaitReady(5*time.Second))

	// 关闭 server 端触发断线
	servers := getServers()
	servers[0].Close()

	// 等待重连成功
	time.Sleep(100 * time.Millisecond)
	assert.Nil(t, s.WaitReady(5*time.Second))

	mu.Lock()
	// 应至少有 5 次状态转换: ready→idle, idle→connecting, connecting→online, online→connecting, connecting→online
	assert.GreaterOrEqual(t, len(transitions), 5)
	assert.Equal(t, SessionOnline, transitions[2].new_)     // 首次上线
	assert.Equal(t, SessionConnecting, transitions[3].new_) // 断线
	assert.Equal(t, SessionOnline, transitions[4].new_)     // 重连上线
	mu.Unlock()
}

func TestSessionStateCloseCallback(t *testing.T) {
	s := NewSession(nil, SessionConfig{})

	var called bool
	var oldState, newState SessionState

	s.OnStateChange(func(old, new_ SessionState) {
		called = true
		oldState = old
		newState = new_
	})

	s.Close()

	assert.True(t, called)
	assert.Equal(t, SessionReady, oldState)
	assert.Equal(t, SessionClosed, newState)
	assert.Equal(t, SessionClosed, s.GetState())
}

func TestSessionLastErrOnConnectFailure(t *testing.T) {
	connector := func() (packet.Conn, error) {
		return nil, errors.New("dial tcp: connection refused")
	}
	s := NewSession(connector, testSessionConfig())

	s.conn.enable()
	go s.Serve()

	// 等待 connector 被调用
	time.Sleep(100 * time.Millisecond)

	assert.Equal(t, SessionConnecting, s.GetState())
	assert.Equal(t, "dial tcp: connection refused", s.GetLastErr())

	s.Close()
}

func TestSessionLastErrClearedOnOnline(t *testing.T) {
	callCount := 0
	connector, _ := newTestConnector()
	wrappedConnector := func() (packet.Conn, error) {
		callCount++
		if callCount == 1 {
			return nil, errors.New("first attempt fails")
		}
		return connector()
	}
	s := NewSession(wrappedConnector, testSessionConfig())

	s.conn.enable()
	go s.Serve()
	defer s.Close()

	// 等待重连成功
	assert.Nil(t, s.WaitReady(5*time.Second))
	assert.Equal(t, SessionOnline, s.GetState())
	assert.Equal(t, "", s.GetLastErr())
}

func TestSessionNoCallbackWithoutRegistration(t *testing.T) {
	// 没有注册 OnStateChange 不应 panic
	s := NewSession(nil, SessionConfig{})
	s.Close()
	assert.Equal(t, SessionClosed, s.GetState())
}

// --- presence ---

// newPresenceConnector 创建一个 connector，server 侧完成 v4 握手后把安全
// Link 交给测试驱动（fake switcher）。
func newPresenceConnector(swCh chan *link.Link) func() (packet.Conn, error) {
	acceptor := link.NewAcceptor(link.AcceptConfig{PSK: testPassword})
	return func() (packet.Conn, error) {
		c1, c2 := packet.Pipe()
		go func() {
			pending, _, err := acceptor.Accept(transportFor(c2))
			if err != nil {
				c2.Close()
				return
			}
			lnk, err := pending.Respond(1)
			if err != nil {
				c2.Close()
				return
			}
			swCh <- lnk
		}()
		return c1, nil
	}
}

// recvSwitcher 等待一条完成握手的新连接。
func recvSwitcher(t *testing.T, swCh chan *link.Link) *link.Link {
	t.Helper()
	select {
	case sw := <-swCh:
		return sw
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting switcher conn")
		return nil
	}
}

// fakePresenceSwitcher 模拟 switcher 的 presence 行为：
//   - serve 循环应答订阅请求（Add 回当前状态快照，Remove 回空 ACK），
//     容忍建连时刻 resubscribe 与显式 Watch 并发产生的重复订阅(真实 switcher 侧订阅幂等)
//   - 快照始终取当前状态，保证与已推送事件的 version 单调性一致
type fakePresenceSwitcher struct {
	t  *testing.T
	sw *link.Link

	mu sync.Mutex
	st packet.PresenceState
}

func newFakePresenceSwitcher(t *testing.T, sw *link.Link, initial packet.PresenceState) *fakePresenceSwitcher {
	f := &fakePresenceSwitcher{t: t, sw: sw, st: initial}
	go f.serve()
	return f
}

func (f *fakePresenceSwitcher) serve() {
	for {
		frame, err := f.sw.ReadFrame()
		if err != nil {
			return
		}
		if frame.Cmd() != wire.Cmd(wire.CmdSubscribePresence) {
			frame.Release()
			continue
		}
		req := packet.DecodeSubscribeRequest(frame.Payload())
		src := frame.Src()
		frame.Release()

		if req.Op == packet.SubscribeAdd {
			f.mu.Lock()
			states := []packet.PresenceState{f.st}
			f.mu.Unlock()
			writeSubscribeACKLink(f.t, f.sw, src, packet.SubscribeACK{OK: true, States: states})
		} else {
			writeSubscribeACKLink(f.t, f.sw, src, packet.SubscribeACK{OK: true})
		}
	}
}

// notify 更新 fake 当前状态并向对端推送事件。
func (f *fakePresenceSwitcher) notify(distIP uint16, ev packet.PresenceEvent) {
	f.mu.Lock()
	f.st = packet.PresenceState{Domain: ev.Domain, Online: ev.Online, IP: ev.IP, Mac: ev.Mac, Version: ev.Version}
	f.mu.Unlock()
	writePresenceNotifyLink(f.t, f.sw, distIP, ev)
}

func writeSubscribeACKLink(t *testing.T, sw *link.Link, dst wire.Addr, ack packet.SubscribeACK) {
	t.Helper()
	frame, err := wire.NewControl(wire.AckSubscribePresence, wire.SwitcherAddr, dst, ack.Encode())
	if err != nil {
		t.Errorf("build ack: %v", err)
		return
	}
	if err := sw.SendFrame(frame); err != nil &&
		!errors.Is(err, io.ErrClosedPipe) &&
		!errors.Is(err, net.ErrClosed) &&
		!errors.Is(err, link.ErrWriterClosed) {
		// This helper runs in the fake switcher goroutine during reconnects;
		// FailNow there would kill only that goroutine and leave the test
		// hanging. A closed link is an expected teardown race.
		t.Errorf("write ack failed: %v", err)
	}
}

func writePresenceNotifyLink(t *testing.T, sw *link.Link, distIP uint16, ev packet.PresenceEvent) {
	t.Helper()
	frame, err := wire.NewControl(wire.CmdNotifyPresence, wire.SwitcherAddr, wire.Addr{IP: distIP}, ev.Encode())
	if err != nil {
		t.Errorf("build notify: %v", err)
		return
	}
	if err := sw.SendFrame(frame); err != nil &&
		!errors.Is(err, io.ErrClosedPipe) &&
		!errors.Is(err, net.ErrClosed) &&
		!errors.Is(err, link.ErrWriterClosed) {
		t.Errorf("write notify failed: %v", err)
	}
}

func waitSessionView(t *testing.T, s *Session, domain string, version uint64) packet.PresenceState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := s.GetPresence(domain); ok && st.Version == version {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, _ := s.GetPresence(domain)
	t.Fatalf("timeout waiting session view %v version=%v, last=%+v", domain, version, st)
	return packet.PresenceState{}
}

func TestSessionWatchWhileOffline(t *testing.T) {
	s := NewSession(nil, SessionConfig{}) // Serve 未启动，连接永远不会建立
	s.SetConnectTimeout(50 * time.Millisecond)

	// 空域名直接报错，不记录意图
	_, err := s.Watch(time.Second)
	assert.Equal(t, ErrEmptyWatchDomains, err)

	// 冷启动 Watch：等待首次连接直至超时，意图已记录
	_, err = s.Watch(time.Second, "target")
	assert.Equal(t, ErrSessionConnectTimeout, err)
	s.pres.mu.RLock()
	_, ok := s.pres.watched["target"]
	s.pres.mu.RUnlock()
	assert.True(t, ok, "watch intent should be recorded while offline")

	// 离线 Unwatch：立即返回错误且意图被移除
	err = s.Unwatch(time.Second, "target")
	assert.Equal(t, ErrSessionDisconnected, err)
	s.pres.mu.RLock()
	_, ok = s.pres.watched["target"]
	s.pres.mu.RUnlock()
	assert.False(t, ok, "watch intent should be removed")
}

// Watch 作为首个调用：触发懒连接，等待首次连接完成后返回真实快照
func TestSessionWatchWaitsInitialConnect(t *testing.T) {
	swCh := make(chan *link.Link, 1)
	s := NewSession(newPresenceConnector(swCh), testSessionConfig())
	s.SetConnectTimeout(3 * time.Second)
	go s.Serve()
	defer s.Close()

	type watchResult struct {
		states []packet.PresenceState
		err    error
	}
	resCh := make(chan watchResult, 1)
	go func() {
		states, err := s.Watch(3*time.Second, "target")
		resCh <- watchResult{states, err}
	}()

	// Watch 阻塞期间完成建连。意图在连上前已记录，resubscribe 与 Watch 会
	// 并发产生重复订阅；应答循环对 teardown 时的写错误静默处理，不用 t.Fatal
	sw := recvSwitcher(t, swCh)
	defer sw.Close()
	go func() {
		ack := packet.SubscribeACK{OK: true, States: []packet.PresenceState{
			{Domain: "target", Online: true, IP: 7, Mac: "m1", Version: 1},
		}}
		for {
			frame, err := sw.ReadFrame()
			if err != nil {
				return
			}
			if frame.Cmd() != wire.Cmd(wire.CmdSubscribePresence) {
				frame.Release()
				continue
			}
			dst := frame.Src()
			frame.Release()
			resp, err := wire.NewControl(wire.AckSubscribePresence, wire.SwitcherAddr, dst, ack.Encode())
			if err != nil {
				return
			}
			if err := sw.SendFrame(resp); err != nil {
				return
			}
		}
	}()

	select {
	case res := <-resCh:
		assert.Nil(t, res.err)
		assert.Len(t, res.states, 1)
		st, ok := s.GetPresence("target")
		assert.True(t, ok)
		assert.True(t, st.Online)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting cold-start Watch")
	}
}

func TestSessionWatchAndNotify(t *testing.T) {
	swCh := make(chan *link.Link, 1)
	s := NewSession(newPresenceConnector(swCh), testSessionConfig())

	s.conn.enable()
	go s.Serve()
	defer s.Close()
	assert.Nil(t, s.WaitReady(5*time.Second))

	sw := recvSwitcher(t, swCh)
	defer sw.Close()
	fsw := newFakePresenceSwitcher(t, sw, packet.PresenceState{Domain: "target", Online: true, IP: 7, Mac: "m1", Version: 1})

	// Watch：快照进入 Session 级视图
	states, err := s.Watch(time.Second*3, "target")
	assert.Nil(t, err)
	assert.Len(t, states, 1)
	st, ok := s.GetPresence("target")
	assert.True(t, ok)
	assert.True(t, st.Online)
	assert.Equal(t, uint64(1), st.Version)
	assert.Len(t, s.ListPresence(), 1)

	// 事件经 node dispatcher 投递到 Session handler，并增量更新视图
	ch := make(chan packet.PresenceEvent, 2)
	s.SetPresenceHandler(func(ev packet.PresenceEvent) { ch <- ev })
	fsw.notify(1, packet.PresenceEvent{Version: 2, Domain: "target", Online: false, IP: 7, Mac: "m1"})

	select {
	case ev := <-ch:
		assert.Equal(t, "target", ev.Domain)
		assert.False(t, ev.Online)
		assert.Equal(t, uint64(2), ev.Version)
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting session presence event")
	}
	st = waitSessionView(t, s, "target", 2)
	assert.False(t, st.Online)

	// stale 事件（node 级视图丢弃）：Session handler 不应收到（不更新 fake 状态，直接注入）
	writePresenceNotifyLink(t, sw, 1, packet.PresenceEvent{Version: 2, Domain: "target", Online: true, IP: 9})
	select {
	case ev := <-ch:
		t.Fatalf("stale event should not be delivered: %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}

	// Unwatch：视图与意图同步移除
	assert.Nil(t, s.Unwatch(time.Second*3, "target"))
	_, ok = s.GetPresence("target")
	assert.False(t, ok)
	s.pres.mu.RLock()
	assert.Empty(t, s.pres.watched)
	s.pres.mu.RUnlock()
}

// 断线重连后 Session 应自动重订阅，并用新快照 reconcile 视图
func TestSessionPresenceAutoResubscribe(t *testing.T) {
	swCh := make(chan *link.Link, 4)
	s := NewSession(newPresenceConnector(swCh), testSessionConfig())

	s.conn.enable()
	go s.Serve()
	defer s.Close()
	assert.Nil(t, s.WaitReady(5*time.Second))

	// 首个连接：Watch 快照 v1 online
	sw1 := recvSwitcher(t, swCh)
	newFakePresenceSwitcher(t, sw1, packet.PresenceState{Domain: "target", Online: true, IP: 7, Mac: "m1", Version: 1})
	_, err := s.Watch(time.Second*3, "target")
	assert.Nil(t, err)
	assert.Equal(t, uint64(1), waitSessionView(t, s, "target", 1).Version)

	// 断开底层连接触发重连
	sw1.Close()

	// 重连后自动重订阅：fake switcher 回快照 v2 offline，视图被 reconcile
	sw2 := recvSwitcher(t, swCh)
	defer sw2.Close()
	newFakePresenceSwitcher(t, sw2, packet.PresenceState{Domain: "target", Online: false, IP: 7, Mac: "m1", Version: 2})

	st := waitSessionView(t, s, "target", 2)
	assert.False(t, st.Online, "view should be reconciled by resubscribe snapshot")
	assert.Equal(t, int64(1), s.GetReconnectCount())
}

// 直接驱动 dispatchPresence：未见过的事件投递，stale 丢弃，gap 不投递且触发重同步（node 为 nil 时静默返回）
func TestSessionDispatchPresence(t *testing.T) {
	s := NewSession(nil, SessionConfig{})
	ch := make(chan packet.PresenceEvent, 4)
	s.SetPresenceHandler(func(ev packet.PresenceEvent) { ch <- ev })

	// 未见过的域名直接应用并投递
	s.pres.dispatch(packet.PresenceEvent{Domain: "a", Version: 3, Online: true, IP: 7})
	select {
	case ev := <-ch:
		assert.Equal(t, uint64(3), ev.Version)
	case <-time.After(time.Second):
		t.Fatal("event not delivered")
	}

	// stale：不投递、不污染视图
	s.pres.dispatch(packet.PresenceEvent{Domain: "a", Version: 2, Online: false})
	// gap：不投递，触发重同步（node 为 nil，静默返回）
	s.pres.dispatch(packet.PresenceEvent{Domain: "a", Version: 5, Online: false})

	select {
	case ev := <-ch:
		t.Fatalf("stale/gap event should not be delivered: %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
	st, ok := s.GetPresence("a")
	assert.True(t, ok)
	assert.Equal(t, uint64(3), st.Version)
	assert.True(t, st.Online)
}

// ---------------- 建连阶段取消 ----------------

// Connect 阶段必须能被 Close 立即取消（ContextConnector 变体）。
func TestSessionCloseCancelsContextConnect(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	s := NewSession(nil, testSessionConfig())
	s.SetContextConnector(func(ctx context.Context) (packet.Conn, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	})

	s.conn.enable() // Session 是懒连接，需先触发
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve() }()
	<-started
	s.Close()

	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after Close during connect")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("connector context was not canceled")
	}
	assert.Equal(t, SessionClosed, s.GetState())
}

// Handshake 阶段必须能被 Close 中断，而不是卡到 10s 握手超时。
func TestSessionCloseInterruptsHandshake(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()

	s := NewSession(func() (packet.Conn, error) {
		return packet.NewWithConn(client), nil
	}, testSessionConfig())

	s.conn.enable() // Session 是懒连接，需先触发
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve() }()

	// 等待进入握手（连接已建立、无对端应答）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && s.GetState() != SessionConnecting {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	s.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after Close during handshake")
	}
	// The point is prompt interruption relative to the 10s handshake timeout;
	// 3s leaves room for -race/loaded CI without weakening the assertion.
	assert.Less(t, time.Since(start), 3*time.Second, "handshake must be interrupted promptly")
}

// 连接器在 Close 之后才返回时，不得安装一个无人关闭的 Node。
func TestSessionCloseAfterConnectorDoesNotInstallNode(t *testing.T) {
	release := make(chan struct{})
	client, peer := packet.Pipe()

	s := NewSession(func() (packet.Conn, error) {
		<-release
		return client, nil
	}, testSessionConfig())

	s.conn.enable() // Session 是懒连接，需先触发
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve() }()
	time.Sleep(20 * time.Millisecond)
	s.Close()
	close(release)

	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("Serve did not return")
	}
	assert.Nil(t, s.GetNode(), "node must not be installed after Close")

	// 连接应已被关闭：对端读取应立即失败而不是阻塞
	peer.SetReadTimeout(200 * time.Millisecond)
	if _, err := peer.ReadBuffer(); err == nil {
		t.Fatal("connection should be closed after abort")
	}
}
