package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/telegram"
)

const guestConfigTestToken = "987654321:AAFakeAppGuestConfigToken"

type guestConfigAPICall struct {
	method  string
	payload map[string]any
}

type guestConfigAPI struct {
	mu              sync.Mutex
	calls           []guestConfigAPICall
	failMethod      string
	failStatus      int
	failDescription string
	supports        bool
	getMeSupports   []bool
}

func (api *guestConfigAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	_ = json.NewDecoder(r.Body).Decode(&payload)
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	api.mu.Lock()
	api.calls = append(api.calls, guestConfigAPICall{method: method, payload: payload})
	fail := api.failMethod == method
	failStatus := api.failStatus
	if failStatus == 0 {
		failStatus = http.StatusInternalServerError
	}
	failDescription := api.failDescription
	if failDescription == "" {
		failDescription = "Internal Server Error"
	}
	supports := api.supports
	if method == "getMe" && len(api.getMeSupports) > 0 {
		supports = api.getMeSupports[0]
		api.getMeSupports = api.getMeSupports[1:]
	}
	api.mu.Unlock()

	w.Header().Set("content-type", "application/json")
	if fail {
		w.WriteHeader(failStatus)
		body, _ := json.Marshal(map[string]any{
			"ok": false, "error_code": failStatus, "description": failDescription,
		})
		_, _ = w.Write(body)
		return
	}
	switch method {
	case "setWebhook":
		_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
	case "getWebhookInfo":
		_, _ = io.WriteString(w, `{"ok":true,"result":{"url":"https://xpost.test/tg/webhook","pending_update_count":0}}`)
	case "setMySettings":
		_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
	case "getMe":
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"id":123,"username":"xpost_bot","supports_guest_queries":%t}}`, supports)
	default:
		http.NotFound(w, r)
	}
}

func (api *guestConfigAPI) methodList() []string {
	api.mu.Lock()
	defer api.mu.Unlock()
	methods := make([]string, 0, len(api.calls))
	for _, call := range api.calls {
		methods = append(methods, call.method)
	}
	return methods
}

func (api *guestConfigAPI) callCount(method string) int {
	api.mu.Lock()
	defer api.mu.Unlock()
	count := 0
	for _, call := range api.calls {
		if call.method == method {
			count++
		}
	}
	return count
}

func (api *guestConfigAPI) lastPayload(method string) map[string]any {
	api.mu.Lock()
	defer api.mu.Unlock()
	for index := len(api.calls) - 1; index >= 0; index-- {
		if api.calls[index].method == method {
			return api.calls[index].payload
		}
	}
	return nil
}

func newGuestConfigTestServer(t *testing.T, disabled bool) *server {
	t.Helper()
	renderer := runtimeCardRenderer(t, nil)
	empty := func() *updateQueue { return &updateQueue{ch: make(chan map[string]any, 1)} }
	return &server{
		cfg: Config{
			StartedAt:             time.Now(),
			Cards:                 renderer,
			PublicBase:            "https://xpost.test",
			TelegramGuestDisabled: disabled,
		},
		updates: empty(), fastUpdates: empty(), chosen: empty(), guestUpdates: empty(),
		metrics: &serverMetrics{},
	}
}

func newGuestConfigTestHandler(t *testing.T, server *httptest.Server, disabled bool) *telegram.Handler {
	t.Helper()
	return telegram.New(telegram.Config{
		Token: guestConfigTestToken, PublicBase: "https://xpost.test",
		APIBase: server.URL, Client: server.Client(),
		BotUsername: "override_bot", DisableGuestQueries: disabled,
	}, nil)
}

func captureGuestConfigLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := logging.Default()
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	return &logs
}

func guestConfigHealthBody(t *testing.T, s *server) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	s.health(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestConfigureTelegramGuestEnablement(t *testing.T) {
	t.Run("getMe true skips setMySettings", func(t *testing.T) {
		api := &guestConfigAPI{supports: true}
		ts := httptest.NewServer(api)
		defer ts.Close()
		s := newGuestConfigTestServer(t, false)
		s.configureTelegram(newGuestConfigTestHandler(t, ts, false))

		methods := api.methodList()
		wantMethods := []string{"setWebhook", "getWebhookInfo", "getMe"}
		if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
			t.Fatalf("telegram API calls = %v, want %v", methods, wantMethods)
		}
		if calls := api.callCount("setMySettings"); calls != 0 {
			t.Fatalf("setMySettings called %d time(s) when getMe already supported Guest Mode", calls)
		}
		webhookPayload := api.lastPayload("setWebhook")
		allowed, _ := webhookPayload["allowed_updates"].([]any)
		if !guestConfigContains(allowed, "guest_message") {
			t.Fatalf("setWebhook allowed_updates missing guest_message: %#v", webhookPayload)
		}
		if webhook := s.getWebhookStatus(); !strings.Contains(webhook, "last_error=none") {
			t.Fatalf("webhook status = %q", webhook)
		}
		if got := s.getGuestStatus(); got != "enabled" {
			t.Fatalf("telegramGuest status = %q, want enabled", got)
		}
		cardReady, ready, degraded, reasons := s.healthStatus()
		if !cardReady || !ready || degraded || len(reasons) != 0 {
			t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
		}
		body := guestConfigHealthBody(t, s)
		if body["telegramGuest"] != "enabled" || body["degraded"] != false || body["ready"] != true {
			t.Fatalf("health body = %#v", body)
		}
	})

	t.Run("getMe false enables via setMySettings and verifies", func(t *testing.T) {
		api := &guestConfigAPI{supports: true, getMeSupports: []bool{false, true}}
		ts := httptest.NewServer(api)
		defer ts.Close()
		s := newGuestConfigTestServer(t, false)
		s.configureTelegram(newGuestConfigTestHandler(t, ts, false))

		methods := api.methodList()
		wantMethods := []string{"setWebhook", "getWebhookInfo", "getMe", "setMySettings", "getMe"}
		if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
			t.Fatalf("telegram API calls = %v, want %v", methods, wantMethods)
		}
		payload := api.lastPayload("setMySettings")
		if payload == nil || len(payload) != 1 || payload["supports_guest_queries"] != true {
			t.Fatalf("setMySettings payload = %#v", payload)
		}
		if got := s.getGuestStatus(); got != "enabled" {
			t.Fatalf("telegramGuest status = %q, want enabled", got)
		}
		cardReady, ready, degraded, reasons := s.healthStatus()
		if !cardReady || !ready || degraded || len(reasons) != 0 {
			t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
		}
		body := guestConfigHealthBody(t, s)
		if body["telegramGuest"] != "enabled" || body["degraded"] != false || body["ready"] != true {
			t.Fatalf("health body = %#v", body)
		}
	})

	t.Run("setMySettings 400 logs sanitized description and degrades", func(t *testing.T) {
		logs := captureGuestConfigLogs(t)
		const description = "Bad Request: can't parse settings"
		api := &guestConfigAPI{
			supports: false, failMethod: "setMySettings",
			failStatus: http.StatusBadRequest, failDescription: description,
		}
		ts := httptest.NewServer(api)
		defer ts.Close()
		s := newGuestConfigTestServer(t, false)
		s.configureTelegram(newGuestConfigTestHandler(t, ts, false))

		methods := api.methodList()
		wantMethods := []string{"setWebhook", "getWebhookInfo", "getMe", "setMySettings"}
		if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
			t.Fatalf("telegram API calls = %v, want %v", methods, wantMethods)
		}
		if webhook := s.getWebhookStatus(); !strings.Contains(webhook, "last_error=none") {
			t.Fatalf("webhook status = %q, want ready", webhook)
		}
		if got := s.getGuestStatus(); got != "failed" {
			t.Fatalf("telegramGuest status = %q, want failed", got)
		}
		cardReady, ready, degraded, reasons := s.healthStatus()
		if !cardReady || !ready || !degraded || !containsString(reasons, "telegram_guest_failed") {
			t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
		}
		if containsString(reasons, "telegram_webhook_failed") {
			t.Fatalf("webhook degraded reason leaked into guest failure: %v", reasons)
		}
		body := guestConfigHealthBody(t, s)
		if body["telegramGuest"] != "failed" || body["degraded"] != true || body["ready"] != true {
			t.Fatalf("health body = %#v", body)
		}
		out := logs.String()
		for _, want := range []string{"telegram guest enable failed", "status=400", description} {
			if !strings.Contains(out, want) {
				t.Fatalf("guest failure log missing %q: %s", want, out)
			}
		}
		if strings.Contains(out, guestConfigTestToken) || strings.Contains(out, ts.URL) {
			t.Fatalf("guest failure log leaked token or URL: %s", out)
		}
	})

	t.Run("getMe failure still enables via setMySettings", func(t *testing.T) {
		logs := captureGuestConfigLogs(t)
		api := &guestConfigAPI{supports: true, failMethod: "getMe"}
		ts := httptest.NewServer(api)
		defer ts.Close()
		s := newGuestConfigTestServer(t, false)
		s.configureTelegram(newGuestConfigTestHandler(t, ts, false))

		methods := api.methodList()
		wantMethods := []string{"setWebhook", "getWebhookInfo", "getMe", "setMySettings", "getMe"}
		if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
			t.Fatalf("telegram API calls = %v, want %v", methods, wantMethods)
		}
		if got := s.getGuestStatus(); got != "enabled" {
			t.Fatalf("telegramGuest status = %q, want enabled after getMe failure", got)
		}
		cardReady, ready, degraded, reasons := s.healthStatus()
		if !cardReady || !ready || degraded || len(reasons) != 0 {
			t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
		}
		out := logs.String()
		if !strings.Contains(out, "telegram guest capability check failed") {
			t.Fatalf("missing capability warning: %s", out)
		}
		if strings.Contains(out, guestConfigTestToken) || strings.Contains(out, ts.URL) {
			t.Fatalf("capability warning leaked token or URL: %s", out)
		}
	})

	t.Run("getMe stays false after setMySettings disables", func(t *testing.T) {
		api := &guestConfigAPI{supports: false, getMeSupports: []bool{false, false}}
		ts := httptest.NewServer(api)
		defer ts.Close()
		s := newGuestConfigTestServer(t, false)
		s.configureTelegram(newGuestConfigTestHandler(t, ts, false))

		methods := api.methodList()
		wantMethods := []string{"setWebhook", "getWebhookInfo", "getMe", "setMySettings", "getMe"}
		if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
			t.Fatalf("telegram API calls = %v, want %v", methods, wantMethods)
		}
		if got := s.getGuestStatus(); got != "disabled" {
			t.Fatalf("telegramGuest status = %q, want disabled", got)
		}
		cardReady, ready, degraded, reasons := s.healthStatus()
		if !cardReady || !ready || !degraded || !containsString(reasons, "telegram_guest_disabled") {
			t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
		}
		if containsString(reasons, "telegram_guest_failed") {
			t.Fatalf("false capability reported as failed: %v", reasons)
		}
		body := guestConfigHealthBody(t, s)
		if body["telegramGuest"] != "disabled" || body["ready"] != true || body["degraded"] != true {
			t.Fatalf("health body = %#v", body)
		}
	})

	t.Run("opt out skips enablement and guest subscription", func(t *testing.T) {
		api := &guestConfigAPI{supports: true}
		ts := httptest.NewServer(api)
		defer ts.Close()
		s := newGuestConfigTestServer(t, true)
		s.configureTelegram(newGuestConfigTestHandler(t, ts, true))

		methods := api.methodList()
		wantMethods := []string{"setWebhook", "getWebhookInfo"}
		if strings.Join(methods, ",") != strings.Join(wantMethods, ",") {
			t.Fatalf("telegram API calls = %v, want %v", methods, wantMethods)
		}
		if api.callCount("setMySettings") != 0 || api.callCount("getMe") != 0 {
			t.Fatalf("opt-out called guest endpoint: %v", methods)
		}
		webhookPayload := api.lastPayload("setWebhook")
		allowed, _ := webhookPayload["allowed_updates"].([]any)
		if guestConfigContains(allowed, "guest_message") {
			t.Fatalf("opt-out webhook still subscribes guest_message: %#v", webhookPayload)
		}
		for _, want := range []string{"message", "inline_query", "callback_query", "chosen_inline_result"} {
			if !guestConfigContains(allowed, want) {
				t.Fatalf("opt-out webhook missing %q: %#v", want, webhookPayload)
			}
		}
		if got := s.getGuestStatus(); got != "disabled" {
			t.Fatalf("telegramGuest status = %q, want disabled", got)
		}
		cardReady, ready, degraded, reasons := s.healthStatus()
		if !cardReady || !ready || degraded || len(reasons) != 0 {
			t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
		}
		body := guestConfigHealthBody(t, s)
		if body["telegramGuest"] != "disabled" || body["degraded"] != false {
			t.Fatalf("health body = %#v", body)
		}
	})

	t.Run("setWebhook failure skips guest enablement", func(t *testing.T) {
		api := &guestConfigAPI{supports: true, failMethod: "setWebhook"}
		ts := httptest.NewServer(api)
		defer ts.Close()
		s := newGuestConfigTestServer(t, false)
		s.configureTelegram(newGuestConfigTestHandler(t, ts, false))

		methods := api.methodList()
		if strings.Join(methods, ",") != "setWebhook" {
			t.Fatalf("telegram API calls = %v, want only setWebhook", methods)
		}
		if api.callCount("setMySettings") != 0 || api.callCount("getMe") != 0 {
			t.Fatalf("guest enablement ran after webhook failure: %v", methods)
		}
		cardReady, ready, degraded, reasons := s.healthStatus()
		if !cardReady || !ready || !degraded || !containsString(reasons, "telegram_webhook_failed") {
			t.Fatalf("health = cardReady:%v ready:%v degraded:%v reasons:%v", cardReady, ready, degraded, reasons)
		}
		if containsString(reasons, "telegram_guest_failed") {
			t.Fatalf("webhook failure also marked guest failed: %v", reasons)
		}
	})
}

func guestConfigContains(values []any, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestTelegramGuestQueriesEnv(t *testing.T) {
	if (Config{}).TelegramGuestDisabled {
		t.Fatal("zero Config unexpectedly disabled guest queries")
	}
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "1", want: false},
		{value: "true", want: false},
		{value: "on", want: false},
		{value: "0", want: true},
		{value: "false", want: true},
		{value: "FALSE", want: true},
		{value: " off ", want: true},
		{value: "no", want: true},
		{value: "NO", want: true},
	} {
		t.Run(fmt.Sprintf("%q", tc.value), func(t *testing.T) {
			t.Setenv("TELEGRAM_GUEST_QUERIES", tc.value)
			if got := ConfigFromEnv().TelegramGuestDisabled; got != tc.want {
				t.Fatalf("TELEGRAM_GUEST_QUERIES=%q -> TelegramGuestDisabled=%v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestNewTelegramGuestInitialStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
		want     string
	}{
		{name: "zero config keeps guest enabled", disabled: false, want: "unknown"},
		{name: "opt out reports disabled", disabled: true, want: "disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(New(Config{
				StartedAt: time.Now(), Cards: runtimeCardRenderer(t, nil), Tweets: fastTweets(t),
				TelegramGuestDisabled: tc.disabled,
			}))
			defer srv.Close()
			resp, err := http.Get(srv.URL + "/api/health")
			if err != nil {
				t.Fatal(err)
			}
			body := healthBody(t, resp)
			if body["telegramGuest"] != tc.want {
				t.Fatalf("health telegramGuest = %#v, want %q", body["telegramGuest"], tc.want)
			}
			if body["degraded"] != false {
				t.Fatalf("health degraded = %#v, want false", body["degraded"])
			}
		})
	}
}
