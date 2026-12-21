package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/card"
	"xpost/internal/service"
	"xpost/internal/telegram"
	"xpost/internal/trace"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

func TestWebQuickBackgroundFullAssociatesTrace(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer closeRelease()

	translatorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"这是中文译文。"}}]}`)
	}))
	defer translatorServer.Close()
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"id":"9001","url":"https://x.com/alice/status/9001","text":"English post that needs translation.","lang":"en","author":{"name":"Alice","screen_name":"alice"}}}`)
	}))
	defer upstreamServer.Close()

	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		Translator: translate.New(translate.Config{
			Base: translatorServer.URL, Key: "k", Model: "m",
			Timeout: time.Second, Client: translatorServer.Client(),
		}),
		FullBudget: 5 * time.Second,
	})
	store := trace.NewStore(4, 64)
	srv := httptest.NewServer(New(Config{StartedAt: time.Now(), Tweets: svc, Traces: store}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/tweet?quick=1&url=" + url.QueryEscape("https://x.com/alice/status/9001"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var quick map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&quick); err != nil {
		t.Fatal(err)
	}
	traceID := resp.Header.Get("x-trace-id")
	if resp.StatusCode != http.StatusOK || traceID == "" || quick["translationPending"] != true {
		t.Fatalf("quick response = %d trace=%q body=%#v", resp.StatusCode, traceID, quick)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("background full never started translation")
	}
	closeRelease()

	deadline := time.Now().Add(5 * time.Second)
	var traceBody string
	for time.Now().Before(deadline) {
		traceResp, err := http.Get(srv.URL + "/api/trace/" + traceID)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(traceResp.Body)
		traceResp.Body.Close()
		traceBody = string(raw)
		if strings.Contains(traceBody, "background-full") && strings.Contains(traceBody, "main ok") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range []string{
		`"stage":"background-full"`,
		`"stage":"full"`,
		`"stage":"translate"`,
		`"stage":"upstream-status"`,
		`op=status outcome=hit`,
		`outcome=ok`,
		`main ok`,
		`duration_ms=`,
	} {
		if !strings.Contains(traceBody, want) {
			t.Fatalf("page trace missing %q after background full:\n%s", want, traceBody)
		}
	}
	if strings.Contains(traceBody, "English post that needs translation.") {
		t.Fatalf("page trace leaked post text:\n%s", traceBody)
	}
}

func healthBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func healthReasons(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["degradedReasons"].([]any)
	if !ok {
		t.Fatalf("degradedReasons = %#v, want array", body["degradedReasons"])
	}
	reasons := make([]string, 0, len(raw))
	for _, item := range raw {
		reasons = append(reasons, item.(string))
	}
	return reasons
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestHealthHealthyAndUnready(t *testing.T) {
	renderer := runtimeCardRenderer(t, nil)
	healthy := httptest.NewServer(New(Config{
		StartedAt: time.Now(), Cards: renderer, Tweets: fastTweets(t),
	}))
	defer healthy.Close()
	resp, err := http.Get(healthy.URL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	body := healthBody(t, resp)
	if body["ok"] != true || body["ready"] != true || body["degraded"] != false || body["cardReady"] != true {
		t.Fatalf("healthy body = %#v", body)
	}
	if reasons := healthReasons(t, body); len(reasons) != 0 {
		t.Fatalf("healthy degradedReasons = %v", reasons)
	}
	for _, field := range []string{"updateQueue", "inlineQueue", "chosenQueue", "guestQueue", "deployLog", "telegramWebhook", "telegramGuest"} {
		if _, ok := body[field]; !ok {
			t.Fatalf("health missing existing field %q: %#v", field, body)
		}
	}

	missingDir := t.TempDir()
	broken := httptest.NewServer(New(Config{
		StartedAt: time.Now(),
		Cards: card.New(card.Config{
			FontFile:     filepath.Join(missingDir, "missing-medium.ttf"),
			SemiboldFile: filepath.Join(missingDir, "missing-semibold.ttf"),
		}),
		Tweets: fastTweets(t),
	}))
	defer broken.Close()
	resp, err = http.Get(broken.URL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	body = healthBody(t, resp)
	if body["ok"] != true || body["ready"] != false || body["degraded"] != true || body["cardReady"] != false {
		t.Fatalf("unready body = %#v", body)
	}
	if reasons := healthReasons(t, body); !containsString(reasons, "card_not_ready") {
		t.Fatalf("unready reasons = %v", reasons)
	}
}

func TestHealthDegradedOptionalSubsystems(t *testing.T) {
	renderer := runtimeCardRenderer(t, nil)
	s := &server{
		cfg:         Config{StartedAt: time.Now(), Cards: renderer},
		updates:     &updateQueue{ch: make(chan map[string]any, 1)},
		fastUpdates: &updateQueue{ch: make(chan map[string]any, 1)},
		chosen:      &updateQueue{ch: make(chan map[string]any, 1)},
	}
	s.setWebhookStatus("set failed: unreachable")
	s.setDeployStatus("failed: chat missing")
	s.setGuestStatus("failed")
	rec := httptest.NewRecorder()
	s.health(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != true || body["ready"] != true || body["degraded"] != true {
		t.Fatalf("degraded body = %#v", body)
	}
	reasons := healthReasons(t, body)
	for _, want := range []string{"telegram_webhook_failed", "deploy_log_failed", "telegram_guest_failed"} {
		if !containsString(reasons, want) {
			t.Fatalf("degraded reasons = %v, want %q", reasons, want)
		}
	}
	if body["telegramGuest"] != "failed" {
		t.Fatalf("telegramGuest = %#v, want failed", body["telegramGuest"])
	}

	s.setWebhookStatus("url=https://x.test/tg/webhook pending=0 last_error=none")
	s.setDeployStatus("sent")
	s.setGuestStatus("enabled")
	rec = httptest.NewRecorder()
	s.health(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	body = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["ready"] != true || body["degraded"] != false || body["telegramGuest"] != "enabled" {
		t.Fatalf("recovered body = %#v", body)
	}

	for _, status := range []string{
		"url=https://x.test/tg/webhook pending=0 last_error=",
		"url=https://x.test/tg/webhook pending=0 last_error=<nil>",
	} {
		s.setWebhookStatus(status)
		rec = httptest.NewRecorder()
		s.health(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
		body = nil
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["degraded"] != false {
			t.Fatalf("webhook status %q body = %#v", status, body)
		}
	}

	s.setWebhookStatus("url=https://x.test/tg/webhook pending=0 last_error=403 forbidden")
	rec = httptest.NewRecorder()
	s.health(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	body = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["degraded"] != true || !containsString(healthReasons(t, body), "telegram_webhook_error") {
		t.Fatalf("webhook error body = %#v", body)
	}

	s.setWebhookStatus("url=https://x.test/tg/webhook pending=0 last_error=nonexistent")
	rec = httptest.NewRecorder()
	s.health(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	body = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["degraded"] != true || !containsString(healthReasons(t, body), "telegram_webhook_error") {
		t.Fatalf("webhook last_error prefix body = %#v", body)
	}
}

func TestHealthHealthyWhenWebhookInfoOmitsLastError(t *testing.T) {
	var methods []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.URL.Path)
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/setWebhook"):
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = io.WriteString(w, `{"ok":true,"result":{"url":"https://xpost.test/tg/webhook","pending_update_count":0}}`)
		case strings.HasSuffix(r.URL.Path, "/setMySettings"):
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":123,"username":"xpost_bot","supports_guest_queries":true}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	tg := telegram.New(telegram.Config{
		Token: "test-token", PublicBase: "https://xpost.test",
		APIBase: api.URL, Client: api.Client(),
	}, nil)
	renderer := runtimeCardRenderer(t, nil)
	s := &server{
		cfg:         Config{StartedAt: time.Now(), Cards: renderer, PublicBase: "https://xpost.test"},
		updates:     &updateQueue{ch: make(chan map[string]any, 1)},
		fastUpdates: &updateQueue{ch: make(chan map[string]any, 1)},
		chosen:      &updateQueue{ch: make(chan map[string]any, 1)},
	}
	s.configureTelegram(tg)
	webhook := s.getWebhookStatus()
	if !strings.Contains(webhook, "last_error=none") || strings.Contains(webhook, "<nil>") {
		t.Fatalf("webhook status = %q", webhook)
	}
	if len(methods) != 4 ||
		!strings.HasSuffix(methods[0], "/setWebhook") ||
		!strings.HasSuffix(methods[1], "/getWebhookInfo") ||
		!strings.HasSuffix(methods[2], "/setMySettings") ||
		!strings.HasSuffix(methods[3], "/getMe") {
		t.Fatalf("telegram API calls = %v", methods)
	}
	if got := s.getGuestStatus(); got != "enabled" {
		t.Fatalf("telegramGuest status = %q, want enabled", got)
	}
	cardReady, ready, degraded, reasons := s.healthStatus()
	if !cardReady || !ready || degraded || len(reasons) != 0 {
		t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
	}
}
