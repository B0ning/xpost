package telegram

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"xpost/internal/logging"
	"xpost/internal/service"
	"xpost/internal/trace"
)

// traceRef matches the id printed under the via line of a delivered message.
var traceRef = regexp.MustCompile(`<br/>#([0-9A-Z]{8})`)

// The id printed in the message must be a live trace, so a report quoting it can
// be matched to /api/trace/{id} and to the log lines of that parse.
func TestTraceIDUnderViaIsLive(t *testing.T) {
	store := trace.NewStore(10, 20)
	handler, fake := newTestHandler(t)
	handler.cfg.Traces = store
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{"message_id": "10", "text": "123456", "chat": map[string]any{"id": "42"}},
	}); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("no edits")
	}
	rich, _ := edits[len(edits)-1].payload["rich_message"].(map[string]any)
	html, _ := rich["html"].(string)
	match := traceRef.FindStringSubmatch(html)
	if match == nil {
		t.Fatalf("trace id missing from via line: %q", html)
	}
	if _, ok := store.Lookup(match[1]); !ok {
		t.Fatalf("printed id %q is not a recorded trace", match[1])
	}
}

// failingTransport makes a request fail before it leaves the process, the way a
// blocked network does; the resulting error carries the full API URL.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, io.ErrUnexpectedEOF
}

// A configured bot token must never reach the log stream, even when a transport
// error embeds the API URL.
func TestBotTokenNeverLogged(t *testing.T) {
	t.Setenv(logging.LevelEnv, "debug")
	buffer := &bytes.Buffer{}
	logging.SetDefault(logging.New(buffer))
	t.Cleanup(func() { logging.SetDefault(logging.New(io.Discard)) })

	const token = "123456789:AAFakeTokenForTests"
	handler := New(Config{Token: token, Client: &http.Client{Transport: failingTransport{}}}, service.New(service.Config{}))
	if err := handler.SendMessage(context.Background(), "42", "hello"); err == nil {
		t.Fatal("expected the request to fail")
	}

	out := buffer.String()
	if strings.Contains(out, token) {
		t.Fatalf("bot token leaked into the log: %s", out)
	}
	if !strings.Contains(out, "sendMessage") || !strings.Contains(out, "transport_error") {
		t.Fatalf("request failure not logged: %s", out)
	}
}
