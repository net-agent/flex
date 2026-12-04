package stream

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/net-agent/flex/v4/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decodeJSONLogRecords parses each JSON line emitted by slog.NewJSONHandler.
// Assertions on these maps exercise the structured contract (event/level/sid)
// rather than the human-readable message.
func decodeJSONLogRecords(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		require.NoErrorf(t, json.Unmarshal([]byte(line), &rec), "invalid log line %q", line)
		recs = append(recs, rec)
	}
	return recs
}

func recordsForEvent(recs []map[string]any, event Event) []map[string]any {
	var out []map[string]any
	for _, rec := range recs {
		if rec["event"] == string(event) {
			out = append(out, rec)
		}
	}
	return out
}

func TestStreamOverflowLogsExactlyOnce(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))

	s := New(&mockWriter{}, 1) // receive limit is clamped to DefaultSplitSize
	s.SetLogger(logger)
	s.SetSID("2:100->1:80")

	src := wire.Addr{IP: 2, Port: 100}
	dst := wire.Addr{IP: 1, Port: 80}
	fill, err := wire.NewData(src, dst, make([]byte, DefaultSplitSize))
	require.NoError(t, err)
	s.HandleData(fill)
	require.Equal(t, DefaultSplitSize, s.available())

	// Keep sending outside the window. failOnce must collapse the incident to
	// one stream_overflow record even though the peer keeps violating it.
	for i := 0; i < 3; i++ {
		over, err := wire.NewData(src, dst, []byte("x"))
		require.NoError(t, err)
		s.HandleData(over)
	}

	overflow := recordsForEvent(decodeJSONLogRecords(t, &out), EvStreamOverflow)
	require.Len(t, overflow, 1, "one overflow incident must emit exactly one event")
	rec := overflow[0]
	assert.Equal(t, "ERROR", rec["level"])
	assert.Equal(t, "stream", rec["component"])
	assert.Equal(t, "2:100->1:80", rec["sid"])
	assert.Equal(t, "overflow", rec["reason"])
	assert.Equal(t, float64(DefaultSplitSize), rec["buffered"])
	assert.Equal(t, float64(DefaultSplitSize), rec["limit"])
	assert.Equal(t, "recv buffer overflow, closing stream", rec["msg"])
}

func TestStreamAckFailureLogsEvent(t *testing.T) {
	var out bytes.Buffer
	var loggedErr error
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == "error" && a.Value.Kind() == slog.KindAny {
				if err, ok := a.Value.Any().(error); ok {
					loggedErr = err
				}
			}
			return a
		},
	}))

	sendErr := errors.New("ack write failed")
	a := newAckTracker(func(uint16) error { return sendErr }, nil, logger)
	a.sid = "2:100->1:80"
	a.add(1)
	a.flush()

	assert.ErrorIs(t, loggedErr, sendErr, "error attribute must carry the error object, not a preformatted string")

	failed := recordsForEvent(decodeJSONLogRecords(t, &out), EvStreamAckFailed)
	require.Len(t, failed, 1)
	rec := failed[0]
	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, "stream", rec["component"])
	assert.Equal(t, "2:100->1:80", rec["sid"])
	assert.Equal(t, "ack write failed", rec["error"])
}

func TestSetLoggerNilPreservesLogger(t *testing.T) {
	s := New(&mockWriter{}, 0)
	require.NotNil(t, s.logger)
	require.NotNil(t, s.acks.logger)

	origStreamLogger := s.logger
	origAckLogger := s.acks.logger
	s.SetLogger(nil)
	assert.Same(t, origStreamLogger, s.logger, "nil must not clear the stream logger")
	assert.Same(t, origAckLogger, s.acks.logger, "nil must not clear the ack logger")

	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s.SetLogger(logger)
	assert.Same(t, logger, s.logger.Slog())
	assert.Same(t, s.logger, s.acks.logger, "SetLogger must rewire the ack tracker")

	s.SetLogger(nil)
	assert.Same(t, logger, s.logger.Slog(), "nil must not clear a configured logger")

	// The retained logger must still emit the dropped-frame contract.
	s.SetSID("2:0->1:0")
	empty, err := wire.NewData(wire.Addr{IP: 2}, wire.Addr{IP: 1}, nil)
	require.NoError(t, err)
	s.HandleData(empty)

	dropped := recordsForEvent(decodeJSONLogRecords(t, &out), EvStreamDroppedFrame)
	require.Len(t, dropped, 1)
	rec := dropped[0]
	assert.Equal(t, "DEBUG", rec["level"])
	assert.Equal(t, "stream", rec["component"])
	assert.Equal(t, "2:0->1:0", rec["sid"])
	assert.Equal(t, "empty_payload", rec["reason"])
}
