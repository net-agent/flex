package stream

import (
	"testing"
	"time"

	"github.com/net-agent/flex/v4/packet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// P2 regression: when stream is already closed, Write should deterministically
// return ErrWriterIsClosed even if deadline is also expired.
func TestWriteClosedBeatsDeadlineDeterministically(t *testing.T) {
	for i := 0; i < 100; i++ {
		s := New(&mockWriter{}, 1024)
		require.NoError(t, s.SetWriteDeadline(time.Now().Add(-time.Millisecond)))
		require.NoError(t, s.CloseWrite())

		_, err := s.Write([]byte("x"))
		require.Equal(t, ErrWriterIsClosed, err, "iteration=%d", i)
	}
}

// P2 regression: ACK release should never increase window above the initial limit.
func TestAckReleaseShouldBeCappedToInitialWindow(t *testing.T) {
	s := New(&mockWriter{}, 100)
	initial := s.window.Available()

	ack := packet.NewBufferWithCmd(packet.AckPushStreamData)
	ack.SetDataACKSize(500)
	s.HandleAckPushStreamData(ack)

	assert.Equal(t, initial, s.window.Available(),
		"ACK without outstanding data should not increase window beyond initial size")
}

// P2 regression: after partial consume, oversized ACK should at most restore to initial window.
func TestAckOversizeShouldNotOverRestoreWindow(t *testing.T) {
	s := New(&mockWriter{}, 100)

	wn, err := s.Write(make([]byte, 80))
	require.NoError(t, err)
	require.Equal(t, 80, wn)
	require.Equal(t, int32(20), s.window.Available())

	ack := packet.NewBufferWithCmd(packet.AckPushStreamData)
	ack.SetDataACKSize(200)
	s.HandleAckPushStreamData(ack)

	assert.Equal(t, int32(100), s.window.Available(),
		"oversized ACK should not restore window beyond initial size")
}
