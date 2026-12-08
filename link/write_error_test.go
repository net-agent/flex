package link

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/require"
)

// failingWriteTransport blocks reads until Close and always fails writes.
type failingWriteTransport struct {
	closeOnce sync.Once
	closed    chan struct{}
}

func newFailingWriteTransport() *failingWriteTransport {
	return &failingWriteTransport{closed: make(chan struct{})}
}

func (t *failingWriteTransport) ReadHeader([]byte) error {
	<-t.closed
	return io.ErrClosedPipe
}

func (t *failingWriteTransport) ReadPayload(int) ([]byte, error) {
	return nil, io.ErrClosedPipe
}

func (t *failingWriteTransport) WriteFrames([]FrameBytes) error {
	return errors.New("boom: transport write failed")
}

func (t *failingWriteTransport) SetReadDeadline(time.Time) error  { return nil }
func (t *failingWriteTransport) SetWriteDeadline(time.Time) error { return nil }
func (t *failingWriteTransport) LocalAddr() net.Addr              { return testAddr("local") }
func (t *failingWriteTransport) RemoteAddr() net.Addr             { return testAddr("remote") }

func (t *failingWriteTransport) Close() error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}

type testAddr string

func (a testAddr) Network() string { return "test" }
func (a testAddr) String() string  { return string(a) }

func TestReadFrameReportsWriteFailure(t *testing.T) {
	tr := newFailingWriteTransport()
	l := NewDirect(tr)
	t.Cleanup(func() { _ = l.Close() })

	f, err := wire.NewData(wire.Addr{IP: 1, Port: 1}, wire.Addr{IP: 2, Port: 2}, []byte("x"))
	require.NoError(t, err)
	require.NoError(t, l.SendFrame(f))

	_, err = l.ReadFrame()
	require.Error(t, err)
	require.ErrorIs(t, err, ErrWriteFailed, "read error must expose the writer cause: %v", err)
	require.Contains(t, err.Error(), "boom")
	require.ErrorIs(t, err, io.ErrClosedPipe, "the original read error must remain discoverable")
	require.Error(t, l.WriteErr())
}
