package stream

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
)

type Direction int

const (
	KB = 1024
	MB = 1024 * KB

	DefaultSplitSize = 16 * KB

	// MaxWindowSize 是协商窗口的硬上限。
	// 窗口值来自对端应答，若不钳制，恶意对端可返回 0x7FFFFFFF 迫使本端
	// 按窗口大小分配接收缓冲（每流可达数百 MB）。合法对端只会返回
	// min(双方本地窗口)，因此该上限不影响正常协商。
	MaxWindowSize int32 = 16 * MB

	DirectionOutbound Direction = 1 // local → remote
	DirectionInbound  Direction = 2 // remote → local
)

var (
	// Flow Control Parameters (Global Defaults)
	DefaultWindowSize      int32         = 2 * MB
	DefaultCloseAckTimeout time.Duration = time.Second * 2
)

type Stream struct {
	sender    *sender
	state     *State
	stateMu   sync.RWMutex // protects non-atomic state fields
	boundPort uint16       // 占用的端口。应当在Dial时进行绑定

	// for reader
	rchanMu      sync.RWMutex // 保护 readClosed 状态位（供观测与幂等关闭）
	readClosed   bool
	recv         *recvBuffer
	readMu       sync.Mutex // 序列化 Read 调用（net.Conn 契约）
	readDeadline *DeadlineGuard

	// for ack batching
	acks     *ackTracker
	ackOnce  sync.Once
	failOnce sync.Once

	// for writer
	writeCallMu   sync.Mutex // serializes Write call-order for stream-ordered semantics
	writeMu       sync.Mutex // serializes write/CloseWrite, protects writeClosed and closeCh
	writeClosed   bool
	window        *WindowGuard
	writeDeadline *DeadlineGuard

	// for closer
	closeCh         chan struct{} // closed when CloseWrite is called, to interrupt blocked Write
	closeAckCh      chan struct{}
	closeAckTimeout time.Duration

	// lifecycle hook: called once when both read+write are closed.
	closeMask  atomic.Uint32
	detachDone atomic.Bool
	onDetachMu sync.RWMutex
	onDetachFn func()

	logger   *logging.Logger
	sid      string       // human-readable src->dst label used by logs
	dropGate logging.Gate // rate gate for dropped-frame Debug records
}

func (s *Stream) GetState() *State {
	st := &State{}

	s.stateMu.RLock()
	st.Index = s.state.Index
	st.IsClosed = s.state.IsClosed
	st.Created = s.state.Created
	st.Closed = s.state.Closed
	st.CloseReason = s.state.CloseReason
	st.Direction = s.state.Direction
	st.LocalDomain = s.state.LocalDomain
	st.LocalAddr = s.state.LocalAddr
	st.RemoteDomain = s.state.RemoteDomain
	st.RemoteAddr = s.state.RemoteAddr
	s.stateMu.RUnlock()

	s.rchanMu.RLock()
	st.ReadClosed = s.readClosed
	s.rchanMu.RUnlock()

	s.writeMu.Lock()
	st.WriteClosed = s.writeClosed
	s.writeMu.Unlock()

	st.SentBufferCount = atomic.LoadInt32(&s.state.SentBufferCount)
	st.RecvBufferCount = atomic.LoadInt32(&s.state.RecvBufferCount)
	st.RecvDataSize = atomic.LoadInt64(&s.state.RecvDataSize)
	st.RecvAckTotal = atomic.LoadInt64(&s.state.RecvAckTotal)
	st.SentAckTotal = atomic.LoadInt64(&s.state.SentAckTotal)
	st.BytesRead = atomic.LoadInt64(&s.state.BytesRead)
	st.BytesWritten = atomic.LoadInt64(&s.state.BytesWritten)

	return st
}

func (s *Stream) String() string {
	return fmt.Sprintf("[%v][%v,%v]", directionStr(s.state.Direction), s.state.LocalAddr.String(), s.state.RemoteAddr.String())
}

var streamIndex int32 = 0

func New(pwriter Writer, initialWindowSize int32) *Stream {
	return newStream(initialWindowSize, func(counter *int32) *sender {
		return newSender(pwriter, counter)
	})
}

// NewWithEndpoint builds a Stream whose frames go to ep. The node uses this
// constructor; New is the legacy packet.Writer compatibility path.
func NewWithEndpoint(ep Endpoint, initialWindowSize int32) *Stream {
	return newStream(initialWindowSize, func(counter *int32) *sender {
		return newSenderWithEndpoint(ep, counter)
	})
}

func newStream(initialWindowSize int32, mkSender func(*int32) *sender) *Stream {
	if initialWindowSize <= 0 {
		initialWindowSize = DefaultWindowSize
	}

	state := &State{
		Index:   atomic.AddInt32(&streamIndex, 1),
		Created: time.Now(),
	}
	s := &Stream{
		state:           state,
		recv:            newRecvBuffer(initialWindowSize),
		window:          NewWindowGuard(initialWindowSize, 16),
		readDeadline:    &DeadlineGuard{},
		writeDeadline:   &DeadlineGuard{},
		closeCh:         make(chan struct{}),
		closeAckCh:      make(chan struct{}, 1),
		closeAckTimeout: DefaultCloseAckTimeout,
		logger:          logging.From(slog.Default()),
	}
	s.sender = mkSender(&state.SentBufferCount)
	s.acks = newAckTracker(s.sender.SendDataAck, func(n int64) {
		atomic.AddInt64(&s.state.SentAckTotal, n)
	}, s.logger.Slog())
	return s
}

func NewDialStream(w Writer,
	localDomain string, localIP, localPort uint16,
	remoteDomain string, remoteIP, remotePort uint16,
	initialWindowSize int32) *Stream {
	return newDialStream(New(w, initialWindowSize),
		localDomain, localIP, localPort, remoteDomain, remoteIP, remotePort)
}

// NewDialStreamWithEndpoint is the node's frame-native dial constructor.
func NewDialStreamWithEndpoint(ep Endpoint,
	localDomain string, localIP, localPort uint16,
	remoteDomain string, remoteIP, remotePort uint16,
	initialWindowSize int32) *Stream {
	return newDialStream(NewWithEndpoint(ep, initialWindowSize),
		localDomain, localIP, localPort, remoteDomain, remoteIP, remotePort)
}

func newDialStream(s *Stream,
	localDomain string, localIP, localPort uint16,
	remoteDomain string, remoteIP, remotePort uint16) *Stream {
	s.setLocal(localIP, localPort)
	s.setRemote(remoteIP, remotePort) // remoteIP 可能在收到 Ack 后再补充
	s.SetBoundPort(localPort)
	s.state.Direction = DirectionOutbound
	s.state.LocalDomain = localDomain
	s.state.RemoteDomain = remoteDomain
	return s
}

func NewAcceptStream(w Writer,
	localDomain string, localIP, localPort uint16,
	remoteDomain string, remoteIP, remotePort uint16,
	initialWindowSize int32) *Stream {
	return newAcceptStream(New(w, initialWindowSize),
		localDomain, localIP, localPort, remoteDomain, remoteIP, remotePort)
}

// NewAcceptStreamWithEndpoint is the node's frame-native accept constructor.
func NewAcceptStreamWithEndpoint(ep Endpoint,
	localDomain string, localIP, localPort uint16,
	remoteDomain string, remoteIP, remotePort uint16,
	initialWindowSize int32) *Stream {
	return newAcceptStream(NewWithEndpoint(ep, initialWindowSize),
		localDomain, localIP, localPort, remoteDomain, remoteIP, remotePort)
}

func newAcceptStream(s *Stream,
	localDomain string, localIP, localPort uint16,
	remoteDomain string, remoteIP, remotePort uint16) *Stream {
	s.setLocal(localIP, localPort)
	s.setRemote(remoteIP, remotePort)
	s.state.Direction = DirectionInbound
	s.state.LocalDomain = localDomain
	s.state.RemoteDomain = remoteDomain
	return s
}

func (s *Stream) GetReadWriteSize() (int64, int64) {
	return atomic.LoadInt64(&s.state.BytesRead), atomic.LoadInt64(&s.state.BytesWritten)
}

func (s *Stream) SetBoundPort(port uint16) { s.boundPort = port }
func (s *Stream) GetBoundPort() uint16     { return s.boundPort }
func (s *Stream) SetRemoteDomain(domain string) {
	s.stateMu.Lock()
	s.state.RemoteDomain = domain
	s.stateMu.Unlock()
}
func (s *Stream) SetLogger(l *slog.Logger) {
	if l == nil {
		return
	}
	s.logger = logging.From(l)
	if s.acks != nil {
		s.acks.logger = s.logger
	}
}

// SetSID sets the human-readable SID label ("src->dst") used in stream logs.
// The StreamHub sets it when a stream is attached; call it before the stream
// is used. It is intentionally a label, not the routing key: the hub keys
// streams by the packed uint64 SID.
func (s *Stream) SetSID(sid string) {
	s.sid = sid
	if s.acks != nil {
		s.acks.sid = sid
	}
}

// logSuppressWindow is the per-stream window for repeated drop and ack-failure
// records (dropped frames at Debug, failed ACKs at Warn). Overflow is a
// one-shot incident and is deliberately not gated.
const logSuppressWindow = time.Second

// logEnabled reports whether the configured logger accepts level. Hot paths
// should check it before touching a sampling gate so records the handler would
// discard anyway do not pollute suppressed counts.
func (s *Stream) logEnabled(level slog.Level) bool {
	return s != nil && s.logger != nil && s.logger.Slog().Enabled(context.Background(), level)
}

// logAt emits a stream-package record with component=stream and the stream SID
// label attached. Node injects a logger that also carries
// link_id/domain/epoch/stream_index; SetSID lets standalone streams add sid
// without duplicate JSON keys. The level check happens before attributes are
// built so disabled records stay cheap.
func (s *Stream) logAt(level slog.Level, event Event, msg string, attrs ...any) {
	if !s.logEnabled(level) {
		return
	}
	base := make([]any, 0, len(attrs)+4)
	base = append(base, "component", string(logging.ComponentStream))
	if s.sid != "" {
		base = append(base, "sid", logging.Field(s.sid))
	}
	base = append(base, attrs...)
	s.logger.Event(level, string(event), msg, base...)
}

func directionStr(d Direction) string {
	if d == DirectionOutbound {
		return "local-remote"
	}
	if d == DirectionInbound {
		return "remote-local"
	}
	return "invalid"
}
