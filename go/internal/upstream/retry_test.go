package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A 5xx is transient: one retry should recover instead of failing the post.
func TestFetchesThroughTransient500(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":{"id":"1","text":"ok","author":{"screen_name":"a"}}}`))
	}))
	defer server.Close()
	client := New(Config{
		FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
		Timeout: 2 * time.Second, HTTPClient: server.Client(),
	})
	raw, err := client.FetchStatus(context.Background(), "1")
	if err != nil {
		t.Fatalf("transient 500 not retried: %v", err)
	}
	if raw == nil || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

// A 404 is a definitive answer and must not be retried.
func TestNotFoundIsNotRetried(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	client := New(Config{
		FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
		Timeout: 2 * time.Second, HTTPClient: server.Client(),
	})
	if _, err := client.FetchStatus(context.Background(), "1"); err == nil {
		t.Fatal("expected not found")
	}
	if got := atomic.LoadInt32(&calls); got > 2 {
		t.Fatalf("404 retried %d times", got)
	}
}
