// Package node implements a multiplexed endpoint: one physical link carries
// many streams, control requests and presence subscriptions.
//
// # Layers
//
// A Node is one physical connection. A Session is a reconnect layer above a
// Node: it keeps listener and presence intents alive across links.
//
// # Node layout
//
//	node.go        Node: identity, frame routing, lifecycle, public facade
//	dispatcher.go  inbound frame lanes (control/data) and handler ownership
//	streamhub.go   stream table keyed by SID, detach retention, closed history
//	dialer.go      outbound streams (OpenStream request/response)
//	listenhub.go   inbound streams and the listener backlog
//	pinger.go      RTT probes
//	watcher.go     presence subscriptions for one connection
//	presence_view.go  local presence state with per-domain versioning
//	controlcall.go shared request/response skeleton (dial, ping, watch)
//	heartbeat.go   liveness probe (heartbeat_observe.go holds its accessors)
//	observe.go     snapshot, rates, trace hooks and failure counters
//	event.go       stable log event names
//	log.go         node log helpers (scopes, base fields, component stamping)
//	scheduler.go   link write-scheduling configuration
//	connect.go     v4 handshake entry point
//
// # Session layout
//
//	session.go            Session facade and wiring
//	session_conn.go       connManager: backoff loop and current-Node state
//	session_attempt.go    connAttempt: one attempt (dial, handshake, Node, install)
//	session_listener.go   listenerSet: listener intents survive reconnects
//	session_presence.go   presenceState: subscriptions survive reconnects
//
// # Reading order
//
//  1. node.go (Serve, Close, SendFrame, readLoop)
//  2. dispatcher.go (which lane owns a frame)
//  3. streamhub.go (SID lifecycle)
//  4. dialer.go and listenhub.go (one outbound, one inbound)
//  5. pinger.go and watcher.go (control services)
//  6. controlcall.go (shared request/response skeleton)
//  7. observe.go (metrics and trace hooks)
//  8. event.go and log.go (logging contract: scope/event/link_id/sid)
//  9. session*.go (reconnect layer)
//
// # Frame ownership
//
// Data-lane handlers (push data, push ack, open-stream ack, close, close ack)
// take ownership of the frame and must release it. Control-lane handlers
// (open stream, ping, presence) must neither retain nor release it; the
// dispatcher releases it after the handler returns.
//
// # Invariants
//
//  1. Port domains: dial/listen/stream share one port pool; ping and watch
//     each use an independent pool. A dialed stream owns its local port and
//     releases it on detach.
//  2. SID lifecycle: attach -> detach (StreamClosed hook) -> retention ->
//     cleanup and closed-state history.
//  3. Close order: done -> dispatcher -> listeners -> streams -> link.
//  4. Local routing: frames addressed to this node (IP 0 or node.ip) go to
//     the local dispatcher; everything else goes to the link.
//  5. Heartbeat: a failed probe to the switcher closes the node; any remote
//     write refreshes the liveness timer.
//  6. Session: Node installation and Close are serialized by connManager.mu,
//     and listener replay is part of that critical section. Presence intents
//     outlive a connection and are reconciled with an epoch-scoped snapshot.
//
// # Logging
//
// Every Node-owned record carries scope (session/link/control/stream),
// module, component=node, event and link_id. Stream records additionally carry
// sid and stream_index, so a stream event can always be joined to the physical
// link that carried it; the stream package stamps component=stream on records
// it owns. The Gate/Field primitives live in internal/logging. See
// docs/node_logging_zh.md for the event catalog.
//
// # Compatibility
//
// The frame-native path is the only built-in path. packet.Conn/packet.Buffer,
// Node.WriteBuffer and Dispatcher.RegisterCmdHandler/RegisterDataHandler are
// retained for source compatibility; legacy peers are converted at the link
// transport boundary (link.NewPacketTransport), not in handlers.
//
// See docs/node_review_map_zh.md for the full review map, lock domains and
// change-impact guide.
package node
