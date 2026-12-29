package logging

import (
	"context"
	"log/slog"
	"time"

	"xpost/internal/trace"
)

type requestIDKey struct{}
type operationIDKey struct{}
type parentTraceIDKey struct{}

// WithParentTraceID carries only a server-verified short-lived continuation.
func WithParentTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, parentTraceIDKey{}, id)
}

// WithRequestID carries a server-issued ID for one inbound request.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the server-issued inbound ID, if present.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// WithOperationID identifies detached or nested work without inventing an
// inbound request or replacing its business trace.
func WithOperationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, operationIDKey{}, id)
}

// Event is the structured contract for new diagnostics. Use fixed names,
// stages, outcomes and error codes; never put input or error text in them.
// A duration of zero is valid (including for an immediate rejection).
// trace_id, request_id and operation_id are supplied by the context handler.
type Event struct {
	Name      string
	Stage     string
	Outcome   string
	ErrorCode string
	Duration  time.Duration
}

func (e Event) addTo(r *slog.Record) {
	r.AddAttrs(slog.String("event", e.Name), slog.String("stage", e.Stage))
	if e.Outcome != "" {
		r.AddAttrs(slog.String("outcome", e.Outcome))
	}
	if e.ErrorCode != "" {
		r.AddAttrs(slog.String("error_code", e.ErrorCode))
	}
	r.AddAttrs(slog.Int64("duration_ms", e.Duration.Milliseconds()))
}

func eventField(key string) bool {
	switch key {
	case "event", "stage", "outcome", "error_code", "duration_ms":
		return true
	}
	return false
}

// Emit records a safe event through the same slog stream as legacy logging.
func Emit(ctx context.Context, level slog.Level, message string, event Event, attrs ...slog.Attr) {
	l := Default()
	if !l.Enabled(ctx, level) {
		return
	}
	record := slog.NewRecord(time.Now(), level, message, 0)
	for _, attr := range attrs {
		if !eventField(attr.Key) {
			record.AddAttrs(attr)
		}
	}
	h := l.Handler()
	if internal, ok := h.(handler); ok {
		_ = internal.handle(ctx, record, &event)
		return
	}
	event.addTo(&record)
	_ = h.Handle(ctx, record)
}

// Legacy trace details are formatted for the bounded local ring, not for
// stdout. The bridge emits only the fixed stage at debug, never raw detail,
// even when an existing caller used Log instead of LogPrivate.
func mirror(ctx context.Context, stage, _ string, _ bool) {
	if !Enabled(ctx, slog.LevelDebug) {
		return
	}
	switch stage {
	case "article", "background-full", "base", "callback", "chosen", "dedup", "full", "fy", "inline", "inline-error", "language",
		"lookup", "parse", "photo", "progress", "reassert", "recovery", "refresh", "resolve", "rich", "send", "translate", "update",
		"upstream-article", "upstream-fallback", "upstream-hedge", "upstream-request", "upstream-status", "web-parse":
	default:
		stage = "other"
	}
	Emit(ctx, slog.LevelDebug, "trace event", Event{Name: "trace_event", Stage: stage, Outcome: "observed"},
		slog.Bool("detail_omitted", true), slog.String("trace_retention", trace.Retention(ctx)))
}

// Telegram already supplies stable attempt metadata and emits its own start
// and finish. Add fields on that record rather than emitting a second copy.
func addBotFields(ctx context.Context, r *slog.Record, original slog.Record) {
	start := original.Message == "telegram api start"
	if !start && original.Message != "telegram api finish" {
		return
	}
	stage := "bot_finish"
	if start {
		stage = "bot_start"
	}
	r.AddAttrs(slog.String("event", "telegram_api"), slog.String("stage", stage), slog.String("trace_retention", trace.Retention(ctx)))
	var call uint64
	var code string
	original.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "call":
			if attr.Value.Kind() == slog.KindUint64 {
				call = attr.Value.Uint64()
			}
		case "outcome":
			switch attr.Value.String() {
			case "api_error", "canceled", "http_error", "invalid_response", "rate_limited", "timeout", "transport_error":
				code = attr.Value.String()
			}
		}
		return true
	})
	r.AddAttrs(slog.Uint64("call_id", call))
	if code != "" {
		r.AddAttrs(slog.String("error_code", code))
	}
}
