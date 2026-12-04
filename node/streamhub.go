package node

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/net-agent/flex/v4/internal/idpool"
	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/flex/v4/wire"
)

const (
	// DefaultDetachRetention 是流完全关闭后的默认滞留时长：滞留期内流仍可按 SID
	// 寻址，晚到的包由 stream 层逻辑消化。滞留期仅影响清理与 closedStates 历史
	// 写入时机；Trace.StreamClosed 事件在双向关闭齐备（detach）时即触发。
	// 可用 Node.SetDetachRetention 按节点覆盖。
	DefaultDetachRetention = 2 * time.Second
)

var (
	errStreamNotFound    = errors.New("stream not found")
	errInvalidStreamType = errors.New("invalid stream type")

	maxClosedStates = 1024
)

type StreamHub struct {
	host         *Node
	portm        *idpool.Pool
	streams      sync.Map        // map[sid]*stream.Stream
	closedStates []*stream.State // 保存已经关闭的连接状态（环形缓冲区，最多保留 maxClosedStates 条）
	closedSeq    int64           // 累计写入 closedStates 的记录数（单调递增，作为增量拉取的游标）
	closedMut    sync.RWMutex

	// detachRetention 仅在 Serve 前写入（init/SetDetachRetention），运行期只读
	detachRetention time.Duration

	// Sampled protocol-noise gates. They keep a peer that pushes frames for
	// unknown SIDs from filling the client's log at packet rate.
	missingDataGate logging.Gate
	missingAckGate  logging.Gate
}

func newStreamHub(host *Node, portm *idpool.Pool) *StreamHub {
	return &StreamHub{
		host:            host,
		portm:           portm,
		detachRetention: DefaultDetachRetention,
	}
}

func (hub *StreamHub) attachStream(s *stream.Stream, sid uint64) error {
	return hub.attachStreamWithLabel(s, sid, "")
}

// attachStreamWithLabel is the production path: sidLabel is the human-readable
// "src->dst" SID from the frame. Both the stream logger and stream lifecycle
// records carry it, so a stream error can be joined to its link and to the
// protocol frames that created it.
func (hub *StreamHub) attachStreamWithLabel(s *stream.Stream, sid uint64, sidLabel string) error {
	_, loaded := hub.streams.LoadOrStore(sid, s)
	if loaded {
		// 已经存在还未释放的stream
		return ErrSidIsAttached
	}

	// The stream package has its own logger for receive/ACK paths; inject the
	// node logger here so those records carry scope=stream and link identity
	// instead of falling back to slog.Default(). The SID label is set on the
	// stream so its internal records can add it without duplicating the base
	// logger's sid attribute.
	s.SetSID(sidLabel)
	s.SetLogger(hub.host.streamLogger(s))

	// 当 stream 双向都关闭时自动从 hub 中移除，并回收资源。
	s.SetOnDetach(func() {
		// 关闭事件在 detach 时刻立即触发：此时状态快照已完整（IsClosed/Closed/
		// CloseReason/字节计数均为终值），无需等待滞留期；滞留期仅继续承担
		// SID 寻址与晚到包消化职责，含晚到 ack 的终值由 recordClosedState 入历史。
		st := s.GetState()
		hub.host.traceStreamClosed(st)
		hub.logStreamClosed(sidLabel, st)
		hub.scheduleStreamCleanup(sid, sidLabel, s)
	})

	st := s.GetState()
	hub.host.traceStreamOpen(st)
	hub.logStreamOpened(sidLabel, st)

	return nil
}

func (hub *StreamHub) logStreamOpened(sidLabel string, st *stream.State) {
	if st == nil {
		return
	}
	attrs := streamStateLogAttrs(st)
	if sidLabel != "" {
		attrs = append([]any{"sid", logging.Field(sidLabel)}, attrs...)
	}
	hub.host.logAt(slog.LevelDebug, logging.ScopeStream, moduleStreamHub, evStreamOpened, "stream opened", attrs...)
}

func (hub *StreamHub) logStreamClosed(sidLabel string, st *stream.State) {
	if st == nil {
		return
	}
	attrs := streamStateLogAttrs(st)
	if sidLabel != "" {
		attrs = append([]any{"sid", logging.Field(sidLabel)}, attrs...)
	}
	duration := int64(0)
	if !st.Created.IsZero() {
		duration = time.Since(st.Created).Milliseconds()
	}
	attrs = append(attrs,
		"reason", st.CloseReason,
		"duration_ms", duration,
		"bytes_read", st.BytesRead,
		"bytes_written", st.BytesWritten,
	)
	hub.host.logAt(slog.LevelDebug, logging.ScopeStream, moduleStreamHub, evStreamClosed, "stream closed", attrs...)
}

// streamStateLogAttrs is shared by stream lifecycle records so both the open
// and close paths expose the same local/remote identity.
func streamStateLogAttrs(st *stream.State) []any {
	attrs := []any{
		"stream_index", st.Index,
		"direction", directionLogName(st.Direction),
		"local", logging.Field(st.Local()),
		"remote", logging.Field(st.Remote()),
	}
	return attrs
}

func directionLogName(d stream.Direction) string {
	switch d {
	case stream.DirectionOutbound:
		return "outbound"
	case stream.DirectionInbound:
		return "inbound"
	default:
		return "unknown"
	}
}

func (hub *StreamHub) getStream(sid uint64) (*stream.Stream, error) {
	it, found := hub.streams.Load(sid)
	if !found {
		return nil, errStreamNotFound
	}
	c, ok := it.(*stream.Stream)
	if !ok {
		return nil, errInvalidStreamType
	}
	return c, nil
}

func (hub *StreamHub) scheduleStreamCleanup(sid uint64, sidLabel string, s *stream.Stream) {
	doCleanup := func() {
		// Guard against SID reuse: only remove if this SID still points to the same stream.
		if cur, ok := hub.streams.Load(sid); ok && cur == s {
			hub.streams.Delete(sid)
		}
		if port := s.GetBoundPort(); port > 0 {
			if err := hub.portm.Release(port); err != nil {
				attrs := []any{"port", port, "reason", "port_release_failed", "error", err}
				if sidLabel != "" {
					attrs = append(attrs, "sid", logging.Field(sidLabel))
				}
				hub.host.logAt(slog.LevelError, logging.ScopeStream, moduleStreamHub, evInvariantViolation,
					"release port failed", attrs...)
			}
		}
		hub.recordClosedState(s.GetState())
	}
	retention := hub.detachRetention
	if retention <= 0 {
		doCleanup()
		return
	}
	time.AfterFunc(retention, doCleanup)
}

func (hub *StreamHub) closeAllStreams() {
	hub.streams.Range(func(key, value interface{}) bool {
		if s, ok := value.(*stream.Stream); ok {
			// 节点关闭统一预设原因（first-wins，不被 CloseRead/CloseWrite 的 "local" 覆盖）
			s.SetCloseReason("node")
			s.CloseRead()
			s.CloseWrite()
		}
		hub.streams.Delete(key)
		return true
	})
}

// closeStreamByIndex 按 State.Index 查找活跃流并关闭（手动关闭，CloseReason 记为 "manual"）。
// 已完全关闭但仍在滞留期内的流视为未找到，返回 false。
func (hub *StreamHub) closeStreamByIndex(index int32) bool {
	var target *stream.Stream
	hub.streams.Range(func(key, value interface{}) bool {
		s, ok := value.(*stream.Stream)
		if !ok {
			return true
		}
		st := s.GetState()
		if st.Index == index && !st.IsClosed {
			target = s
			return false
		}
		return true
	})
	if target == nil {
		return false
	}
	target.SetCloseReason("manual")
	target.CloseRead()
	target.CloseWrite()
	return true
}

// GetStreamStates 返回 hub 中可寻址的流状态。已完全关闭但仍处于滞留期内的流
// 也包含在内（其 State.IsClosed=true、Closed 已设置）；只关心未关闭流的调用方
// 应按 State.IsClosed 自行过滤。
func (hub *StreamHub) GetStreamStates() []*stream.State {
	list := []*stream.State{}
	hub.streams.Range(func(key, value interface{}) bool {
		s, ok := value.(*stream.Stream)
		if ok {
			list = append(list, s.GetState())
		}
		return true
	})
	return list
}

// GetClosedStates 增量拉取已关闭流的状态。
// pos 为上次返回的 nextPos（首次传 0）；返回 (新增状态列表, 新的 nextPos)。
// 缓冲区写满后旧记录被覆盖：若 pos 落后于最早可用记录，从最早可用处开始返回，
// 调用方比较 pos 与实际起点可感知缺口。
func (hub *StreamHub) GetClosedStates(pos int64) ([]*stream.State, int64) {
	hub.closedMut.RLock()
	defer hub.closedMut.RUnlock()

	seq := hub.closedSeq
	n := int64(len(hub.closedStates))
	if n == 0 || pos >= seq {
		return nil, seq
	}

	start := pos
	if start < seq-n {
		start = seq - n // pos 指向的记录已被覆盖，从最早可用记录开始
	}

	// 环形缓冲区：第 i 条记录（按写入序号）位于 closedStates[i%n]
	result := make([]*stream.State, 0, seq-start)
	for i := start; i < seq; i++ {
		if st := hub.closedStates[i%n]; st != nil {
			result = append(result, st)
		}
	}
	return result, seq
}

// 处理数据包。所有权总是被消费：找到流则交给流（消费后归还），
// 找不到则在本地归还，避免读路径的 payload 数组泄漏给 GC。
// handleData is the frame-native push path. It takes ownership of f.
func (hub *StreamHub) handleData(f *wire.Frame) error {
	c, err := hub.getStream(f.SID().Uint64())
	if err != nil {
		hub.logMissingStream(&hub.missingDataGate, "push data: stream not found, possibly closed", "data", f.SID().String())
		f.Release()
		return nil
	}
	c.HandleData(f)
	return nil
}

// handleAckData is the frame-native ACK path. It takes ownership of f.
func (hub *StreamHub) handleAckData(f *wire.Frame) error {
	c, err := hub.getStream(f.SID().Uint64())
	if err != nil {
		hub.logMissingStream(&hub.missingAckGate, "push data ack: stream not found, possibly closed", "ack", f.SID().String())
		f.Release()
		return nil
	}
	c.HandleAck(f)
	return nil
}

// logMissingStream emits a sampled Debug record. A missing SID is normal after
// detach cleanup and can be driven by the peer at line rate, so it must not be
// a Warn.
func (hub *StreamHub) logMissingStream(gate *logging.Gate, msg, kind, sid string) {
	if !hub.host.logEnabled(slog.LevelDebug) {
		return
	}
	ok, suppressed := gate.Allow(time.Now(), time.Second)
	if !ok {
		return
	}
	hub.host.logAt(slog.LevelDebug, logging.ScopeStream, moduleStreamHub, evProtocolViolation, msg,
		"reason", "stream_not_found",
		"kind", kind,
		"sid", logging.Field(sid),
		"suppressed", suppressed)
}

// handleClose and handleCloseAck are the frame-native close paths.
func (hub *StreamHub) handleClose(f *wire.Frame) error {
	c, err := hub.getStream(f.SID().Uint64())
	if err != nil {
		// The stream may have detached (both directions closed) just before the
		// peer's Close arrives. Reply AckClose anyway, otherwise the peer waits
		// for its full close-ack timeout.
		ack, ackErr := wire.NewEmpty(wire.AckCloseStream, f.Dst(), f.Src())
		if ackErr == nil {
			_ = hub.host.SendFrame(ack)
		}
		f.Release()
		return nil
	}
	c.HandleClose(f)
	return nil
}

func (hub *StreamHub) handleCloseAck(f *wire.Frame) error {
	c, err := hub.getStream(f.SID().Uint64())
	if err != nil {
		f.Release()
		return nil
	}
	c.HandleCloseAck(f)
	return nil
}

// recordClosedState 在滞留期届满时将流状态写入 closedStates 环形历史。
// Trace.StreamClosed 事件已在 detach 时刻触发（见 attachStream），此处只落
// 含晚到 ack 的终值记录，不再重复发事件。
func (hub *StreamHub) recordClosedState(state *stream.State) {
	hub.closedMut.Lock()
	defer hub.closedMut.Unlock()

	if len(hub.closedStates) < maxClosedStates {
		hub.closedStates = append(hub.closedStates, state)
	} else {
		hub.closedStates[hub.closedSeq%int64(maxClosedStates)] = state
	}
	hub.closedSeq++
}
