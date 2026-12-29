package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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

// At debug level trace observations carry the stage and IDs but not detail.
func TestTraceEventsMirrorToLog(t *testing.T) {
	previous := slog.Default()
	buffer := capture(t, "json")
	t.Cleanup(func() { trace.SetSink(nil); slog.SetDefault(previous) })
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
	for i, stage := range []string{"resolve", "translate"} {
		record := decode(t, lines[i])
		if record["event"] != "trace_event" || record["stage"] != stage || record["detail_omitted"] != true || record["trace_id"] != id {
			t.Fatalf("trace record = %#v", record)
		}
	}
	if strings.Contains(buffer.String(), "TEXT THAT MUST NOT LEAK") || strings.Contains(buffer.String(), "id=42") {
		t.Fatalf("raw trace detail leaked: %s", buffer.String())
	}
	// Private detail is available only to the in-process Snapshot caller.
	events, ok := store.Snapshot(id)
	if !ok || len(events) != 2 || !strings.Contains(events[1].Detail, "TEXT THAT MUST NOT LEAK") {
		t.Fatalf("store lost the detail: %#v", events)
	}
}

func TestTraceMirrorDoesNotWriteAtInfo(t *testing.T) {
	t.Setenv(logging.LevelEnv, "info")
	previous := logging.Default()
	var logs bytes.Buffer
	logging.Init(&logs)
	t.Cleanup(func() { trace.SetSink(nil); logging.SetDefault(previous); slog.SetDefault(previous) })
	store := trace.NewStore(1, 3)
	id := store.Start()
	trace.Log(store.ToContext(t.Context(), id), "resolve", "ordinary local detail")
	if logs.Len() != 0 {
		t.Fatalf("ordinary trace emitted at info: %s", &logs)
	}
	if events, _ := store.Snapshot(id); len(events) != 1 || events[0].Detail != "ordinary local detail" {
		t.Fatalf("lost local diagnostics: %#v", events)
	}
}

func TestStructuredEventKeepsIDsAndRejectsPrivateAttributes(t *testing.T) {
	logs := capture(t, "json")
	const short = "JZ"
	logging.AddSecret(short)
	ctx := logging.WithOperationID(logging.WithRequestID(trace.WithID(t.Context(), "TRACE123"), "req-1"), "task-1")
	logging.Emit(ctx, slog.LevelWarn, "parse observation", logging.Event{
		Name: "parse", Stage: "dependency", Outcome: "failed", ErrorCode: "DEPENDENCY_FAILED",
	}, slog.String("trace_id", "caller-trace"), slog.String("request_id", "caller-request"),
		slog.String("event", "caller-event"), slog.String("stage", "caller-stage"), slog.String("outcome", "caller-outcome"),
		slog.String("api_key", short), slog.Group("diagnostic", slog.String("comment", "PRIVATE BODY"),
			slog.Any("err", errors.New("private error echo key="+short)), slog.String("reason", "upstream")),
		slog.Any("response", map[string]string{"private": "STRUCT BODY"}))
	record := decode(t, logs.String())
	for _, value := range []string{short, "PRIVATE BODY", "private error echo", "STRUCT BODY", "caller-trace", "caller-request", "caller-event", "caller-stage", "caller-outcome"} {
		if strings.Contains(logs.String(), value) {
			t.Fatalf("private diagnostic data leaked: %s", logs.String())
		}
	}
	for key, want := range map[string]any{"event": "parse", "stage": "dependency", "outcome": "failed", "error_code": "DEPENDENCY_FAILED", "duration_ms": float64(0),
		"trace_id": "TRACE123", "request_id": "req-1", "operation_id": "task-1"} {
		if record[key] != want {
			t.Fatalf("%s = %v, want %v", key, record[key], want)
		}
	}
	group := record["diagnostic"].(map[string]any)
	if group["err"] != "failed" || group["reason"] != "upstream" {
		t.Fatalf("safe diagnostic lost: %v", group)
	}
}

func TestShortCredentialMasksContextButKeepsOrdinaryText(t *testing.T) {
	logs := capture(t, "json")
	const short = "Q7"
	logging.AddSecret(short)
	logging.Warn(t.Context(), "key check finished", "err", errors.New("request failed: key="+short), "kind", short)
	const fakeBearer = "synthetic-" + "bearer-probe"
	logging.Warn(t.Context(), "mixed scheme", "err", errors.New("authorization: BEarER "+fakeBearer))
	if strings.Contains(logs.String(), short) || strings.Contains(logs.String(), fakeBearer) || !strings.Contains(logs.String(), "request failed") || !strings.Contains(logs.String(), "key check finished") {
		t.Fatalf("unsafe or unreadable diagnostics: %s", logs.String())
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
