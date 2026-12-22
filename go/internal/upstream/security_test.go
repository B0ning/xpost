package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMirrorRedirectPolicyRejectsCrossHost(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"id":"1","text":"stolen from other host"}}`)
	}))
	defer other.Close()
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/2/status/1", http.StatusFound)
	}))
	defer primary.Close()

	client := New(Config{
		FXBase: primary.URL, VXBase: primary.URL, FXFallback: primary.URL,
		Timeout: time.Second, VXFallback: 20 * time.Millisecond, Budget: time.Second,
		HTTPClient: primary.Client(),
	})
	if _, err := client.FetchStatus(context.Background(), "1"); err == nil {
		t.Fatal("cross-host redirect was followed")
	}
}

func TestMirrorRejectsOversizedAndNonJSONResponses(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/2/status/oversized":
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, strings.Repeat(" ", maxMirrorJSONBytes+1))
		case "/2/status/html":
			w.Header().Set("content-type", "text/html")
			_, _ = io.WriteString(w, "<html>not json</html>")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(Config{
		FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
		Timeout: 2 * time.Second, Budget: 3 * time.Second, HTTPClient: server.Client(),
	})
	if _, err := client.FetchStatus(context.Background(), "oversized"); err == nil {
		t.Fatal("oversized mirror response was accepted")
	}
	if _, err := client.FetchStatus(context.Background(), "html"); err == nil {
		t.Fatal("non-JSON mirror response was accepted")
	}
	if calls.Load() == 0 {
		t.Fatal("test server was never called")
	}
}
