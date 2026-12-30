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

	"xpost/internal/clientip"
	"xpost/internal/testutil"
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

	slowClient := *testutil.MediaClient(upstreamServer, testutil.MediaHost)
	slowClient.Timeout = upstreamTimeout
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{testutil.MediaHost: {}},
		UpstreamClient: &slowClient,
	}))
	defer srv.Close()

	videoURL := testutil.MediaOrigin + "/slow.mp4"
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

func TestHLSPerIPFairnessLeavesSlotForAnotherClient(t *testing.T) {
	arrived := make(chan struct{}, videoSlots)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upstream.Close()
	server := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{testutil.MediaHost: {}},
		TrustedProxies: clientip.ParseTrustedProxies("127.0.0.1/32"),
		UpstreamClient: testutil.MediaClient(upstream, testutil.MediaHost),
	}))
	defer server.Close()
	defer releaseAll()
	client := &http.Client{Timeout: 3 * time.Second}
	endpoint := server.URL + "/api/hls?u=" + url.QueryEscape(testutil.MediaOrigin+"/master.m3u8")
	results := make(chan int, videoSlots)
	start := func(ip string) {
		go func() {
			req, _ := http.NewRequest(http.MethodGet, endpoint, nil)
			req.Header.Set("X-Forwarded-For", ip)
			resp, err := client.Do(req)
			if err != nil {
				results <- 0
				return
			}
			resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	for range mediaPerIPLimit {
		start("198.51.100.20")
	}
	for range mediaPerIPLimit {
		select {
		case <-arrived:
		case <-time.After(2 * time.Second):
			t.Fatal("first IP did not occupy its per-IP allowance")
		}
	}
	blockedRequest, _ := http.NewRequest(http.MethodGet, endpoint+"&client=blocked", nil)
	blockedRequest.Header.Set("X-Forwarded-For", "198.51.100.20")
	blocked, err := client.Do(blockedRequest)
	if err != nil {
		t.Fatal(err)
	}
	blocked.Body.Close()
	if blocked.StatusCode != http.StatusServiceUnavailable || blocked.Header.Get("Retry-After") != "1" {
		t.Fatalf("eighth request from same IP = %d retry=%q, want 503/1", blocked.StatusCode, blocked.Header.Get("Retry-After"))
	}
	start("198.51.100.21")
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("second IP could not use the reserved global slot")
	}
	globalFull, err := client.Get(endpoint + "&client=global-full")
	if err != nil {
		t.Fatal(err)
	}
	globalFull.Body.Close()
	if globalFull.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("global ninth request = %d, want 503", globalFull.StatusCode)
	}
	releaseAll()
	for range videoSlots {
		if status := <-results; status != http.StatusBadGateway {
			t.Fatalf("admitted HLS request status = %d, want upstream 502", status)
		}
	}
}

func TestHLSAdmissionRejectsWhenFullAndReleases(t *testing.T) {
	arrived := make(chan struct{}, videoSlots+1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upstream.Close()
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{testutil.MediaHost: {}},
		TrustedProxies: clientip.ParseTrustedProxies("127.0.0.1/32"),
		UpstreamClient: testutil.MediaClient(upstream, testutil.MediaHost),
	}))
	defer srv.Close()
	// Registered after the servers so a failed assertion unblocks the handlers
	// before httptest.Close waits on their still-active requests.
	defer releaseAll()

	client := &http.Client{Timeout: 3 * time.Second}
	target := url.QueryEscape(testutil.MediaOrigin + "/master.m3u8")
	endpointURL := srv.URL + "/api/hls?u=" + target
	results := make(chan int, videoSlots)
	var requests sync.WaitGroup
	for i := range videoSlots {
		requests.Add(1)
		go func(index int) {
			defer requests.Done()
			req, _ := http.NewRequest(http.MethodGet, endpointURL, nil)
			if index < videoSlots-1 {
				req.Header.Set("X-Forwarded-For", "198.51.100.10")
			} else {
				req.Header.Set("X-Forwarded-For", "198.51.100.11")
			}
			resp, err := client.Do(req)
			if err != nil {
				results <- 0
				return
			}
			resp.Body.Close()
			results <- resp.StatusCode
		}(i)
	}

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for i := range videoSlots {
		select {
		case <-arrived:
		case <-timer.C:
			t.Fatalf("only %d HLS upstream requests entered the bounded slots", i)
		}
	}

	busy, err := client.Get(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	busy.Body.Close()
	if busy.StatusCode != http.StatusServiceUnavailable || busy.Header.Get("Retry-After") != "1" {
		t.Fatalf("busy HLS endpoint = %d retry=%q, want 503/1", busy.StatusCode, busy.Header.Get("Retry-After"))
	}

	releaseAll()
	requests.Wait()
	for range videoSlots {
		if status := <-results; status != http.StatusBadGateway {
			t.Fatalf("occupied HLS response = %d, want upstream 502", status)
		}
	}
	available, err := client.Get(endpointURL)
	if err != nil {
		t.Fatal(err)
	}
	available.Body.Close()
	if available.StatusCode != http.StatusBadGateway {
		t.Fatalf("HLS endpoint after upstream error = %d, want 502 (slot released)", available.StatusCode)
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
		AllowedHosts:   map[string]struct{}{testutil.MediaHost: {}},
		UpstreamClient: testutil.MediaClient(upstreamServer, testutil.MediaHost),
	}))
	defer srv.Close()
	videoURL := testutil.MediaOrigin + "/clip.mp4"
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
		AllowedHosts:   map[string]struct{}{testutil.MediaHost: {}},
		UpstreamClient: testutil.MediaClient(upstreamServer, testutil.MediaHost),
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	videoURL := testutil.MediaOrigin + "/hang.mp4"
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
