package switcher

import (
	"log/slog"

	"github.com/net-agent/flex/v4/internal/logging"
)

// LogConfig controls the minimum log level for each sub-module.
// A nil *LogConfig passed to NewServer uses DefaultLogConfig().
//
// The zero value is NOT the default: &LogConfig{} means every module at Info.
// Use DefaultLogConfig() as the starting point and override only the modules
// you need. Levels can be changed at runtime with Server.SetLogLevel, as long
// as the base logger's handler also allows the new level.
type LogConfig struct {
	Server   slog.Level // default: Info
	Registry slog.Level // default: Info
	Router   slog.Level // default: Warn
	Context  slog.Level // default: Warn
	Presence slog.Level // default: Warn
}

// DefaultLogConfig returns a LogConfig where Server and Registry log at Info
// (lifecycle and audit events) and the data-path modules log at Warn. Per-packet
// diagnostics (route miss, late ack, send failed) are Debug and stay off until
// an operator enables them.
func DefaultLogConfig() LogConfig {
	return LogConfig{
		Server:   slog.LevelInfo,
		Registry: slog.LevelInfo,
		Router:   slog.LevelWarn,
		Context:  slog.LevelWarn,
		Presence: slog.LevelWarn,
	}
}

// levelVarsFor builds one LevelVar per module from cfg.
func levelVarsFor(cfg LogConfig) map[string]*slog.LevelVar {
	return logging.NewLevelVars(map[string]slog.Level{
		"server":   cfg.Server,
		"registry": cfg.Registry,
		"router":   cfg.Router,
		"context":  cfg.Context,
		"presence": cfg.Presence,
	})
}
