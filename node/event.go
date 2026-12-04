package node

// eventName is the stable, machine-readable name attached to each log record
// as the "event" attribute. Alerting and log queries should use this field
// instead of the human-readable message so messages can be reworded without
// breaking dashboards.
//
// The values are intentionally unexported for now: they are part of the log
// contract documented in docs/node_logging_zh.md, but not yet part of the Go
// API. If a consumer needs to filter by event, the string form is the stable
// interface.
type eventName string

const (
	// Session lifecycle. A session can span many links.
	evSessionStarted    eventName = "session_started"
	evSessionConnecting eventName = "session_connecting"
	evSessionOnline     eventName = "session_online"
	evSessionOffline    eventName = "session_offline"
	evSessionClosed     eventName = "session_closed"
	evConnectFailed     eventName = "connect_failed"

	// One physical link (one Node).
	evNodeStarted     eventName = "node_started"
	evNodeStopped     eventName = "node_stopped"
	evHeartbeatFailed eventName = "heartbeat_failed"
	evLinkWriteFailed eventName = "link_write_failed"

	// Listeners are session-level intents replayed on each link.
	evListenerRegistered eventName = "listener_registered"
	evListenerLost       eventName = "listener_lost"

	// Virtual streams, identified by SID within one link.
	evStreamOpened eventName = "stream_opened"
	evStreamClosed eventName = "stream_closed"
	evLateAck      eventName = "late_ack"
	evDialFailed   eventName = "dial_failed"

	// Control plane and data-path anomalies.
	evPresenceGap        eventName = "presence_gap"
	evPresenceResync     eventName = "presence_resync"
	evPresenceResyncFail eventName = "presence_resync_failed"
	evPresenceResubFail  eventName = "presence_resubscribe_failed"
	evProtocolViolation  eventName = "protocol_violation"
	evFrameDropped       eventName = "frame_dropped"
	evPortExhausted      eventName = "port_exhausted"
	evInvariantViolation eventName = "invariant_violation"
	evPanicRecovered     eventName = "panic_recovered"
)
