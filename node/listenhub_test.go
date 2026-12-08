package node

import (
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/packet"
	"github.com/net-agent/flex/v4/stream"
	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetListenerByPort(t *testing.T) {
	hub := newListenHub(newTestNode(t), newTestPool(t))
	port1 := uint16(100)
	port2 := uint16(200)

	hub.listeners.Store(port1, 123)
	_, err := hub.getListenerByPort(port1)
	assert.Equal(t, err, ErrConvertListenerFailed, "cover: convert listener failed")

	l := &Listener{}
	hub.listeners.Store(port2, l)
	ret, err := hub.getListenerByPort(port2)
	assert.Nil(t, err)
	assert.Equal(t, ret, l)
}

func TestNodeListen(t *testing.T) {
	node1, node2 := Pipe("test1", "test2")

	l, err := node1.Listen(80)
	assert.Nil(t, err, "listen should be ok")
	assert.NotNil(t, l, "listener should not be nil")
	assert.Equal(t, l.Addr().Network(), "flex", "test Addr().Network()")
	assert.Equal(t, l.Addr().String(), "1:80", "test Addr().String()")

	_, err = node1.Listen(80)
	assert.Equal(t, err, ErrListenPortIsUsed, "listen on one port twice")

	var wg sync.WaitGroup

	// accept test
	wg.Add(1)
	go func() {
		defer wg.Done()
		// 第一个连接为正常连接
		// 第二个为关闭错误

		_, err := l.Accept()
		assert.Nil(t, err, "accept should be ok")

		err = l.Close()
		assert.Nil(t, err)
		err = l.Close()
		assert.Equal(t, ErrListenerClosed, err)

		_, err = l.Accept()
		assert.NotNil(t, err, "test: accept close listener")
	}()

	c, err := node2.Dial("1:80")
	assert.Nil(t, err, "test dial")
	c.Close()
	wg.Wait()
}

func TestHandleOpenFrameWithoutListenerRepliesAckError(t *testing.T) {
	n, frames := newTappedNode(t)

	f, err := wire.NewControl(
		wire.CmdOpenStream,
		wire.Addr{IP: 2, Port: 100},
		wire.Addr{IP: 1, Port: 80}, // no listener registered on port 80
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, n.listenHub.handleOpenFrame(f))
	f.Release() // control-lane handler; the dispatcher owns the frame

	ack := requireFrame(t, frames)
	assert.Equal(t, wire.Cmd(wire.AckOpenStream), ack.cmd)
	assert.Equal(t, wire.Addr{IP: 1, Port: 80}, ack.src)
	assert.Equal(t, wire.Addr{IP: 2, Port: 100}, ack.dst)
	decoded := packet.DecodeOpenStreamACK(ack.payload)
	assert.False(t, decoded.OK)
	assert.Equal(t, ErrListenerNotFound.Error(), decoded.Error)
}

func TestHandleOpenFrameDuplicateSIDIsRejected(t *testing.T) {
	h := &captureHandler{}
	// No link: the rejected stream's Close fails fast at SendClose instead of
	// waiting for a close ack, so the duplicate-SID path stays cheap to test.
	n := New(nil)
	n.SetLogger(slog.New(h))
	defer n.Close()

	l, err := n.Listen(80)
	require.NoError(t, err)
	defer l.Close()

	src, dst := wire.Addr{IP: 2, Port: 100}, wire.Addr{IP: 1, Port: 80}
	for i := 0; i < 2; i++ {
		f, err := wire.NewControl(wire.CmdOpenStream, src, dst, nil)
		require.NoError(t, err)
		require.NoError(t, n.listenHub.handleOpenFrame(f))
		f.Release()
	}

	// The first stream is queued on the listener; the duplicate SID must not
	// attach a second one.
	assert.Len(t, n.streamHub.GetStreamStates(), 1)
	assert.True(t, h.contains("write ack-msg failed"))
}

func TestHandleOpenFrameAckWriteFailureIsLogged(t *testing.T) {
	h := &captureHandler{}
	n := New(nil) // no link: the ack write must fail and be logged
	n.SetLogger(slog.New(h))
	defer n.Close()

	f, err := wire.NewControl(
		wire.CmdOpenStream,
		wire.Addr{IP: 100, Port: 100},
		wire.Addr{IP: 200, Port: 200}, // no listener, and the ack cannot be sent
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, n.listenHub.handleOpenFrame(f))
	f.Release()

	assert.True(t, h.contains("write ack-msg failed"))
}

func TestAcceptErr(t *testing.T) {
	l := &Listener{}

	l.streams = make(chan *stream.Stream, 10)
	l.streams <- nil
	_, err := l.Accept()
	assert.Equal(t, ErrListenerClosed, err)
}

func TestHandleCmdOpenStream_BacklogFullReturnsAckError(t *testing.T) {
	oldTimeout := listenerEnqueueTimeout
	listenerEnqueueTimeout = 20 * time.Millisecond
	defer func() { listenerEnqueueTimeout = oldTimeout }()

	n1, n2 := Pipe("test1", "test2")
	l, err := n2.Listen(80)
	assert.Nil(t, err)

	ll := l.(*Listener)
	for i := 0; i < cap(ll.streams); i++ {
		ll.streams <- stream.New(nil, 0)
	}

	_, err = n1.Dial("test2:80")
	assert.NotNil(t, err)
	assert.Equal(t, ErrListenerBacklogFull.Error(), err.Error())
}
