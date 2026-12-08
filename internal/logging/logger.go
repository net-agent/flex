// Package logging is flex's project-wide structured logging layer.
//
// It owns the cross-cutting pieces that used to be copied into node and
// switcher: event stamping, per-module level filtering, hot-path rate gates,
// bounded keyed sampling and client-controlled string sanitizing.
//
// Domain packages keep their own event catalogs and base fields (link_id, sid,
// ctx_id, ...). They should use Logger from this package instead of growing a
// local log helper or a second copy of Gate/KeyedSampler/Field.
package logging

import (
	"context"
	"log/slog"
)

// Component identifies the top-level subsystem that emitted a record. It makes
// node and switcher records unambiguous when both run in one process and lets
// query pipelines group by role without parsing module names.
type Component string

const (
	ComponentNode     Component = "node"
	ComponentSwitcher Component = "switcher"
	ComponentStream   Component = "stream"
)

// Logger wraps *slog.Logger with the project's event and level conventions.
// It deliberately stays thin: callers still choose the handler and the sink.
//
// Logger is safe to copy as a pointer. With returns a new Logger; it does not
// mutate the receiver.
type Logger struct {
	*slog.Logger
}

// From wraps base. A nil base means slog.Default().
func From(base *slog.Logger) *Logger {
	if base == nil {
		base = slog.Default()
	}
	return &Logger{Logger: base}
}

// With returns a child Logger with args appended to its base attributes.
func (l *Logger) With(args ...any) *Logger {
	if l == nil || l.Logger == nil {
		return From(nil).With(args...)
	}
	return &Logger{Logger: l.Logger.With(args...)}
}

// Slog returns the underlying *slog.Logger. It is the bridge for APIs that
// still accept a plain slog logger, such as stream.SetLogger.
func (l *Logger) Slog() *slog.Logger {
	if l == nil || l.Logger == nil {
		return slog.Default()
	}
	return l.Logger
}

// Event emits a record with the stable event attribute attached. The record is
// dropped before formatting when level is disabled, so hot paths can call this
// without building expensive attributes first.
func (l *Logger) Event(level slog.Level, event, msg string, attrs ...any) {
	if l == nil || l.Logger == nil {
		return
	}
	ctx := context.Background()
	if !l.Logger.Enabled(ctx, level) {
		return
	}
	attrs = append(attrs, "event", event)
	l.Logger.Log(ctx, level, msg, attrs...)
}

// EventContext is Event with a caller-supplied context.
func (l *Logger) EventContext(ctx context.Context, level slog.Level, event, msg string, attrs ...any) {
	if l == nil || l.Logger == nil {
		return
	}
	if !l.Logger.Enabled(ctx, level) {
		return
	}
	attrs = append(attrs, "event", event)
	l.Logger.Log(ctx, level, msg, attrs...)
}

// levelHandler applies a runtime-adjustable minimum level on top of an existing
// handler. The underlying handler still applies its own level, so raising a
// module above the base handler's floor works, while lowering it below the
// floor cannot resurrect records the base handler would discard.
type levelHandler struct {
	level *slog.LevelVar
	inner slog.Handler
}

func (h *levelHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.level.Level() && h.inner.Enabled(ctx, l)
}

func (h *levelHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.inner.Handle(ctx, r)
}

func (h *levelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &levelHandler{level: h.level, inner: h.inner.WithAttrs(attrs)}
}

func (h *levelHandler) WithGroup(name string) slog.Handler {
	return &levelHandler{level: h.level, inner: h.inner.WithGroup(name)}
}

// NewModuleLogger creates a Logger with a module attribute and an optional
// runtime-adjustable minimum level. If level is nil, only the base handler's
// level applies.
func NewModuleLogger(base *slog.Logger, level *slog.LevelVar, module string) *Logger {
	if base == nil {
		base = slog.Default()
	}
	h := base.Handler()
	if level != nil {
		h = &levelHandler{level: level, inner: h}
	}
	logger := slog.New(h)
	if module != "" {
		logger = logger.With("module", module)
	}
	return From(logger)
}

// NewLevelVar returns a LevelVar initialized to level.
func NewLevelVar(level slog.Level) *slog.LevelVar {
	lv := new(slog.LevelVar)
	lv.Set(level)
	return lv
}

// NewLevelVars builds one runtime-adjustable LevelVar per module from cfg.
func NewLevelVars(cfg map[string]slog.Level) map[string]*slog.LevelVar {
	out := make(map[string]*slog.LevelVar, len(cfg))
	for module, level := range cfg {
		out[module] = NewLevelVar(level)
	}
	return out
}
