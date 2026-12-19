package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

// capture installs a logger writing JSON (or text) into a buffer at debug level.
func capture(t *testing.T, format string) *bytes.Buffer {
	t.Helper()
	t.Setenv(logging.LevelEnv, "debug")
	t.Setenv(logging.FormatEnv, format)
	buffer := &bytes.Buffer{}
	logging.SetDefault(logging.New(buffer))
	t.Cleanup(func() { logging.SetDefault(logging.New(io.Discard)) })
	return buffer
}

func decode(t *testing.T, line string) map[string]any {
	t.Helper()
	var record map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &record); err != nil {
		t.Fatalf("log line is not JSON: %v (%q)", err, line)
	}
	return record
}

// The id printed under the Telegram via line is what a report quotes; every log
// record for that parse must carry the same value.
func TestTraceIDMatchesContext(t *testing.T) {
	buffer := capture(t, "json")
	store := trace.NewStore(4, 8)
	id := store.Start()
	ctx := store.ToContext(context.Background(), id)

	logging.Info(ctx, "deliver", "kind", "status", "id", "42")

	record := decode(t, buffer.String())
	if record["trace_id"] != id || record["trace_id"] != trace.ID(ctx) {
		t.Fatalf("trace_id = %v, want %q", record["trace_id"], id)
	}
	if record["msg"] != "deliver" || record["kind"] != "status" {
		t.Fatalf("record = %#v", record)
	}
}

func TestNoTraceIDWithoutContext(t *testing.T) {
	buffer := capture(t, "json")
	logging.Info(context.Background(), "http request", "status", 200)
	record := decode(t, buffer.String())
	if _, ok := record["trace_id"]; ok {
		t.Fatalf("trace_id printed without a trace: %#v", record)
	}
}

// A transport error from the Telegram API embeds the bot token in the URL; the
// token is registered and the URL shape is scrubbed independently.
func TestBotTokenNeverLogged(t *testing.T) {
	buffer := capture(t, "json")
	const token = "123456789:AAFakeTokenForTests"
	logging.AddSecret(token)
	err := errors.New(`Post "https://api.telegram.org/bot` + token + `/sendMessage": dial tcp: connection refused`)
	logging.Error(context.Background(), "telegram api request failed", "method", "sendMessage", "err", err)

	out := buffer.String()
	if strings.Contains(out, token) {
		t.Fatalf("token leaked: %s", out)
	}
	if !strings.Contains(out, "sendMessage") || !strings.Contains(out, "connection refused") {
		t.Fatalf("redaction lost the diagnosis: %s", out)
	}
}

func TestBearerTokenNeverLogged(t *testing.T) {
	buffer := capture(t, "json")
	logging.Error(context.Background(), "translate failed", "err", errors.New("401 Authorization: Bearer sk-live-abcdef"))
	if strings.Contains(buffer.String(), "sk-live-abcdef") {
		t.Fatalf("bearer token leaked: %s", buffer.String())
	}
}

// Trace events recorded for the in-memory store are mirrored to stdout, with the
// trace id stamped, and a private detail stays out of the log stream.
func TestTraceEventsMirrorToLog(t *testing.T) {
	buffer := capture(t, "json")
	t.Cleanup(func() { trace.SetSink(nil) })
	logging.Init(buffer)

	store := trace.NewStore(4, 8)
	id := store.Start()
	ctx := store.ToContext(context.Background(), id)
	trace.Log(ctx, "resolve", "id=%s", "42")
	trace.LogPrivate(ctx, "translate", "rejected output=%q", "TEXT THAT MUST NOT LEAK")

	lines := strings.Split(strings.TrimSpace(buffer.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d: %q", len(lines), buffer.String())
	}
	first := decode(t, lines[0])
	if first["stage"] != "resolve" || first["detail"] != "id=42" || first["trace_id"] != id {
		t.Fatalf("first record = %#v", first)
	}
	second := decode(t, lines[1])
	if second["stage"] != "translate" || second["detail_omitted"] != true {
		t.Fatalf("second record = %#v", second)
	}
	if strings.Contains(buffer.String(), "TEXT THAT MUST NOT LEAK") {
		t.Fatalf("private detail leaked: %s", buffer.String())
	}
	// The store keeps the full detail for /api/trace/{id}.
	events, ok := store.Snapshot(id)
	if !ok || len(events) != 2 || !strings.Contains(events[1].Detail, "TEXT THAT MUST NOT LEAK") {
		t.Fatalf("store lost the detail: %#v", events)
	}
}

func TestLogFormatAndLevelFromEnv(t *testing.T) {
	t.Setenv(logging.LevelEnv, "warn")
	t.Setenv(logging.FormatEnv, "text")
	buffer := &bytes.Buffer{}
	logging.SetDefault(logging.New(buffer))
	t.Cleanup(func() { logging.SetDefault(logging.New(io.Discard)) })

	logging.Info(context.Background(), "dropped at warn")
	if buffer.Len() != 0 {
		t.Fatalf("info emitted at warn level: %q", buffer.String())
	}
	logging.Warn(context.Background(), "kept", "n", 1)
	if !strings.Contains(buffer.String(), "msg=kept") || strings.HasPrefix(strings.TrimSpace(buffer.String()), "{") {
		t.Fatalf("text format not applied: %q", buffer.String())
	}
}

// Optional fields are passed as nil on the success path; they must not turn into
// "err":null on every record.
func TestNilAttributeOmitted(t *testing.T) {
	buffer := capture(t, "json")
	logging.Info(context.Background(), "base parsed", "id", "1", "err", nil)
	record := decode(t, buffer.String())
	if _, ok := record["err"]; ok {
		t.Fatalf("nil err printed: %#v", record)
	}
	if record["id"] != "1" {
		t.Fatalf("record = %#v", record)
	}
}
