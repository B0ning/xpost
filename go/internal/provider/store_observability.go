package provider

import (
	"context"
	"log/slog"
	"time"

	"xpost/internal/logging"
)

// storeEvent is deliberately key-free: source, stage, outcome and revision are
// fixed diagnostics; paths, documents and upstream error text never enter logs.
func storeEvent(ctx context.Context, action, stage, outcome, code string, source Source, revision uint64, started time.Time) {
	level := slog.LevelInfo
	if outcome != "ok" {
		level = slog.LevelWarn
	}
	logging.Emit(ctx, level, "provider store", logging.Event{
		Name: "provider_store", Stage: stage, Outcome: outcome, ErrorCode: code, Duration: time.Since(started),
	}, slog.String("action", action), slog.String("source", string(source)), slog.Uint64("provider_revision", revision))
}
