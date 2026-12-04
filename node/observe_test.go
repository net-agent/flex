package node

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/stretchr/testify/assert"
)

func TestInspect(t *testing.T) {
	n1, n2 := Pipe("test1", "test2")
	defer n1.Close()
	defer n2.Close()

	// Pipe 返回的节点异步进入 Serve
	waitForCondition(t, 5*time.Second, n1.IsRunning, "running node should report IsRunning=true")
	assert.False(t, New(nil).IsRunning(), "node not serving should report IsRunning=false")

	snap1 := n1.Inspect()
	assert.True(t, snap1.Running, "snapshot should report running")
	assert.False(t, snap1.At.IsZero(), "snapshot should carry sample time")
	assert.GreaterOrEqual(t, snap1.Info.Uptime, int64(0), "uptime should be non-negative")

	// 端口池：shared（listenHub/dialer/streamHub 共用）与 pinger
	assert.Len(t, snap1.PortPools, 2)
	assert.Equal(t, "shared", snap1.PortPools[0].Name)
	assert.Equal(t, 64536, snap1.PortPools[0].Capacity) // New() 默认范围 1000..0xFFFF
	assert.Equal(t, 0, snap1.PortPools[0].InUse)
	assert.Equal(t, "pinger", snap1.PortPools[1].Name)
	assert.Equal(t, 65535, snap1.PortPools[1].Capacity) // pinger 范围 1..0xFFFF
	assert.Equal(t, 0, snap1.PortPools[1].InUse)

	// 心跳组件
	assert.Equal(t, DefaultHeartbeatInterval, snap1.Heartbeat.Interval)
	assert.False(t, snap1.Heartbeat.LastWrite.IsZero(), "last write time should be initialized")
	assert.False(t, snap1.Heartbeat.LastWrite.After(time.Now()), "last write time should not be in the future")

	// pending 计数：手工注册/移除，确定性覆盖
	_, err := n1.dialer.pending.Register(999) // 避开 dialer 端口分配起点 1000
	assert.Nil(t, err)
	_, err = n1.pinger.pending.Register(60000) // 避开 pinger 顺序分配的低段端口
	assert.Nil(t, err)
	snapPending := n1.Inspect()
	assert.Equal(t, 1, snapPending.Pending.Dial)
	assert.Equal(t, 1, snapPending.Pending.Ping)
	n1.dialer.pending.Remove(999)
	n1.pinger.pending.Remove(60000)

	// 建立一条真实流，验证 listeners/streams/pool 占用
	l, err := n2.Listen(80)
	assert.Nil(t, err)
	s, err := n1.Dial("test2:80")
	assert.Nil(t, err)

	snap2 := n1.Inspect()
	assert.GreaterOrEqual(t, snap2.Info.Uptime, snap1.Info.Uptime, "uptime should be monotonic")
	assert.Len(t, snap2.Streams, 1, "dial side should have one active stream")
	assert.Equal(t, 1, snap2.PortPools[0].InUse, "dialed stream should hold one shared port")
	assert.Equal(t, 0, snap2.Pending.Dial, "pending dial should be drained after dial returns")

	snapAccept := n2.Inspect()
	assert.Len(t, snapAccept.Listeners, 1)
	assert.Equal(t, uint16(80), snapAccept.Listeners[0].Port)
	assert.Len(t, snapAccept.Streams, 1, "accept side should have one active stream")

	s.Close()
	l.Close()
}

func TestTraceStreamOpenClosed(t *testing.T) {
	type counter struct {
		opens  int32
		closes int32
	}
	var c1, c2 counter

	// 手工建对连节点，以便在 Serve 之前注入 Trace 并关闭滞留期
	pc1, pc2 := packet.Pipe()
	n1 := New(pc1)
	n2 := New(pc2)
	n1.SetDetachRetention(0)
	n2.SetDetachRetention(0)
	n1.SetDomain("trace1")
	n1.SetIP(1)
	n2.SetDomain("trace2")
	n2.SetIP(2)
	n1.SetTrace(&Trace{
		StreamOpen:   func(st *stream.State) { atomic.AddInt32(&c1.opens, 1) },
		StreamClosed: func(st *stream.State) { atomic.AddInt32(&c1.closes, 1) },
	})
	n2.SetTrace(&Trace{
		StreamOpen:   func(st *stream.State) { atomic.AddInt32(&c2.opens, 1) },
		StreamClosed: func(st *stream.State) { atomic.AddInt32(&c2.closes, 1) },
	})
	go n1.Serve()
	go n2.Serve()
	defer n1.Close()
	defer n2.Close()

	l, err := n2.Listen(80)
	assert.Nil(t, err)
	go func() {
		c, err := l.Accept()
		if err == nil {
			io.Copy(io.Discard, c) // 等对端关闭后退出，再关闭本端，避免 close 握手竞态
			c.Close()
		}
	}()

	s, err := n1.Dial("trace2:80")
	assert.Nil(t, err)

	// Dial 成功路径：dial 侧与 accept 侧各触发一次 StreamOpen
	waitForCondition(t, 5*time.Second, func() bool {
		return atomic.LoadInt32(&c1.opens) == 1 && atomic.LoadInt32(&c2.opens) == 1
	}, "StreamOpen should fire once on each side")

	s.Close()

	// 双向关闭后：两侧各记录一次 StreamClosed
	waitForCondition(t, 5*time.Second, func() bool {
		return atomic.LoadInt32(&c1.closes) == 1 && atomic.LoadInt32(&c2.closes) == 1
	}, "StreamClosed should fire once on each side")
}

// StreamClosed 在 detach 时刻触发（远早于滞留期届满）：本地主动 Close 一侧记
// "local"，收到对端关闭请求的一侧记 "remote"；事件触发时流仍处滞留期、可寻址。
func TestTraceStreamClosedAtDetach(t *testing.T) {
	pc1, pc2 := packet.Pipe()
	n1 := New(pc1)
	n2 := New(pc2)
	retention := 1500 * time.Millisecond
	n1.SetDetachRetention(retention)
	n2.SetDetachRetention(retention)
	n1.SetDomain("trace1")
	n1.SetIP(1)
	n2.SetDomain("trace2")
	n2.SetIP(2)

	type closedEvt struct {
		reason      string
		addressable bool // 事件触发时流是否仍在活跃列表（滞留期内）
	}
	ch1, ch2 := make(chan closedEvt, 1), make(chan closedEvt, 1)
	hook := func(n *Node, ch chan closedEvt) func(*stream.State) {
		return func(st *stream.State) {
			ch <- closedEvt{reason: st.CloseReason, addressable: len(n.GetStreamStates()) > 0}
		}
	}
	n1.SetTrace(&Trace{StreamClosed: hook(n1, ch1)})
	n2.SetTrace(&Trace{StreamClosed: hook(n2, ch2)})
	go n1.Serve()
	go n2.Serve()
	defer n1.Close()
	defer n2.Close()

	l, err := n2.Listen(80)
	assert.Nil(t, err)
	go func() {
		c, err := l.Accept()
		if err == nil {
			io.Copy(io.Discard, c) // 等对端关闭后退出，再关闭本端，避免 close 握手竞态
			c.Close()
		}
	}()

	s, err := n1.Dial("trace2:80")
	assert.Nil(t, err)
	s.Close()

	// 接收窗口远小于滞留期：若事件等滞留期届满才发，此处超时失败
	recv := func(ch chan closedEvt, msg string) closedEvt {
		t.Helper()
		select {
		case e := <-ch:
			return e
		case <-time.After(retention / 2):
			t.Fatal(msg)
			return closedEvt{}
		}
	}

	e1 := recv(ch1, "local side: StreamClosed should fire at detach, not after retention")
	assert.Equal(t, "local", e1.reason)
	assert.True(t, e1.addressable, "stream should still be addressable when the event fires")

	e2 := recv(ch2, "remote side: StreamClosed should fire at detach, not after retention")
	assert.Equal(t, "remote", e2.reason)
	assert.True(t, e2.addressable, "stream should still be addressable when the event fires")
}

// 节点关闭路径：closeAllStreams 预设 "node" 原因，事件同样在 detach 时刻触发。
func TestTraceStreamClosedOnNodeClose(t *testing.T) {
	pc1, pc2 := packet.Pipe()
	n1 := New(pc1)
	n2 := New(pc2)
	retention := 1500 * time.Millisecond
	n2.SetDetachRetention(retention)
	n1.SetDomain("trace1")
	n1.SetIP(1)
	n2.SetDomain("trace2")
	n2.SetIP(2)

	closedCh := make(chan *stream.State, 1)
	n2.SetTrace(&Trace{StreamClosed: func(st *stream.State) { closedCh <- st }})
	go n1.Serve()
	go n2.Serve()
	defer n1.Close()

	l, err := n2.Listen(80)
	assert.Nil(t, err)
	go func() {
		c, err := l.Accept()
		if err == nil {
			io.Copy(io.Discard, c)
		}
	}()

	s, err := n1.Dial("trace2:80")
	assert.Nil(t, err)
	defer s.Close()

	n2.Close() // closeAllStreams：流在 Close 调用内同步 detach

	select {
	case st := <-closedCh:
		assert.True(t, st.IsClosed)
		assert.Equal(t, "node", st.CloseReason)
	case <-time.After(retention / 2):
		t.Fatal("StreamClosed should fire at detach on node close, not after retention")
	}
}

func TestTraceHeartbeatFail(t *testing.T) {
	failErr := errors.New("boom")

	var failCount int32
	var gotErr atomic.Value
	n := New(nil)
	defer n.Close()
	n.SetTrace(&Trace{
		HeartbeatFail: func(err error) {
			gotErr.Store(err.Error())
			atomic.AddInt32(&failCount, 1)
		},
	})
	n.heartbeat.SetChecker(func() error { return failErr })
	n.heartbeat.interval = time.Millisecond

	go n.heartbeat.run(time.NewTicker(time.Millisecond*10), n.done, func() {})

	waitForCondition(t, 5*time.Second, func() bool {
		return atomic.LoadInt32(&failCount) == 1
	}, "HeartbeatFail should fire once")
	assert.Equal(t, failErr.Error(), gotErr.Load().(string))
	assert.Equal(t, int64(1), n.Inspect().Failures.HeartbeatFailed, "heartbeat failure should be counted")
}

func TestTracePortExhausted(t *testing.T) {
	var sharedCount, pingerCount int32
	n := New(nil)
	defer n.Close()
	n.SetTrace(&Trace{
		PortExhausted: func(pool string, err error) {
			switch pool {
			case "shared":
				atomic.AddInt32(&sharedCount, 1)
			case "pinger":
				atomic.AddInt32(&pingerCount, 1)
			}
		},
	})

	// 耗尽共享池，Dial 应触发一次 PortExhausted("shared", ...)
	for {
		_, err := n.dialer.portm.Allocate()
		if err != nil {
			break
		}
	}
	_, err := n.DialIP(1, 80)
	assert.ErrorIs(t, err, idpool.ErrPoolExhausted)
	assert.Equal(t, int32(1), atomic.LoadInt32(&sharedCount))

	// 耗尽 pinger 独立池，PingDomain 应触发一次 PortExhausted("pinger", ...)
	for {
		_, err := n.pinger.portm.Allocate()
		if err != nil {
			break
		}
	}
	_, err = n.PingDomain("test2", time.Second)
	assert.ErrorIs(t, err, idpool.ErrPoolExhausted)
	assert.Equal(t, int32(1), atomic.LoadInt32(&pingerCount))

	assert.Equal(t, int64(2), n.Inspect().Failures.PortExhausted, "each pool exhaustion should be counted")
}

func TestTraceNilSafe(t *testing.T) {
	var nilTrace *Trace
	nilTrace.streamOpen(nil)
	nilTrace.streamClosed(nil)
	nilTrace.heartbeatFail(nil)
	nilTrace.portExhausted("shared", nil)

	empty := &Trace{}
	empty.streamOpen(nil)
	empty.streamClosed(nil)
	empty.heartbeatFail(nil)
	empty.portExhausted("shared", nil)

	// 未 SetTrace 的节点，埋点应为 no-op
	n := New(nil)
	defer n.Close()
	n.trace.streamOpen(nil)
	n.trace.streamClosed(nil)
}

type captureRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type captureState struct {
	mu      sync.Mutex
	records []captureRecord
}

// captureHandler keeps the level, message and all attributes (including base
// attributes added through Logger.With) so tests can assert on the structured
// contract instead of only on message text.
type captureHandler struct {
	stateMu sync.Mutex
	state   *captureState
	base    map[string]string
}

func (h *captureHandler) ensureState() *captureState {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.state == nil {
		h.state = &captureState{}
	}
	return h.state
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	st := h.ensureState()
	attrs := make(map[string]string, len(h.base)+r.NumAttrs())
	for k, v := range h.base {
		attrs[k] = v
	}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	st.mu.Lock()
	st.records = append(st.records, captureRecord{level: r.Level, msg: r.Message, attrs: attrs})
	st.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs(as []slog.Attr) slog.Handler {
	base := make(map[string]string, len(h.base)+len(as))
	for k, v := range h.base {
		base[k] = v
	}
	for _, a := range as {
		base[a.Key] = a.Value.String()
	}
	return &captureHandler{state: h.ensureState(), base: base}
}

func (h *captureHandler) WithGroup(_ string) slog.Handler { return h }

func (h *captureHandler) snapshot() []captureRecord {
	st := h.ensureState()
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]captureRecord, len(st.records))
	copy(out, st.records)
	return out
}

func (h *captureHandler) contains(msg string) bool {
	for _, rec := range h.snapshot() {
		if rec.msg == msg {
			return true
		}
	}
	return false
}

func (h *captureHandler) containsAttr(msg, key, val string) bool {
	for _, rec := range h.snapshot() {
		if rec.msg == msg && rec.attrs[key] == val {
			return true
		}
	}
	return false
}

func (h *captureHandler) hasEvent(event string) bool {
	for _, rec := range h.snapshot() {
		if rec.attrs["event"] == event {
			return true
		}
	}
	return false
}

func (h *captureHandler) countEvent(event string) int {
	n := 0
	for _, rec := range h.snapshot() {
		if rec.attrs["event"] == event {
			n++
		}
	}
	return n
}

func (h *captureHandler) recordForEvent(event string) (captureRecord, bool) {
	for _, rec := range h.snapshot() {
		if rec.attrs["event"] == event {
			return rec, true
		}
	}
	return captureRecord{}, false
}

func (h *captureHandler) recordForMsg(msg string) (captureRecord, bool) {
	for _, rec := range h.snapshot() {
		if rec.msg == msg {
			return rec, true
		}
	}
	return captureRecord{}, false
}

func TestSetLoggerPropagatesToComponents(t *testing.T) {
	h := &captureHandler{}
	n := New(nil)
	defer n.Close()
	n.SetDomain("loggerdom")
	n.SetLogger(slog.New(h))

	// dispatcher 路径：在未启动的节点上 dispatch 会打 debug 日志，
	// 且应带上惰性读取的 domain 属性（覆盖原 init 拷贝导致 domain 恒为空的问题）
	n.WriteBuffer(packet.NewBuffer())
	assert.True(t, h.containsAttr("dispatch buffer on stopped node", "domain", "loggerdom"),
		"dispatcher warn log should go to the logger set by SetLogger, with domain attr")

	// heartbeat 路径：checker 失败时打 "check alive failed" error/warn 日志
	n.heartbeat.SetChecker(func() error { return errors.New("boom") })
	n.heartbeat.interval = time.Millisecond
	go n.heartbeat.run(time.NewTicker(time.Millisecond*10), n.done, func() {})

	waitForCondition(t, 5*time.Second, func() bool {
		return h.contains("check alive failed")
	}, "heartbeat warn log should go to the logger set by SetLogger")

	// nil logger 不应清空已有 logger
	prev := n.logger
	n.SetLogger(nil)
	assert.Same(t, prev.Slog(), n.logger.Slog())
}

func TestSnapshotRatesSince(t *testing.T) {
	base := time.Now()
	prev := Snapshot{
		At:   base,
		Info: NodeInfo{BytesRead: 1000, BytesWritten: 2000},
		Streams: []*stream.State{
			{Index: 1, BytesRead: 100, BytesWritten: 100},
			{Index: 2, BytesRead: 50, BytesWritten: 50},
		},
	}
	cur := Snapshot{
		At:   base.Add(2 * time.Second),
		Info: NodeInfo{BytesRead: 3000, BytesWritten: 6000},
		Streams: []*stream.State{
			{Index: 1, BytesRead: 300, BytesWritten: 500},
			{Index: 3, BytesRead: 1, BytesWritten: 1}, // 新出现的流不参与速率计算
		},
	}

	r := cur.RatesSince(prev)
	assert.NotNil(t, r)
	assert.Equal(t, 2*time.Second, r.Elapsed)
	assert.Equal(t, 1000.0, r.BytesReadPerSec)
	assert.Equal(t, 2000.0, r.BytesWrittenPerSec)
	assert.Len(t, r.Streams, 1, "only streams present in both snapshots should be rated")
	assert.Equal(t, int32(1), r.Streams[0].Index)
	assert.Equal(t, 100.0, r.Streams[0].BytesReadPerSec)
	assert.Equal(t, 200.0, r.Streams[0].BytesWrittenPerSec)

	assert.Nil(t, prev.RatesSince(cur), "negative elapsed should return nil")
	assert.Nil(t, cur.RatesSince(cur), "zero elapsed should return nil")
}

func TestFailureCounters(t *testing.T) {
	t.Run("dial rejected", func(t *testing.T) {
		n1, n2 := Pipe("test1", "test2")
		defer n1.Close()
		defer n2.Close()

		// test2 未监听 9999 端口，Dial 会被对端拒绝
		_, err := n1.Dial("test2:9999")
		assert.Error(t, err)
		assert.Equal(t, int64(1), n1.Inspect().Failures.DialRejected)
	})

	t.Run("dial timeout", func(t *testing.T) {
		n := New(nil)
		defer n.Close()
		n.SetIP(1)
		n.SetDialTimeout(time.Millisecond * 20)

		// dist 为本节点：包被本地分发（节点未 Serve，直接丢弃），Dial 等到超时
		_, err := n.DialIP(1, 80)
		assert.ErrorIs(t, err, ErrWaitResponseTimeout)
		assert.Equal(t, int64(1), n.Inspect().Failures.DialTimeout)
	})

	t.Run("dial write failed and ping failed", func(t *testing.T) {
		n := New(nil) // pconn 为 nil，写底层连接必失败
		defer n.Close()

		_, err := n.DialIP(1, 80)
		assert.ErrorIs(t, err, ErrWriteDialPbufFailed)
		assert.Equal(t, int64(1), n.Inspect().Failures.DialWriteFailed)

		_, err = n.PingDomain("test2", time.Second)
		assert.Error(t, err)
		assert.Equal(t, int64(1), n.Inspect().Failures.PingFailed)
	})

	t.Run("ping timeout", func(t *testing.T) {
		n1, n2 := Pipe("test1", "test2")
		defer n1.Close()
		defer n2.Close()
		n2.pinger.SetIgnorePing(true)

		_, err := n1.PingDomain("test2", time.Millisecond*20)
		assert.ErrorIs(t, err, ErrPingDomainTimeout)
		assert.Equal(t, int64(1), n1.Inspect().Failures.PingFailed)
	})
}

func TestHeartbeatLastRTT(t *testing.T) {
	n := New(nil)
	defer n.Close()

	assert.Equal(t, time.Duration(0), n.Inspect().Heartbeat.LastRTT, "RTT should be zero before first probe")

	n.heartbeat.setLastRTT(123 * time.Millisecond)
	assert.Equal(t, 123*time.Millisecond, n.Inspect().Heartbeat.LastRTT, "snapshot should expose last probed RTT")
}

func TestGetLastRTT(t *testing.T) {
	n := New(nil)
	defer n.Close()

	assert.Equal(t, time.Duration(0), n.GetLastRTT(), "未测量过时返回 0")

	n.heartbeat.setLastRTT(123 * time.Millisecond)
	assert.Equal(t, 123*time.Millisecond, n.GetLastRTT(), "应返回最近一次心跳测得的 RTT")
}
