package node

import (
	"fmt"
	"log/slog"
	"net"
	"sync"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/stream"
)

// listenerSet 管理跨重连存活的监听意图。
//
// 所有方法都要求 connManager.mu 已持有：监听意图的注册、重放与关闭必须与
// Node 的安装/关闭互斥，否则会出现"注册到已关闭的 Node"或"重放遗漏"。
// 因此监听表本身不再单独加锁。
type listenerSet struct {
	listeners   map[uint16]*SessionListener // 由 connManager.mu 保护
	sessionDone <-chan struct{}
	removePort  func(port uint16)
}

func newListenerSet(sessionDone <-chan struct{}, removePort func(port uint16)) *listenerSet {
	return &listenerSet{
		listeners:   make(map[uint16]*SessionListener),
		sessionDone: sessionDone,
		removePort:  removePort,
	}
}

// add 记录监听意图；Node 在线时立即注册并启动 bridge。
func (ls *listenerSet) add(port uint16, node *Node) (*SessionListener, error) {
	if _, exists := ls.listeners[port]; exists {
		return nil, ErrListenPortIsUsed
	}
	sl := &SessionListener{
		port:        port,
		streams:     make(chan *stream.Stream, 32),
		done:        make(chan struct{}),
		sessionDone: ls.sessionDone,
		remove:      ls.removePort,
	}
	ls.listeners[port] = sl

	if node == nil {
		return sl, nil
	}
	nl, err := node.Listen(port)
	if err != nil {
		delete(ls.listeners, port)
		return nil, err
	}
	go ls.bridge(sl, nl)
	return sl, nil
}

// attachAll 在 Node 安装后重放全部监听意图。
func (ls *listenerSet) attachAll(node *Node) {
	for port, sl := range ls.listeners {
		nl, err := node.listenHub.listen(port)
		if err != nil {
			node.logAt(slog.LevelError, logging.ScopeLink, moduleListen, evListenerLost, "register listener failed",
				"port", port, "addr", listenerAddr(node, port), "error", err)
			continue
		}
		go ls.bridge(sl, nl)
		node.logAt(slog.LevelInfo, logging.ScopeLink, moduleListen, evListenerRegistered, "listener registered",
			"port", port, "addr", nl.Addr().String(), "replay", true)
	}
}

// listenerAddr formats the virtual address a listener is expected to serve on
// this link; used when registration itself failed and no Listener exists.
func listenerAddr(node *Node, port uint16) string {
	return fmt.Sprintf("%v:%v", node.GetIP(), port)
}

// remove 删除监听意图；Node 在线时同时关闭底层 Listener。
func (ls *listenerSet) remove(port uint16, node *Node) {
	delete(ls.listeners, port)
	if node == nil {
		return
	}
	if nl, err := node.listenHub.getListenerByPort(port); err == nil {
		nl.Close()
	}
}

func (ls *listenerSet) len() int { return len(ls.listeners) }

// bridge 将 node.Listener 的 Accept 结果转发到 SessionListener 的 streams channel。
// 当 Node 死亡时，nl.Accept() 返回错误，bridge 自然退出。
func (ls *listenerSet) bridge(sl *SessionListener, nl net.Listener) {
	for {
		conn, err := nl.Accept()
		if err != nil {
			return
		}
		st := conn.(*stream.Stream)
		select {
		case sl.streams <- st:
		case <-sl.done:
			st.Close()
			return
		case <-ls.sessionDone:
			st.Close()
			return
		}
	}
}

// SessionListener 实现 net.Listener，跨 Node 重连存活。
type SessionListener struct {
	port        uint16
	streams     chan *stream.Stream
	done        chan struct{}
	sessionDone <-chan struct{}
	remove      func(port uint16)
	once        sync.Once
}

func (sl *SessionListener) Accept() (net.Conn, error) {
	select {
	case s, ok := <-sl.streams:
		if !ok {
			return nil, ErrListenerClosed
		}
		return s, nil
	case <-sl.done:
		return nil, ErrListenerClosed
	case <-sl.sessionDone:
		return nil, ErrSessionClosed
	}
}

func (sl *SessionListener) Close() error {
	sl.once.Do(func() {
		close(sl.done)
		sl.remove(sl.port)
	})
	return nil
}

func (sl *SessionListener) Addr() net.Addr  { return sl }
func (sl *SessionListener) Network() string { return "flex" }
func (sl *SessionListener) String() string  { return fmt.Sprintf("session:%d", sl.port) }
