package node

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"

	"github.com/net-agent/flex/v4/internal/logging"
	"github.com/net-agent/flex/v4/link"
	"github.com/net-agent/flex/v4/stream"
)

// module is the component that emitted the record. scope answers "which layer",
// module answers "which owner". The scope values live in internal/logging so
// node and switcher share one vocabulary.
const (
	moduleSession    = "session"
	moduleNode       = "node"
	moduleDispatcher = "dispatcher"
	moduleDialer     = "dialer"
	moduleListen     = "listen"
	moduleStreamHub  = "streamhub"
	moduleStream     = "stream"
	modulePresence   = "presence"
	moduleWatcher    = "watcher"
	moduleHeartbeat  = "heartbeat"
	modulePinger     = "pinger"
)

// baseLogArgs returns the attributes every Node-owned record carries. Keeping
// these in one place is what makes link and stream events correlatable: both
// scopes carry link_id, and stream records additionally carry sid. Node records
// are stamped with component=node; stream-package records add their own
// component, so streamLogger deliberately omits it.
func (node *Node) baseLogArgs(scope logging.Scope, module string) []any {
	args := node.linkLogArgs()
	return append([]any{
		"scope", string(scope),
		"module", module,
		"component", string(logging.ComponentNode),
	}, args...)
}

// linkLogArgs returns the link identity fields shared by node and stream
// records.
func (node *Node) linkLogArgs() []any {
	args := make([]any, 0, 8)
	args = append(args, "link_id", node.linkID)
	if domain := node.GetDomain(); domain != "" {
		args = append(args, "domain", logging.Field(domain))
	}
	if node.ip != 0 {
		args = append(args, "ip", node.ip)
	}
	if node.epoch != 0 {
		args = append(args, "epoch", node.epoch)
	}
	if node.network != "" {
		args = append(args, "network", logging.Field(node.network))
	}
	return args
}

// logEnabled reports whether the configured logger accepts level. Callers on
// hot paths should check this before updating a sampling gate so suppressed
// counts are not polluted by records the handler would discard anyway.
func (node *Node) logEnabled(level slog.Level) bool {
	return node != nil && node.logger != nil && node.logger.Enabled(context.Background(), level)
}

func (node *Node) logAt(level slog.Level, scope logging.Scope, module string, event eventName, msg string, attrs ...any) {
	if !node.logEnabled(level) {
		return
	}
	args := node.baseLogArgs(scope, module)
	args = append(args, attrs...)
	node.logger.Event(level, string(event), msg, args...)
}

// streamLogger returns a logger for a stream's own package-level logs. It
// carries link identity and stream_index; the stream adds its own sid label on
// each record, avoiding a duplicate JSON key. Together they join a stream error
// to the link that carried it.
//
// It does not add component: the stream package stamps component=stream on the
// records it owns.
func (node *Node) streamLogger(s *stream.Stream) *slog.Logger {
	args := []any{
		"scope", string(logging.ScopeStream),
		"module", moduleStream,
	}
	args = append(args, node.linkLogArgs()...)
	if s != nil {
		if st := s.GetState(); st != nil {
			args = append(args, "stream_index", st.Index)
		}
	}
	return node.logger.Slog().With(args...)
}

func (node *Node) activeStreamCount() int {
	count := 0
	for _, st := range node.GetStreamStates() {
		if st != nil && !st.IsClosed {
			count++
		}
	}
	return count
}

// connManager.logAt emits session-scope records that exist before a link is
// installed (startup, connect attempts). Records attached to a specific link
// go through Node.logAt instead, so they carry that link's id/ip/epoch rather
// than a stale value from a previous connection.
func (m *connManager) logAt(level slog.Level, scope logging.Scope, module string, event eventName, msg string, attrs ...any) {
	if m == nil || m.logger == nil || !m.logger.Enabled(context.Background(), level) {
		return
	}
	args := []any{
		"scope", string(scope),
		"module", module,
		"component", string(logging.ComponentNode),
	}
	if m.config.Domain != "" {
		args = append(args, "domain", logging.Field(m.config.Domain))
	}
	args = append(args, attrs...)
	m.logger.Event(level, string(event), msg, args...)
}

// presenceState.logAt emits control-scope records for subscriptions that
// outlive a single link.
func (p *presenceState) logAt(level slog.Level, module string, event eventName, msg string, attrs ...any) {
	logger := p.log()
	if logger == nil || !logger.Enabled(context.Background(), level) {
		return
	}
	args := []any{
		"scope", string(logging.ScopeControl),
		"module", module,
		"component", string(logging.ComponentNode),
	}
	if n := p.deps.currentNode(); n != nil {
		args = append(args, "link_id", n.linkID)
		if n.epoch != 0 {
			args = append(args, "epoch", n.epoch)
		}
	} else if epoch := p.deps.epoch(); epoch != 0 {
		args = append(args, "epoch", epoch)
	}
	args = append(args, attrs...)
	logger.Event(level, string(event), msg, args...)
}

// nodeStopReason classifies why a Node's read loop ended. The reason is
// attached to both node_stopped (link scope) and session_offline (session
// scope); the level follows the reason class.
func nodeStopReason(node *Node, err error) (string, slog.Level) {
	if node != nil {
		if reason := node.getCloseReason(); reason != "" {
			switch reason {
			case "heartbeat_failed", "write_failed", "read_timeout", "panic":
				return reason, slog.LevelWarn
			default:
				return reason, slog.LevelInfo
			}
		}
	}
	if err == nil {
		return "closed", slog.LevelInfo
	}
	switch {
	case errors.Is(err, io.EOF):
		return "peer_closed", slog.LevelInfo
	case errors.Is(err, net.ErrClosed), errors.Is(err, link.ErrWriterClosed), errors.Is(err, io.ErrClosedPipe):
		return "link_closed", slog.LevelInfo
	case errors.Is(err, context.Canceled):
		return "canceled", slog.LevelInfo
	case errors.Is(err, link.ErrWriteFailed):
		return "write_failed", slog.LevelWarn
	case errors.Is(err, context.DeadlineExceeded):
		return "read_timeout", slog.LevelWarn
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "read_timeout", slog.LevelWarn
	}
	return "read_error", slog.LevelWarn
}
