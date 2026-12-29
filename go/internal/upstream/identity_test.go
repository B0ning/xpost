package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"xpost/internal/metrics"
	"xpost/internal/model"
)

func TestMirrorStatusIdentityAndShape(t *testing.T) {
	for _, tc := range []struct {
		name, fx, vxFirst, vxSecond, backup, want string
		tombstone, fail                           bool
	}{
		{name: "wrong fx and wrong vx then correct vx", fx: `{"status":{"id":"43","text":"other"}}`,
			vxFirst: `{"tweetID":"43","text":"other"}`, vxSecond: vxSuccess("verified vx"), want: "verified vx"},
		{name: "id-only payloads do not outrun fallback", fx: `{"status":{"id":"42"}}`,
			vxFirst: `{"tweetID":"42"}`, vxSecond: `null`, backup: fxSuccess("verified backup"), want: "verified backup"},
		{name: "incorrect identity everywhere", fx: `{"tweet":{"id":"43","text":"wrong"}}`,
			vxFirst: `{"tweetID":"43","text":"wrong"}`, backup: `{"status":{"id":"44","text":"wrong"}}`, fail: true},
		{name: "unwrapped empty object does not mean not found", fx: `{"status":{}}`, fail: true},
		{name: "fx tombstone", fx: `{"status":{"id":"42","type":"tombstone"}}`, tombstone: true},
		{name: "vx tombstone", fx: `{"status":{"id":"43","type":"tombstone"}}`, vxFirst: `{"tweetID":"42","reason":"protected"}`, tombstone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data := map[string]string{"/fx/2/status/42": tc.fx, "/vx/i/status/42": tc.vxFirst,
					"/vx/2/status/42": tc.vxSecond, "/backup/2/status/42": tc.backup}[r.URL.Path]
				if data == "" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, data)
			}))
			defer server.Close()
			client := New(Config{FXBase: server.URL + "/fx", VXBase: server.URL + "/vx", FXFallback: server.URL + "/backup",
				HTTPClient: server.Client(), VXFallback: time.Hour})
			result, err := client.FetchStatus(t.Context(), "42")
			if tc.fail {
				if !errors.Is(err, ErrFetch) || result != nil {
					t.Fatalf("err=%v result=%v, expected fetch failure", err, result)
				}
				return
			}
			if err != nil || asText(result["id"]) != "42" || model.IsTombstone(result) != tc.tombstone || asText(result["text"]) != tc.want {
				t.Fatalf("accepted status=%v err=%v", result, err)
			}
		})
	}
}

func TestStatusCancellationDoesNotCountMirrorLoserAsFailure(t *testing.T) {
	started := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/vx/") {
			<-started
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, vxSuccess("winner"))
			return
		}
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	cfg := Config{FXBase: server.URL, VXBase: server.URL + "/vx", FXFallback: server.URL,
		HTTPClient: server.Client(), VXFallback: time.Hour}
	before := metrics.UpstreamFailureCount(metrics.UpstreamStatus, metrics.ReasonCanceled)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := New(cfg).FetchStatus(ctx, "42"); done <- err }()
	select {
	case <-started:
		cancel()
	case <-time.After(time.Second):
		cancel()
		t.Fatal("no attempted fetch before cancellation")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("client cancellation = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled request did not return")
	}
	cfg.VXFallback = 10 * time.Millisecond
	store, id, traced := traceTestContext(64)
	if _, err := New(cfg).FetchStatus(traced, "42"); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(time.Second)
	for !strings.Contains(traceDetails(t, store, id), "outcome=race_lost") {
		if time.Now().After(end) {
			t.Fatalf("losing attempt not attributed:\n%s", traceDetails(t, store, id))
		}
		time.Sleep(time.Millisecond)
	}
	if got := metrics.UpstreamFailureCount(metrics.UpstreamStatus, metrics.ReasonCanceled); got != before+1 {
		t.Fatalf("cancellation count=%d, want only canceled client request", got-before)
	}
}
