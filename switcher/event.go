package switcher

// Event is the stable, machine-readable name attached to each log record as the
// "event" attribute. Alerting and log queries should use this field instead of
// the human-readable message, so messages can be reworded without breaking
// dashboards.
type Event string

const (
	// Server lifecycle and admission control.
	EvServerStarted     Event = "server_started"
	EvServerStopped     Event = "server_stopped"
	EvServerAcceptError Event = "server_accept_error"
	EvConnOpen          Event = "conn_open"
	EvConnClose         Event = "conn_close"
	EvAuthFailed        Event = "auth_failed"
	EvConnRejected      Event = "conn_rejected"

	// Registry / attach.
	EvAttachRejected  Event = "attach_rejected"
	EvDomainTakeover  Event = "domain_takeover"
	EvIPPoolExhausted Event = "ip_pool_exhausted"
	EvInvariant       Event = "invariant_violation"

	// Routing and data path.
	EvSpoofedSource Event = "spoofed_source"
	EvQuotaDenied   Event = "quota_denied"
	EvRouteMiss     Event = "route_miss"
	EvLateAck       Event = "late_ack"
	EvSendFailed    Event = "send_failed"
	EvWriteFatal    Event = "write_fatal"

	// Presence control plane.
	EvSubscribeChanged      Event = "subscribe_changed"
	EvSubscribeRejected     Event = "subscribe_rejected"
	EvPresenceNotifyDropped Event = "presence_notify_dropped"
	EvPresenceQueueFull     Event = "presence_queue_full"

	// Operational.
	EvConfigChanged    Event = "config_changed"
	EvPanicRecovered   Event = "panic_recovered"
	EvLimiterTableFull Event = "limiter_table_full"
)
