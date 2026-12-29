package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/trace"
)

func traceTestContext(maxEvents int) (*trace.Store, string, context.Context) {
	store := trace.NewStore(10, maxEvents)
	id := store.Start()
	return store, id, store.ToContext(context.Background(), id)
}

func traceDetails(t *testing.T, store *trace.Store, id string) string {
	t.Helper()
	events, ok := store.Snapshot(id)
	if !ok {
		t.Fatalf("trace %q missing", id)
	}
	lines := make([]string, 0, len(events))
	for _, event := range events {
		lines = append(lines, event.Stage+": "+event.Detail)
	}
	return strings.Join(lines, "\n")
}

func TestFetchStatusTraceIsSanitizedAndRecordsAttempts(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"id":"42","text":"PRIVATE POST BODY","author":{"screen_name":"fx"}}}`)
	}))
	defer server.Close()

	base := server.URL + "/secret-path?api_key=super-secret-key"
	client := New(Config{
		FXBase: base, VXBase: server.URL, FXFallback: server.URL,
		Timeout: time.Second, VXFallback: time.Hour, Budget: 3 * time.Second,
		HTTPClient: server.Client(),
	})
	store, id, ctx := traceTestContext(32)
	if _, err := client.FetchStatus(ctx, "42"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	details := traceDetails(t, store, id)
	for _, want := range []string{
		"upstream-request: ",
		"mirror=fx endpoint=status attempts=2 status=200 outcome=ok",
		"phase=finish mirror=fx endpoint=status route=fx-status attempt=1 retry=1 status=500 outcome=server_error",
		"phase=finish mirror=fx endpoint=status route=fx-status attempt=2 retry=2 status=200 outcome=ok",
		"outcome=winner mirror=fx result=hit",
		"upstream-status: ",
		"op=status outcome=hit mirror=fx attempts=2",
		"duration_ms=",
	} {
		if !strings.Contains(details, want) {
			t.Fatalf("trace missing %q:\n%s", want, details)
		}
	}
	for _, secret := range []string{
		server.URL, "secret-path", "super-secret-key", "api_key", "http://",
		"?", "/2/status", "PRIVATE POST BODY",
	} {
		if strings.Contains(details, secret) {
			t.Fatalf("trace leaked %q:\n%s", secret, details)
		}
	}
}

func TestFetchStatusTraceRecordsHedge(t *testing.T) {
	primaryStarted := make(chan struct{}, 1)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case primaryStarted <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer primary.Close()
	vx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-primaryStarted
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, vxSuccess("from vx"))
	}))
	defer vx.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, fxSuccess("unused"))
	}))
	defer fallback.Close()

	client := New(Config{
		FXBase: primary.URL, VXBase: vx.URL, FXFallback: fallback.URL,
		Timeout: time.Second, VXFallback: 30 * time.Millisecond, Budget: 2 * time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	store, id, ctx := traceTestContext(64)
	raw, err := client.FetchStatus(ctx, "42")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got := asText(raw["text"]); got != "from vx" {
		t.Fatalf("text = %q", got)
	}
	details := traceDetails(t, store, id)
	for _, want := range []string{
		"upstream-hedge: mirror=vx reason=slow_primary",
		"mirror=vx endpoint=status attempts=1 status=200 outcome=ok",
		"upstream-status: op=status outcome=hit mirror=vx attempts=2 hedged=true fallback=false",
	} {
		if !strings.Contains(details, want) {
			t.Fatalf("trace missing %q:\n%s", want, details)
		}
	}
}

func TestFetchStatusTraceRecordsFallback(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer primary.Close()
	vxStarted := make(chan struct{})
	vx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(vxStarted)
		<-r.Context().Done()
	}))
	defer vx.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-vxStarted
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, fxSuccess("from fallback"))
	}))
	defer fallback.Close()

	client := New(Config{
		FXBase: primary.URL, VXBase: vx.URL, FXFallback: fallback.URL,
		Timeout: time.Second, VXFallback: 5 * time.Second, Budget: 2 * time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	store, id, ctx := traceTestContext(64)
	if _, err := client.FetchStatus(ctx, "42"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	details := traceDetails(t, store, id)
	for _, want := range []string{
		"upstream-fallback: mirror=fx-fallback reason=primary_error",
		"upstream-hedge: mirror=vx reason=primary_error",
		"upstream-status: op=status outcome=hit mirror=fx-fallback attempts=3 hedged=true fallback=true",
		"mirror=fx-fallback endpoint=status attempts=1 status=200 outcome=ok",
	} {
		if !strings.Contains(details, want) {
			t.Fatalf("trace missing %q:\n%s", want, details)
		}
	}
}

func TestResolveArticleIDTraceOmitsQueryAndBody(t *testing.T) {
	const articleID = "2129742444761862144"
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/2/search":
			w.WriteHeader(http.StatusBadRequest)
		case r.URL.Path == "/2/status/33333":
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":{"id":"33333","text":"PRIVATE ARTICLE POST","article":{"id":%q}}}`, articleID)
		default:
			http.NotFound(w, r)
		}
	}))
	defer statusServer.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<a href="https://x.com/bob/status/33333">post</a>`)
	}))
	defer mirror.Close()

	client := New(Config{
		FXBase: statusServer.URL, FXFallback: statusServer.URL, VXBase: statusServer.URL,
		ArticleMirror: mirror.URL + "/", Timeout: time.Second,
		HTTPClient: statusServer.Client(),
	})
	store, id, ctx := traceTestContext(64)
	resolved, err := client.ResolveArticleID(ctx, articleID)
	if err != nil || resolved != "33333" {
		t.Fatalf("resolve = %q, %v", resolved, err)
	}
	details := traceDetails(t, store, id)
	for _, want := range []string{
		"mirror=article endpoint=article-search attempts=1 status=200 outcome=ok",
		"upstream-article: op=article outcome=hit",
		"outcome=verified source=article candidate=1",
		"parent_operation_id=",
	} {
		if !strings.Contains(details, want) {
			t.Fatalf("trace missing %q:\n%s", want, details)
		}
	}
	for _, secret := range []string{
		articleID, "?q=", "PRIVATE ARTICLE POST", statusServer.URL, mirror.URL,
	} {
		if strings.Contains(details, secret) {
			t.Fatalf("trace leaked %q:\n%s", secret, details)
		}
	}
}
