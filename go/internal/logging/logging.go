// Package logging is the process-wide structured log.
//
// One log/slog stream (JSON by default) carries every record, and every record
// emitted with a business context gets trace_id; inbound and detached work can
// add request_id and operation_id. Correlation is not a log-access credential.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"xpost/internal/trace"
)

// Environment keys. LOG_LEVEL is one of debug|info|warn|error (default info);
// LOG_FORMAT is json|text (default json).
const (
	LevelEnv  = "LOG_LEVEL"
	FormatEnv = "LOG_FORMAT"
)

var (
	setMu         sync.RWMutex
	logger        = slog.New(handler{base: slog.NewJSONHandler(countedSink{os.Stdout}, nil)})
	writeFailures atomic.Int64
)

// New builds a logger writing to w, honouring LOG_LEVEL and LOG_FORMAT.
func New(w io.Writer) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	options := &slog.HandlerOptions{Level: levelFromEnv()}
	sink := countedSink{w}
	var base slog.Handler = slog.NewJSONHandler(sink, options)
	if strings.EqualFold(strings.TrimSpace(os.Getenv(FormatEnv)), "text") {
		base = slog.NewTextHandler(sink, options)
	}
	return slog.New(handler{base: base})
}

// Init builds the process logger on w, installs it as the slog default, and
// routes recorded trace events into it. Call it once from main: every package
// logs through this logger, and the trace bridge makes existing trace.Log call
// sites visible on stdout without touching their call sites.
func Init(w io.Writer) *slog.Logger {
	l := New(w)
	SetDefault(l)
	slog.SetDefault(l)
	trace.SetSink(mirror)
	return l
}

// Default returns the process logger.
func Default() *slog.Logger {
	setMu.RLock()
	defer setMu.RUnlock()
	return logger
}

// SetDefault replaces the process logger. Tests use it to capture output; the
// process entry point installs the logger through Init.
func SetDefault(l *slog.Logger) {
	if l == nil {
		return
	}
	setMu.Lock()
	logger = l
	setMu.Unlock()
}

// Enabled reports whether the process logger would emit a record at level. Hot
// paths use it to skip building fields that would be discarded.
func Enabled(ctx context.Context, level slog.Level) bool { return Default().Enabled(ctx, level) }

// Debug logs at debug level, stamped with the trace id carried by ctx.
func Debug(ctx context.Context, msg string, args ...any) {
	Default().Log(ctx, slog.LevelDebug, msg, args...)
}

// Info logs at info level, stamped with the trace id carried by ctx.
func Info(ctx context.Context, msg string, args ...any) {
	Default().Log(ctx, slog.LevelInfo, msg, args...)
}

// Warn logs at warn level, stamped with the trace id carried by ctx.
func Warn(ctx context.Context, msg string, args ...any) {
	Default().Log(ctx, slog.LevelWarn, msg, args...)
}

// Error logs at error level, stamped with the trace id carried by ctx.
func Error(ctx context.Context, msg string, args ...any) {
	Default().Log(ctx, slog.LevelError, msg, args...)
}

func levelFromEnv() slog.Leveler {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(LevelEnv))) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// handler adds the trace id from the context and scrubs credentials before the
// record reaches the base handler.
type handler struct {
	base slog.Handler
}

func (h handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.base.Enabled(ctx, level)
}

func (h handler) Handle(ctx context.Context, record slog.Record) error {
	return h.handle(ctx, record, nil)
}

func (h handler) handle(ctx context.Context, record slog.Record, event *Event) error {
	traceID, requestID := trace.ID(ctx), RequestID(ctx)
	clean := redactor{keys: secrets.list(), correlated: traceID != "" || requestID != ""}
	message := record.Message
	if event == nil {
		message = scrub(message, clean.keys, false)
	}
	out := slog.NewRecord(record.Time, record.Level, message, record.PC)
	if event != nil {
		event.addTo(&out)
	}
	record.Attrs(func(attr slog.Attr) bool {
		out.AddAttrs(clean.attr(attr))
		return true
	})
	if traceID != "" {
		out.AddAttrs(slog.String("trace_id", traceID))
	}
	if requestID != "" {
		out.AddAttrs(slog.String("request_id", requestID))
	}
	if id, _ := ctx.Value(operationIDKey{}).(string); id != "" {
		out.AddAttrs(slog.String("operation_id", id))
	}
	if parent, _ := ctx.Value(parentTraceIDKey{}).(string); parent != "" {
		out.AddAttrs(slog.String("parent_trace_id", parent))
	}
	if event == nil {
		addBotFields(ctx, &out, record)
	}
	return h.base.Handle(ctx, out)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := redactor{keys: secrets.list(), correlated: true}
	cleaned := make([]slog.Attr, 0, len(attrs))
	for _, attr := range attrs {
		if safe := clean.attr(attr); !safe.Equal(slog.Attr{}) {
			cleaned = append(cleaned, safe)
		}
	}
	return handler{base: h.base.WithAttrs(cleaned)}
}

func (h handler) WithGroup(name string) slog.Handler {
	return handler{base: h.base.WithGroup(name)}
}

// WriteFailures counts records the process could not fully write. It cannot
// see a platform discarding a record after a successful Write.
func WriteFailures() int64 { return writeFailures.Load() }

type countedSink struct{ io.Writer }

func (w countedSink) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		writeFailures.Add(1)
	}
	return n, err
}
