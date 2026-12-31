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
	view := "full"
	for _, field := range fields {
		if field.Key == "view" && field.Value.Kind() == slog.KindString {
			view = field.Value.String()
		}
	}
	trace.Log(ctx, "card-render", "stage=%s outcome=%s error_code=%s duration_ms=%d view=%s",
		stage, outcome, code, elapsed.Milliseconds(), view)
	logging.Emit(ctx, level, "card stage", logging.Event{
		Name: "card_render", Stage: stage, Outcome: outcome, ErrorCode: code, Duration: elapsed,
	}, fields...)
}
