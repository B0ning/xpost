package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestConfigFromEnvSeparatesStreamingVideoClient(t *testing.T) {
	cfg := ConfigFromEnv()
	if cfg.UpstreamClient == nil || cfg.UpstreamClient.Timeout != 15*time.Second {
		t.Fatalf("upstream client timeout = %v, want 15s", cfg.UpstreamClient)
	}
	if cfg.VideoClient == nil || cfg.VideoClient.Timeout != 0 {
		t.Fatalf("video client = %#v, want a streaming client with no total timeout", cfg.VideoClient)
	}
	if cfg.UpstreamClient == cfg.VideoClient {
		t.Fatal("video proxy must not share the 15s image client")
	}
	if cfg.VideoClient.Transport == nil {
		t.Fatal("video client has no transport")
	}
}

func TestVideoProxyStreamsBodyPastUpstreamTimeout(t *testing.T) {
	payload := bytes.Repeat([]byte("video-data-"), 256)
	const upstreamTimeout = 80 * time.Millisecond
	const bodyDelay = 260 * time.Millisecond
	upstreamServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "video/mp4")
		w.Header().Set("content-length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		timer := time.NewTimer(bodyDelay)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		_, _ = w.Write(payload)
	}))
	defer upstreamServer.Close()

	slowClient := *upstreamServer.Client()
	slowClient.Timeout = upstreamTimeout
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"127.0.0.1": {}},
		UpstreamClient: &slowClient,
	}))
	defer srv.Close()

	videoURL := upstreamServer.URL + "/slow.mp4"
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(srv.URL + "/api/video?u=" + url.QueryEscape(videoURL))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading streamed video: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, payload) ||
		resp.ContentLength != int64(len(payload)) {
		t.Fatalf("streamed video = %d, %d bytes (length %d), want 200 and %d bytes",
			resp.StatusCode, len(body), resp.ContentLength, len(payload))
	}
	if resp.Header.Get("content-type") != "video/mp4" {
		t.Fatalf("content-type = %q", resp.Header.Get("content-type"))
	}
}

func TestVideoProxyForwardsRange206(t *testing.T) {
	payload := []byte("0123456789")
	var mu sync.Mutex
	var sawRange string
	upstreamServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sawRange = r.Header.Get("Range")
		mu.Unlock()
		if r.Header.Get("Range") == "bytes=2-5" {
			w.Header().Set("content-type", "video/mp4")
			w.Header().Set("accept-ranges", "bytes")
			w.Header().Set("content-range", "bytes 2-5/10")
			w.Header().Set("content-length", "4")
			w.Header().Set("etag", `"v1"`)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[2:6])
			return
		}
		w.Header().Set("content-type", "video/mp4")
		w.Header().Set("content-length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer upstreamServer.Close()

	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"127.0.0.1": {}},
		UpstreamClient: upstreamServer.Client(),
	}))
	defer srv.Close()
	videoURL := upstreamServer.URL + "/clip.mp4"
	proxyURL := srv.URL + "/api/video?u=" + url.QueryEscape(videoURL)

	req, err := http.NewRequest(http.MethodGet, proxyURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=2-5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent || string(body) != "2345" {
		t.Fatalf("range response = %d %q, want 206 2345", resp.StatusCode, body)
	}
	if resp.Header.Get("content-range") != "bytes 2-5/10" ||
		resp.Header.Get("content-length") != "4" ||
		resp.Header.Get("accept-ranges") != "bytes" ||
		resp.Header.Get("etag") != `"v1"` {
		t.Fatalf("range headers = %v", resp.Header)
	}
	mu.Lock()
	gotRange := sawRange
	mu.Unlock()
	if gotRange != "bytes=2-5" {
		t.Fatalf("upstream Range = %q, want bytes=2-5", gotRange)
	}

	fullResp, err := http.Get(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	fullBody, err := io.ReadAll(fullResp.Body)
	fullResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if fullResp.StatusCode != http.StatusOK || !bytes.Equal(fullBody, payload) {
		t.Fatalf("full response = %d %q, want 200 %q", fullResp.StatusCode, fullBody, payload)
	}
}

func TestVideoProxyCancelsUpstreamOnClientCancel(t *testing.T) {
	started := make(chan struct{})
	upstreamDone := make(chan struct{})
	var startOnce, doneOnce sync.Once
	upstreamServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		<-r.Context().Done()
		doneOnce.Do(func() { close(upstreamDone) })
	}))
	defer upstreamServer.Close()

	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"127.0.0.1": {}},
		UpstreamClient: upstreamServer.Client(),
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	videoURL := upstreamServer.URL + "/hang.mp4"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/api/video?u="+url.QueryEscape(videoURL), nil)
	if err != nil {
		t.Fatal(err)
	}
	clientDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		clientDone <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("video upstream never received the request")
	}
	cancel()
	select {
	case <-upstreamDone:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request context was not canceled")
	}
	select {
	case <-clientDone:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled video proxy request did not return")
	}
}
