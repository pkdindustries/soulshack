package bot

import (
	"log/slog"
	"os"

	"github.com/lmittmann/tint"

	"pkdindustries/soulshack/internal/core"
)

// initLogger configures the process slog handler and installs it via core.SetLogger.
// level: debug, info, warn, error (default: info)
// format: text (colorized tint), json (default: text)
func initLogger(level, format string) {
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}

	var handler slog.Handler
	if format == "json" {
		handler = slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
			Level: slogLevel,
		})
	} else {
		handler = tint.NewHandler(os.Stderr, &tint.Options{
			Level:      slogLevel,
			TimeFormat: "15:04:05",
		})
	}

	core.SetLogger(slog.New(handler))
}
