package node

import (
	"log/slog"
	"sync"
	"time"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/wire"
)

// Dispatcher routes inbound frames to control/data lanes. Control handlers keep
// the legacy packet.Buffer signature for source compatibility; the data path
// uses wire.Frame directly so bulk payloads are not copied or re-encoded.
type Dispatcher struct {
	cmdChan  chan *wire.Frame
	dataChan chan *wire.Frame
	running  bool
	chanMut  sync.RWMutex

	// frameDataHandlers is the new, zero-copy data path.
	frameDataHandlers map[wire.Cmd]frameHandler
	// frameCmdHandlers is reserved for control handlers migrated to frames.
	frameCmdHandlers map[wire.Cmd]frameHandler

	cmdHandlers  map[byte]func(*packet.Buffer)
	dataHandlers map[byte]func(*packet.Buffer)
	host         *Node

	// Per-lane, per-kind gates for peer-driven protocol noise.
	cmdUnknownGate  logging.Gate
	cmdHandlerGate  logging.Gate
	dataUnknownGate logging.Gate
	dataHandlerGate logging.Gate
}

type frameHandler func(*wire.Frame) error

// newDispatcher builds a dispatcher and registers the built-in handlers.
// It must be called after the components it references are constructed.
func newDispatcher(host *Node) *Dispatcher {
	d := &Dispatcher{
		host: host,
		// Legacy maps are kept for RegisterCmdHandler/RegisterDataHandler users.
		// Built-in commands are handled by the frame maps below.
		cmdHandlers:  make(map[byte]func(*packet.Buffer)),
		dataHandlers: make(map[byte]func(*packet.Buffer)),
	}

	d.frameCmdHandlers = map[wire.Cmd]frameHandler{
		wire.Cmd(wire.CmdOpenStream):        host.listenHub.handleOpenFrame,
		wire.Cmd(wire.CmdPingDomain):        host.pinger.handlePingFrame,
		wire.Cmd(wire.AckPingDomain):        host.pinger.handleAckFrame,
		wire.Cmd(wire.AckSubscribePresence): host.watcher.handleAckFrame,
		wire.Cmd(wire.CmdNotifyPresence):    host.watcher.handleNotifyFrame,
	}
	d.frameDataHandlers = map[wire.Cmd]frameHandler{
		wire.Cmd(wire.CmdPushStreamData): host.streamHub.handleData,
		wire.Cmd(wire.AckPushStreamData): host.streamHub.handleAckData,
		wire.Cmd(wire.AckOpenStream):     host.dialer.handleAckOpenStreamFrame,
		wire.Cmd(wire.CmdCloseStream):    host.streamHub.handleClose,
		wire.Cmd(wire.AckCloseStream):    host.streamHub.handleCloseAck,
	}
	return d
}

// RegisterCmdHandler 注册控制包处理函数（兼容旧 API）。
func (d *Dispatcher) RegisterCmdHandler(cmd byte, handler func(*packet.Buffer)) {
	d.cmdHandlers[cmd] = handler
}

// RegisterDataHandler 注册有序数据包处理函数（兼容旧 API）。
func (d *Dispatcher) RegisterDataHandler(cmd byte, handler func(*packet.Buffer)) {
	d.dataHandlers[cmd] = handler
}

func (d *Dispatcher) start() error {
	d.chanMut.Lock()
	defer d.chanMut.Unlock()

	if d.running {
		return ErrRepeatRun
	}
	d.running = true

	// 创建不同的缓存队列，避免不同功能的数据包相互影响
	// 根据是否需要有序分为：Cmd 和 Data 两种类型
	d.cmdChan = make(chan *wire.Frame, 4096)  // OpenStream、PushDataAck 等无需保序
	d.dataChan = make(chan *wire.Frame, 1024) // PushData、OpenAck、Close 需要保序

	return nil
}

func (d *Dispatcher) stop() {
	d.chanMut.Lock()
	if d.running {
		d.running = false
		close(d.cmdChan)
		close(d.dataChan)
	}
	d.chanMut.Unlock()
}

func (d *Dispatcher) isRunning() bool {
	d.chanMut.RLock()
	defer d.chanMut.RUnlock()
	return d.running
}

// dispatchFrame always consumes f, including on error.
func (d *Dispatcher) dispatchFrame(f *wire.Frame) error {
	d.chanMut.RLock()
	defer d.chanMut.RUnlock()

	if !d.running {
		d.host.logAt(slog.LevelDebug, logging.ScopeLink, moduleDispatcher, evFrameDropped, "dispatch buffer on stopped node",
			"reason", "node_stopped", "cmd", f.Cmd().String(), "header", f.String())
		f.Release()
		return ErrNodeIsStopped
	}

	switch f.Cmd() {
	case wire.Cmd(wire.CmdPushStreamData), wire.Cmd(wire.AckPushStreamData):
		d.dataChan <- f // PushData is the hot path; ACKs own/release their frame
	case wire.Cmd(wire.CmdOpenStream),
		wire.Cmd(wire.CmdPingDomain),
		wire.Cmd(wire.AckPingDomain),
		wire.Cmd(wire.AckSubscribePresence),
		wire.Cmd(wire.CmdNotifyPresence):
		d.cmdChan <- f
	default:
		d.dataChan <- f
	}

	return nil
}

func (d *Dispatcher) processCmdChan() {
	for f := range d.cmdChan {
		cmd := f.Cmd()
		src, dst := f.Src(), f.Dst()

		// A custom legacy handler overrides the built-in frame handler.
		if handler, ok := d.cmdHandlers[byte(cmd)]; ok {
			b := frameToBuffer(f)
			if b == nil {
				d.logProtocolViolation(&d.cmdUnknownGate, slog.LevelDebug, "unexpected cmd",
					"frame_conversion_failed", cmd, src, dst, nil)
				f.Release()
				continue
			}
			f.Release()
			handler(b)
			// 命令类处理器只做同步解析/就地应答，不保留 buffer 所有权。
			packet.PutBuffer(b)
			continue
		}

		if handler, ok := d.frameCmdHandlers[cmd]; ok {
			err := handler(f)
			if err != nil {
				d.logProtocolViolation(&d.cmdHandlerGate, slog.LevelWarn, "frame cmd handler failed",
					"handler_failed", cmd, src, dst, err)
			}
			// Control frame handlers must not retain f.
			f.Release()
			continue
		}

		d.logProtocolViolation(&d.cmdUnknownGate, slog.LevelWarn, "unknown cmd", "unknown_cmd", cmd, src, dst, nil)
		f.Release()
	}
}

func (d *Dispatcher) processDataChan() {
	for f := range d.dataChan {
		cmd := f.Cmd()
		src, dst := f.Src(), f.Dst()

		// A custom legacy handler overrides the built-in frame handler.
		if handler, ok := d.dataHandlers[byte(cmd)]; ok {
			b := frameToBuffer(f)
			if b == nil {
				d.logProtocolViolation(&d.dataUnknownGate, slog.LevelDebug, "unexpected data cmd",
					"frame_conversion_failed", cmd, src, dst, nil)
				f.Release()
				continue
			}
			f.Release()
			handler(b)
			packet.PutBuffer(b)
			continue
		}

		if handler, ok := d.frameDataHandlers[cmd]; ok {
			err := handler(f)
			if err != nil {
				d.logProtocolViolation(&d.dataHandlerGate, slog.LevelWarn, "frame data handler failed",
					"handler_failed", cmd, src, dst, err)
			}
			// Data frame handlers take ownership of f.
			continue
		}

		d.logProtocolViolation(&d.dataUnknownGate, slog.LevelWarn, "unknown cmd", "unknown_cmd", cmd, src, dst, nil)
		f.Release()
	}
}

// logProtocolViolation emits a sampled protocol-anomaly record. The frame may
// already be released by the handler, so callers pass the header fields they
// captured before invoking the handler.
func (d *Dispatcher) logProtocolViolation(gate *logging.Gate, level slog.Level, msg, reason string, cmd wire.Cmd, src, dst wire.Addr, err error) {
	if !d.host.logEnabled(level) {
		return
	}
	ok, suppressed := gate.Allow(time.Now(), time.Second)
	if !ok {
		return
	}
	attrs := []any{
		"reason", reason,
		"cmd", cmd.String(),
		"src", src.String(),
		"dst", dst.String(),
		"suppressed", suppressed,
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	d.host.logAt(level, logging.ScopeLink, moduleDispatcher, evProtocolViolation, msg, attrs...)
}

// frameToBuffer converts a frame to the legacy packet.Buffer view. The payload
// is copied because the legacy handlers treat the buffer as owned and the
// frame is released immediately afterwards.
func frameToBuffer(f *wire.Frame) *packet.Buffer {
	b := packet.GetBuffer()
	if err := (wire.Codec{}).EncodeHeader(f.Header(), b.Head[:]); err != nil {
		packet.PutBuffer(b)
		return nil
	}
	// The legacy path predates the class bit; its switches use packet.Cmd*.
	b.Head[0] &^= 0x80
	b.Payload = append(b.Payload[:0], f.Payload()...)
	return b
}
