package core

import (
	"log/slog"
	"sync/atomic"
)

var globalLogger atomic.Pointer[slog.Logger]

// SetLogger installs l as the process logger and slog default.
func SetLogger(l *slog.Logger) {
	if l == nil {
		l = slog.Default()
	}
	globalLogger.Store(l)
	slog.SetDefault(l)
}

// GetLogger returns the installed process logger, falling back to slog.Default().
func GetLogger() *slog.Logger {
	if l := globalLogger.Load(); l != nil {
		return l
	}
	return slog.Default()
}
