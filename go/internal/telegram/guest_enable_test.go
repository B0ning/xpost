package telegram

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"xpost/internal/logging"
)

func TestEnableGuestQueriesIsIdempotentAndDoesNotLogToken(t *testing.T) {
	const token = "987654321:AAFakeGuestEnableToken"
	var logs bytes.Buffer
	previous := logging.Default()
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })

	rt := &roundTripFake{}
	handler := New(Config{
		Token: token, APIBase: "https://telegram.test",
		Client: &http.Client{Transport: rt},
	}, nil)
	for i := 0; i < 2; i++ {
		if err := handler.EnableGuestQueries(context.Background()); err != nil {
			t.Fatalf("EnableGuestQueries: %v", err)
		}
	}
	calls := rt.find("setMySettings")
	if len(calls) != 2 {
		t.Fatalf("setMySettings calls = %d, want 2", len(calls))
	}
	for _, call := range calls {
		if len(call.payload) != 1 || call.payload["supports_guest_queries"] != true {
			t.Fatalf("setMySettings payload = %#v, want supports_guest_queries=true only", call.payload)
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Fatalf("bot token leaked into logs: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "setMySettings") {
		t.Fatalf("setMySettings not logged: %s", logs.String())
	}
}

func TestEnableGuestQueriesSkipsDisabledAndMissingToken(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "disabled", cfg: Config{Token: "987654321:AAFakeToken", DisableGuestQueries: true}},
		{name: "no token", cfg: Config{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &roundTripFake{}
			tc.cfg.APIBase = "https://telegram.test"
			tc.cfg.Client = &http.Client{Transport: rt}
			handler := New(tc.cfg, nil)
			if err := handler.EnableGuestQueries(context.Background()); err != nil {
				t.Fatalf("EnableGuestQueries = %v", err)
			}
			if calls := rt.find("setMySettings"); len(calls) != 0 {
				t.Fatalf("setMySettings calls = %#v, want none", calls)
			}
		})
	}
}

func TestEnableGuestQueriesPropagatesAPIFailureWithoutTokenLeak(t *testing.T) {
	const token = "987654321:AAFakeGuestFailureToken"
	var logs bytes.Buffer
	previous := logging.Default()
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })

	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
		if method == "setMySettings" {
			return replyJSONResponse(req, http.StatusInternalServerError, `{"ok":false,"error_code":500,"description":"Internal Server Error"}`), nil
		}
		return nil, nil
	}
	handler := New(Config{
		Token: token, APIBase: "https://telegram.test",
		Client: &http.Client{Transport: rt},
	}, nil)
	if err := handler.EnableGuestQueries(context.Background()); err == nil {
		t.Fatal("EnableGuestQueries succeeded on API failure")
	}
	if strings.Contains(logs.String(), token) {
		t.Fatalf("bot token leaked into logs: %s", logs.String())
	}
}

func TestGuestQueriesSupportedBypassesMentionCacheAndOverride(t *testing.T) {
	const token = "987654321:AAFakeGuestCapabilityToken"

	t.Run("fresh getMe independent of cached username", func(t *testing.T) {
		var getMeCalls atomic.Int64
		rt := &roundTripFake{}
		rt.handle = func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
			if method != "getMe" {
				return nil, nil
			}
			if getMeCalls.Add(1) == 1 {
				return replyJSONResponse(req, http.StatusOK, `{"ok":true,"result":{"id":777,"username":"xpost_bot","supports_guest_queries":false}}`), nil
			}
			return replyJSONResponse(req, http.StatusOK, `{"ok":true,"result":{"id":777,"username":"xpost_bot","supports_guest_queries":true}}`), nil
		}
		handler := New(Config{
			Token: token, APIBase: "https://telegram.test",
			Client: &http.Client{Transport: rt},
		}, nil)
		if got := handler.botUsernameForMention(context.Background()); got != "xpost_bot" {
			t.Fatalf("botUsernameForMention = %q", got)
		}
		if got := getMeCalls.Load(); got != 1 {
			t.Fatalf("getMe calls after mention lookup = %d, want 1", got)
		}
		supported, err := handler.GuestQueriesSupported(context.Background())
		if err != nil || !supported {
			t.Fatalf("GuestQueriesSupported = %v, %v; want true, nil", supported, err)
		}
		if got := getMeCalls.Load(); got != 2 {
			t.Fatalf("getMe calls after capability check = %d, want 2", got)
		}
		supported, err = handler.GuestQueriesSupported(context.Background())
		if err != nil || !supported {
			t.Fatalf("second GuestQueriesSupported = %v, %v; want true, nil", supported, err)
		}
		if got := getMeCalls.Load(); got != 3 {
			t.Fatalf("getMe calls after second capability check = %d, want 3", got)
		}
	})

	t.Run("bot username override does not skip capability getMe", func(t *testing.T) {
		rt := &roundTripFake{}
		rt.handle = func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
			if method == "getMe" {
				return replyJSONResponse(req, http.StatusOK, `{"ok":true,"result":{"id":777,"username":"different_bot","supports_guest_queries":true}}`), nil
			}
			return nil, nil
		}
		handler := New(Config{
			Token: token, APIBase: "https://telegram.test",
			Client: &http.Client{Transport: rt}, BotUsername: "override_bot",
		}, nil)
		if got := handler.botUsernameForMention(context.Background()); got != "override_bot" {
			t.Fatalf("botUsernameForMention = %q", got)
		}
		if calls := rt.find("getMe"); len(calls) != 0 {
			t.Fatalf("mention override called getMe: %#v", calls)
		}
		supported, err := handler.GuestQueriesSupported(context.Background())
		if err != nil || !supported {
			t.Fatalf("GuestQueriesSupported = %v, %v; want true, nil", supported, err)
		}
		if calls := rt.find("getMe"); len(calls) != 1 {
			t.Fatalf("getMe calls = %d, want 1", len(calls))
		}
	})

	t.Run("missing field reports false", func(t *testing.T) {
		rt := &roundTripFake{}
		rt.handle = func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
			if method == "getMe" {
				return replyJSONResponse(req, http.StatusOK, `{"ok":true,"result":{"id":777,"username":"xpost_bot"}}`), nil
			}
			return nil, nil
		}
		handler := New(Config{
			Token: token, APIBase: "https://telegram.test",
			Client: &http.Client{Transport: rt},
		}, nil)
		supported, err := handler.GuestQueriesSupported(context.Background())
		if err != nil || supported {
			t.Fatalf("GuestQueriesSupported = %v, %v; want false, nil", supported, err)
		}
	})

	t.Run("API failure returns error without token leak", func(t *testing.T) {
		var logs bytes.Buffer
		previous := logging.Default()
		t.Setenv(logging.LevelEnv, "info")
		t.Setenv(logging.FormatEnv, "json")
		logging.SetDefault(logging.New(&logs))
		t.Cleanup(func() { logging.SetDefault(previous) })
		rt := &roundTripFake{}
		rt.handle = func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
			if method == "getMe" {
				return replyJSONResponse(req, http.StatusBadGateway, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`), nil
			}
			return nil, nil
		}
		handler := New(Config{
			Token: token, APIBase: "https://telegram.test",
			Client: &http.Client{Transport: rt},
		}, nil)
		if supported, err := handler.GuestQueriesSupported(context.Background()); err == nil || supported {
			t.Fatalf("GuestQueriesSupported = %v, %v; want false, error", supported, err)
		}
		if strings.Contains(logs.String(), token) {
			t.Fatalf("bot token leaked into logs: %s", logs.String())
		}
	})
}

func TestDisableGuestQueriesSkipsUpdatesAndWebhookSubscription(t *testing.T) {
	const token = "987654321:AAFakeGuestDisableToken"
	rt := &roundTripFake{}
	handler := New(Config{
		Token: token, APIBase: "https://telegram.test",
		Client: &http.Client{Transport: rt}, BotUsername: guestTestUsername,
		DisableGuestQueries: true,
	}, nil)
	if err := handler.SetWebhook(context.Background(), "https://xpost.test/tg/webhook"); err != nil {
		t.Fatal(err)
	}
	payload := rt.last("setWebhook")
	if payload == nil {
		t.Fatal("setWebhook was not called")
	}
	allowed := guestEnableStringSet(payload["allowed_updates"])
	for _, want := range []string{"message", "inline_query", "callback_query", "chosen_inline_result"} {
		if !allowed[want] {
			t.Fatalf("allowed_updates missing %q: %#v", want, payload["allowed_updates"])
		}
	}
	if allowed["guest_message"] {
		t.Fatalf("disabled allowed_updates still includes guest_message: %#v", payload["allowed_updates"])
	}
	if err := handler.EnableGuestQueries(context.Background()); err != nil {
		t.Fatalf("disabled EnableGuestQueries = %v", err)
	}
	if calls := rt.find("setMySettings"); len(calls) != 0 {
		t.Fatalf("disabled EnableGuestQueries called setMySettings: %#v", calls)
	}

	rt.mu.Lock()
	before := len(rt.calls)
	rt.mu.Unlock()
	trigger := guestMentionTrigger("2101", "-1001", "supergroup", "@"+guestTestUsername, replyTarget("1001", "-1001", "https://x.com/alice/status/123456"))
	update := guestUpdate("9001", "guest-disabled-query", trigger)
	if err := handler.Handle(context.Background(), update); err != nil {
		t.Fatalf("disabled guest Handle = %v", err)
	}
	rt.mu.Lock()
	after := len(rt.calls)
	rt.mu.Unlock()
	if after != before {
		t.Fatalf("disabled guest update made %d API call(s): %#v", after-before, guestCallsFromRoundTrip(rt))
	}
}

func TestGuestErrorSummarySanitizesAPIDetails(t *testing.T) {
	const token = "987654321:AAFakeGuestSummaryToken"
	handler := New(Config{Token: token}, nil)
	if got := handler.GuestErrorSummary(nil); got != "" {
		t.Fatalf("GuestErrorSummary(nil) = %q, want empty", got)
	}
	apiErr := &apiError{
		method: "setMySettings", status: http.StatusBadRequest,
		description: "Bad Request: rejected https://api.telegram.org/bot" + token + "/setMySettings secret=" + token,
	}
	got := handler.GuestErrorSummary(apiErr)
	for _, want := range []string{"api_error status=400", "Bad Request: rejected", "[url]", "[redacted]"} {
		if !strings.Contains(got, want) {
			t.Fatalf("GuestErrorSummary(apiError) = %q, want %q", got, want)
		}
	}
	for _, forbidden := range []string{token, "https://", "/bot987654321"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("GuestErrorSummary(apiError) leaked %q: %q", forbidden, got)
		}
	}
	transport := handler.GuestErrorSummary(errors.New("Post https://api.telegram.org/bot" + token + "/setMySettings: refused"))
	if transport != "outcome=transport_error" || strings.Contains(transport, token) {
		t.Fatalf("GuestErrorSummary(transport) = %q", transport)
	}
	if got := handler.GuestErrorSummary(context.DeadlineExceeded); got != "outcome=timeout" {
		t.Fatalf("GuestErrorSummary(deadline) = %q", got)
	}
}

func TestZeroValueConfigKeepsGuestQueriesEnabled(t *testing.T) {
	const token = "987654321:AAFakeGuestZeroValueToken"
	rt := &roundTripFake{}
	handler := New(Config{
		Token: token, APIBase: "https://telegram.test",
		Client: &http.Client{Transport: rt}, BotUsername: guestTestUsername,
	}, nil)
	if handler.cfg.DisableGuestQueries {
		t.Fatal("zero Config unexpectedly disabled guest queries")
	}
	if err := handler.SetWebhook(context.Background(), "https://xpost.test/tg/webhook"); err != nil {
		t.Fatal(err)
	}
	payload := rt.last("setWebhook")
	if payload == nil || !guestEnableStringSet(payload["allowed_updates"])["guest_message"] {
		t.Fatalf("zero Config setWebhook omitted guest_message: %#v", payload)
	}

	trigger := guestMentionTrigger("2102", "-1001", "supergroup", "@"+guestTestUsername, nil)
	update := guestUpdate("9002", "guest-zero-query", trigger)
	if err := handler.Handle(context.Background(), update); err != nil {
		t.Fatalf("zero-value guest Handle = %v", err)
	}
	calls := rt.find("answerGuestQuery")
	if len(calls) != 1 || calls[0].payload["guest_query_id"] != "guest-zero-query" {
		t.Fatalf("zero-value guest update calls = %#v, want one fixed-error answerGuestQuery", calls)
	}
}

func guestEnableStringSet(value any) map[string]bool {
	result := map[string]bool{}
	items, _ := value.([]any)
	for _, item := range items {
		if current, ok := item.(string); ok {
			result[current] = true
		}
	}
	return result
}

func guestCallsFromRoundTrip(rt *roundTripFake) []telegramCall {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var calls []telegramCall
	for _, call := range rt.calls {
		if call.method != "setWebhook" {
			calls = append(calls, call)
		}
	}
	return calls
}
