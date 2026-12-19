// Package logging is the process-wide structured log.
//
// One log/slog stream (JSON by default) carries every record, and every record
// emitted with a context that holds a parse id gets trace_id, so a log line can
// be matched to the `#<id>` printed under the Telegram message's `via:` line.
// A thin handler also scrubs credentials: transport errors from the Telegram API
// embed the bot token in the request URL, which is exactly what would otherwise
// reach stdout.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"

	"xpost/internal/trace"
)

// Environment keys. LOG_LEVEL is one of debug|info|warn|error (default info);
// LOG_FORMAT is json|text (default json).
const (
	LevelEnv  = "LOG_LEVEL"
	FormatEnv = "LOG_FORMAT"
)

const redacted = "[REDACTED]"

var (
	// botTokenPattern matches a Telegram bot token embedded in an API URL:
	// https://api.telegram.org/bot<id>:<secret>/sendMessage. The trailing slash
	// is left in place so the path still reads normally after redaction.
	botTokenPattern = regexp.MustCompile(`/bot[^/\s"']+`)
	// bearerPattern matches an Authorization header value.
	bearerPattern = regexp.MustCompile(`(?i)\bbearer\s+[^\s"',]+`)

	setMu  sync.RWMutex
	logger = slog.New(newHandler(slog.NewJSONHandler(os.Stdout, nil)))

	secrets secretSet
)

// New builds a logger writing to w, honouring LOG_LEVEL and LOG_FORMAT.
func New(w io.Writer) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	options := &slog.HandlerOptions{Level: levelFromEnv()}
	var base slog.Handler = slog.NewJSONHandler(w, options)
	if strings.EqualFold(strings.TrimSpace(os.Getenv(FormatEnv)), "text") {
		base = slog.NewTextHandler(w, options)
	}
	return slog.New(newHandler(base))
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

// FromContext returns the process logger. The parse id is read from the context
// of the logging call itself, so emit records with logger.Log(ctx, …) or the
// package helpers below to have trace_id stamped; the returned logger carries
// no context of its own.
func FromContext(context.Context) *slog.Logger { return Default() }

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

// mirror writes one recorded trace event to the process log. Events recorded
// with trace.LogPrivate keep their detail in the in-memory store only: that
// detail may be post text, which must not reach stdout.
func mirror(ctx context.Context, stage, detail string, private bool) {
	if private {
		Info(ctx, "trace event", "stage", stage, "detail_omitted", true)
		return
	}
	Info(ctx, "trace event", "stage", stage, "detail", detail)
}

// AddSecret registers a credential that must never appear in log output. Values
// shorter than six bytes are ignored: scrubbing them everywhere would mangle
// ordinary messages without protecting anything.
func AddSecret(value string) {
	value = strings.TrimSpace(value)
	if len(value) < 6 {
		return
	}
	secrets.add(value)
}

// scrub removes registered secrets and credential-shaped fragments. The common
// case is cheap: one Contains per registered secret, then two byte tests before
// any regexp runs.
func scrub(value string) string {
	if value == "" {
		return value
	}
	for _, secret := range secrets.list() {
		if strings.Contains(value, secret) {
			value = strings.ReplaceAll(value, secret, redacted)
		}
	}
	if strings.Contains(value, "/bot") {
		value = botTokenPattern.ReplaceAllString(value, "/bot"+redacted)
	}
	if strings.Contains(value, "earer") {
		value = bearerPattern.ReplaceAllString(value, "Bearer "+redacted)
	}
	return value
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

func newHandler(base slog.Handler) handler { return handler{base: base} }

func (h handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.base.Enabled(ctx, level)
}

func (h handler) Handle(ctx context.Context, record slog.Record) error {
	message := scrub(record.Message)
	tainted := message != record.Message
	if !tainted {
		record.Attrs(func(attr slog.Attr) bool {
			if scrubAttr(attr).Equal(attr) && !isNil(attr) {
				return true
			}
			tainted = true
			return false
		})
	}
	if tainted {
		// Rebuild instead of mutating shared attrs: the record may still be
		// referenced by another handler.
		cleaned := slog.NewRecord(record.Time, record.Level, message, record.PC)
		record.Attrs(func(attr slog.Attr) bool {
			if !isNil(attr) {
				cleaned.AddAttrs(scrubAttr(attr))
			}
			return true
		})
		record = cleaned
	}
	if id := trace.ID(ctx); id != "" {
		record.AddAttrs(slog.String("trace_id", id))
	}
	return h.base.Handle(ctx, record)
}

// WithAttrs keeps the base handler's attributes, scrubbed, and drops the ones
// whose value is nil.
func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cleaned := make([]slog.Attr, 0, len(attrs))
	for _, attr := range attrs {
		if !isNil(attr) {
			cleaned = append(cleaned, scrubAttr(attr))
		}
	}
	return handler{base: h.base.WithAttrs(cleaned)}
}

func (h handler) WithGroup(name string) slog.Handler {
	return handler{base: h.base.WithGroup(name)}
}

// isNil reports a nil attribute value. Optional fields such as `err` are passed
// as nil on the success path; printing `"err":null` on every success is noise.
func isNil(attr slog.Attr) bool {
	return attr.Value.Kind() == slog.KindAny && attr.Value.Any() == nil
}

// scrubAttr drops nothing itself: callers decide about nil values.
func scrubAttr(attr slog.Attr) slog.Attr {
	value := scrubValue(attr.Value)
	if value.Equal(attr.Value) {
		return attr
	}
	return slog.Attr{Key: attr.Key, Value: value}
}


func scrubValue(value slog.Value) slog.Value {
	switch value.Kind() {
	case slog.KindString:
		text := value.String()
		if cleaned := scrub(text); cleaned != text {
			return slog.StringValue(cleaned)
		}
		return value
	case slog.KindGroup:
		attrs := value.Group()
		cleaned := make([]slog.Attr, len(attrs))
		tainted := false
		for i, attr := range attrs {
			cleaned[i] = scrubAttr(attr)
			if !cleaned[i].Equal(attr) {
				tainted = true
			}
		}
		if !tainted {
			return value
		}
		return slog.GroupValue(cleaned...)
	case slog.KindLogValuer:
		return scrubValue(value.Resolve())
	case slog.KindAny:
		// An error marshals to {} in JSON, and its text is what an operator
		// needs — it is also where a credential-bearing URL shows up.
		if err, ok := value.Any().(error); ok {
			return slog.StringValue(scrub(err.Error()))
		}
		return value
	default:
		return value
	}
}

// secretSet holds registered credentials. Values are published as a fresh slice
// on every add, so readers may keep the slice after releasing the lock.
type secretSet struct {
	mu     sync.RWMutex
	values []string
}

func (s *secretSet) add(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.values {
		if existing == value {
			return
		}
	}
	next := make([]string, len(s.values)+1)
	copy(next, s.values)
	next[len(s.values)] = value
	s.values = next
}

func (s *secretSet) list() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.values
}
