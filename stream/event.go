package stream

// Event is the stable, machine-readable name attached to a stream log record
// as the "event" attribute. Alerts and log queries should key on this field
// instead of the human-readable message, so messages can be reworded without
// breaking dashboards.
type Event string

const (
	// EvStreamOverflow is emitted once per stream at Error level when the
	// receive buffer is full and the peer keeps sending outside the negotiated
	// window. It is followed by a fail-close of the stream.
	EvStreamOverflow Event = "stream_overflow"

	// EvStreamProtocolError is emitted at Warn level for protocol violations
	// detected outside a specific stream, e.g. by the legacy Pipe demuxer.
	EvStreamProtocolError Event = "stream_protocol_error"

	// EvStreamAckFailed is emitted at Warn level when SendDataAck fails.
	EvStreamAckFailed Event = "stream_ack_failed"

	// EvStreamDroppedFrame is emitted at Debug level when an inbound frame is
	// discarded without failing the stream (empty payload, read side closed).
	EvStreamDroppedFrame Event = "stream_dropped_frame"
)
