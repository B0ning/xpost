package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/telegram"
	"xpost/internal/testutil"
)

func bombPNGHeader(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8], ihdr[9] = 8, 2
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(ihdr)))
	chunk.WriteString("IHDR")
	chunk.Write(ihdr)
	_ = binary.Write(&chunk, binary.BigEndian, crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...)))
	buf.Write(chunk.Bytes())
	return buf.Bytes()
}

func TestImageProxyRejectsPixelBombHeader(t *testing.T) {
	src := "https://pbs.twimg.com/bomb.png"
	srv := imageProxyServer(t, bombPNGHeader(40_000, 40_000), "image/png")
	resp, _ := proxyImage(t, srv, "u="+url.QueryEscape(src)+"&page=1")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("pixel bomb page status = %d, want 502", resp.StatusCode)
	}
	if got := resp.Header.Get("cache-control"); got != "no-store" {
		t.Fatalf("pixel bomb cache-control = %q", got)
	}
}

func TestHealthSanitizesTelegramErrorsAndNoStore(t *testing.T) {
	const secret = "123456:SUPERSECRETTOKEN"
	tg := telegram.New(telegram.Config{
		Token: secret, PublicBase: "https://xpost.test", APIBase: "http://127.0.0.1:1",
		Client: &http.Client{Timeout: 150 * time.Millisecond},
	}, nil)
	s := &server{
		cfg:         Config{StartedAt: time.Now(), TelegramToken: secret, PublicBase: "https://xpost.test"},
		updates:     &updateQueue{ch: make(chan map[string]any, 1)},
		fastUpdates: &updateQueue{ch: make(chan map[string]any, 1)},
		chosen:      &updateQueue{ch: make(chan map[string]any, 1)},
	}
	s.configureTelegram(tg)
	rec := httptest.NewRecorder()
	s.health(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Header().Get("cache-control") != "no-store" {
		t.Fatalf("health cache-control = %q", rec.Header().Get("cache-control"))
	}
	body := rec.Body.String()
	for _, secretPart := range []string{secret, "SUPERSECRETTOKEN", "127.0.0.1:1", "api.telegram.org"} {
		if strings.Contains(body, secretPart) {
			t.Fatalf("health leaked %q: %s", secretPart, body)
		}
	}
	if !strings.Contains(body, "telegramWebhook") {
		t.Fatalf("health missing webhook field: %s", body)
	}
}

func TestSanitizeBuildAndShellEscaping(t *testing.T) {
	for _, raw := range []string{`"><script>alert(1)</script>`, "bad build", strings.Repeat("a", 65)} {
		if got := sanitizeBuild(raw); got != "dev" {
			t.Fatalf("sanitizeBuild(%q) = %q", raw, got)
		}
	}
	if got := sanitizeBuild("go-abc_123.4"); got != "go-abc_123.4" {
		t.Fatalf("valid build = %q", got)
	}
	srv := httptest.NewServer(New(Config{
		StartedAt: time.Now(), Build: `"><script>alert(1)</script>`,
		PublicDir: filepath.Join("..", "..", "..", "public"),
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if bytes.Contains(body, []byte(`"><script>alert(1)`)) {
		t.Fatalf("unsafe build leaked into shell: %s", body)
	}
}

func TestPublicAdmissionLimits(t *testing.T) {
	s := &server{parseAdmission: make(chan struct{}, 1)}
	s.parseAdmission <- struct{}{}
	handler := s.admitParse(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler ran while admission queue was full")
	})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/status/1", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("retry-after") == "" {
		t.Fatalf("busy parse = %d retry=%q", rec.Code, rec.Header().Get("retry-after"))
	}

	cardSrv := &server{
		cardAdmission: make(chan struct{}, 1),
		cards:         map[string]*cardEntry{}, flights: map[string]*cardCall{},
		metrics: &serverMetrics{}, fails: map[string]failureEntry{},
	}
	cardSrv.cardAdmission <- struct{}{}
	if _, err := cardSrv.ensureCard(context.Background(), "123", model.View{}, webCard, ""); err == nil || !strings.Contains(err.Error(), "queue full") {
		t.Fatalf("card admission error = %v", err)
	}

	img := &server{imageSlots: make(chan struct{}, 1)}
	img.imageSlots <- struct{}{}
	rec = httptest.NewRecorder()
	img.image(rec, httptest.NewRequest(http.MethodGet, "/api/img?u=https%3A%2F%2Fpbs.twimg.com%2Fa.jpg", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("busy image = %d", rec.Code)
	}

	video := &server{videoSlots: make(chan struct{}, 1)}
	video.videoSlots <- struct{}{}
	rec = httptest.NewRecorder()
	video.video(rec, httptest.NewRequest(http.MethodGet, "/api/video?u=https%3A%2F%2Fvideo.twimg.com%2Fa.mp4", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("busy video = %d", rec.Code)
	}
}

func TestVideoContentTypeWhitelistAndNosniff(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad.mp4" {
			w.Header().Set("content-type", "text/html")
			_, _ = w.Write([]byte("<html>nope</html>"))
			return
		}
		w.Header().Set("content-type", "video/mp4")
		w.Header().Set("content-length", "4")
		_, _ = w.Write([]byte("data"))
	}))
	defer upstream.Close()
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{testutil.MediaHost: {}},
		UpstreamClient: testutil.MediaClient(upstream, testutil.MediaHost),
	}))
	defer srv.Close()
	bad := srv.URL + "/api/video?u=" + url.QueryEscape(testutil.MediaOrigin+"/bad.mp4")
	resp, err := http.Get(bad)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("non-video content-type status = %d", resp.StatusCode)
	}
	good := srv.URL + "/api/video?u=" + url.QueryEscape(testutil.MediaOrigin+"/good.mp4")
	resp, err = http.Get(good)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("x-content-type-options") != "nosniff" {
		t.Fatalf("video status=%d nosniff=%q", resp.StatusCode, resp.Header.Get("x-content-type-options"))
	}
}
