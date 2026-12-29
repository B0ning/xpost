package app

import (
	"context"
	"log/slog"
	"time"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

func cardEvent(ctx context.Context, stage, outcome, code string, elapsed time.Duration, fields ...slog.Attr) {
	level := slog.LevelDebug
	if code != "" {
		level = slog.LevelWarn
	}
	trace.Log(ctx, "card-render", "stage=%s outcome=%s error_code=%s duration_ms=%d", stage, outcome, code, elapsed.Milliseconds())
	logging.Emit(ctx, level, "card stage", logging.Event{
		Name: "card_render", Stage: stage, Outcome: outcome, ErrorCode: code, Duration: elapsed,
	}, fields...)
}
