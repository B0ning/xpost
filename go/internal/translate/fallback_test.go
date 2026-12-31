package translate

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/provider"
	"xpost/internal/trace"
)

func testStoreKey() string {
	var raw [32]byte
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	return base64.StdEncoding.EncodeToString(raw[:])
}

func newProviderStore(t *testing.T) *provider.FileStore {
	t.Helper()
	store, err := provider.NewFileStore(provider.StoreOptions{
		Path:             filepath.Join(t.TempDir(), "providers.json"),
		Key:              testStoreKey(),
		AllowPrivateBase: true,
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	return store
}

func saveProviderConfig(t *testing.T, store *provider.FileStore, inputs []provider.ProviderInput, groups []provider.Group) *provider.Snapshot {
	t.Helper()
	snap, err := store.Save(context.Background(), provider.ConfigInput{Providers: inputs, Groups: groups}, store.Snapshot().Revision())
	if err != nil {
		t.Fatalf("Save provider config: %v", err)
	}
	return snap
}

func testProviderInput(id, name, model, baseURL, key string, maxAttempts, timeoutMS int) provider.ProviderInput {
	apiKey := key
	return provider.ProviderInput{
		ID: id, Name: name, Enabled: true, BaseURL: baseURL, Model: model,
		APIKey: &apiKey, TimeoutMS: timeoutMS, MaxAttempts: maxAttempts, Temperature: 0.4,
	}
}

func testGroup(id string, enabled bool, providerIDs ...string) provider.Group {
	return provider.Group{ID: id, Name: id, Enabled: enabled, ProviderIDs: providerIDs}
}

func writeTranslationJSON(w http.ResponseWriter, content string) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"content": content}}},
	})
}

func decodeTranslationRequest(r *http.Request) (model, user string) {
	var payload struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&payload)
	for _, message := range payload.Messages {
		if message.Role == "user" {
			user = message.Content
		}
	}
	return payload.Model, user
}

func fastFallbackTranslator(store provider.ProviderStore) *Translator {
	tr := New(Config{Providers: store})
	tr.engine.jitter = func(time.Duration) time.Duration { return 0 }
	tr.engine.sleep = func(ctx context.Context, _ time.Duration) error {
		return ctx.Err()
	}
	return tr
}

func TestFallbackChainOrderDisabledAndDedupe(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	var order []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		model, _ := decodeTranslationRequest(r)
		mu.Lock()
		calls[model]++
		order = append(order, model)
		mu.Unlock()
		switch model {
		case "a":
			w.WriteHeader(http.StatusBadRequest)
		case "b":
			w.WriteHeader(http.StatusNotFound)
		case "c":
			writeTranslationJSON(w, "这是 C 的中文译文。")
		default:
			writeTranslationJSON(w, "不应调用此提供方。")
		}
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	off := testProviderInput("off", "Off Provider", "off", base, "key-off", 0, 0)
	off.Enabled = false
	saveProviderConfig(t, store,
		[]provider.ProviderInput{
			testProviderInput("a", "A Provider", "a", base, "key-a", 0, 0),
			testProviderInput("b", "B Provider", "b", base, "key-b", 0, 0),
			testProviderInput("c", "C Provider", "c", base, "key-c", 0, 0),
			off,
			testProviderInput("gonly", "Group Only", "gonly", base, "key-gonly", 0, 0),
		},
		[]provider.Group{
			testGroup("disabled-group", false, "gonly"),
			testGroup("first", true, "off", "a", "b"),
			testGroup("second", true, "b", "c"),
		},
	)
	tr := fastFallbackTranslator(store)
	got, err := tr.Translate(context.Background(), "Chain order source text.")
	if err != nil || got != "这是 C 的中文译文。" {
		t.Fatalf("Translate = %q, err=%v", got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(order) != "[a b c]" {
		t.Fatalf("provider order = %v, want [a b c]", order)
	}
	if calls["gonly"] != 0 || calls["off"] != 0 {
		t.Fatalf("disabled provider/group called: %v", calls)
	}
	if calls["a"] != 1 || calls["b"] != 1 || calls["c"] != 1 {
		t.Fatalf("provider calls = %v", calls)
	}
	metrics := tr.Metrics()
	if metrics.Attempts != 3 || metrics.Successes != 1 || metrics.Failures != 2 || metrics.Fallbacks != 2 {
		t.Fatalf("metrics = %#v", metrics)
	}
}

func TestBusinessErrorsDoNotRetryAndSwitchProviders(t *testing.T) {
	for _, status := range []int{400, 401, 402, 403, 404, 413, 422} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			var badCalls, goodCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				model, _ := decodeTranslationRequest(r)
				if model == "bad" {
					badCalls.Add(1)
					w.WriteHeader(status)
					return
				}
				goodCalls.Add(1)
				writeTranslationJSON(w, "这是备用提供方的中文译文。")
			}))
			defer server.Close()
			base := server.URL + "/v1"
			store := newProviderStore(t)
			saveProviderConfig(t, store,
				[]provider.ProviderInput{
					testProviderInput("bad", "Bad Provider", "bad", base, "key-bad", 3, 0),
					testProviderInput("good", "Good Provider", "good", base, "key-good", 0, 0),
				},
				[]provider.Group{testGroup("g", true, "bad", "good")},
			)
			tr := fastFallbackTranslator(store)
			got, err := tr.Translate(context.Background(), "Business error source.")
			if err != nil || got != "这是备用提供方的中文译文。" {
				t.Fatalf("Translate = %q, err=%v", got, err)
			}
			if badCalls.Load() != 1 {
				t.Fatalf("business status %d retried: calls=%d", status, badCalls.Load())
			}
			if goodCalls.Load() != 1 {
				t.Fatalf("fallback provider calls = %d, want 1", goodCalls.Load())
			}
		})
	}
}

func TestGatewayTimeoutFallsBackWithinAttemptLimit(t *testing.T) {
	var primary, backup atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		if model == "primary" {
			primary.Add(1)
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		backup.Add(1)
		writeTranslationJSON(w, "备用服务返回的主帖译文。")
	}))
	defer server.Close()
	store := newProviderStore(t)
	saveProviderConfig(t, store, []provider.ProviderInput{
		testProviderInput("p", "Primary", "primary", server.URL, "key-p", 2, 0),
		testProviderInput("b", "Backup", "backup", server.URL, "key-b", 1, 0),
	}, []provider.Group{testGroup("g", true, "p", "b")})
	got, err := fastFallbackTranslator(store).Translate(t.Context(), "English main post.")
	if err != nil || got != "备用服务返回的主帖译文。" || primary.Load() != 2 || backup.Load() != 1 {
		t.Fatalf("translation=%q err=%v attempts: primary=%d backup=%d", got, err, primary.Load(), backup.Load())
	}
}

func TestTimeoutSkipsNextProviderWithoutRetry(t *testing.T) {
	var slowCalls, fastCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		if model == "slow" {
			slowCalls.Add(1)
			<-r.Context().Done()
			return
		}
		fastCalls.Add(1)
		writeTranslationJSON(w, "这是快速备用提供方的中文译文。")
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{
			testProviderInput("slow", "Slow Provider", "slow", base, "key-slow", 2, 1000),
			testProviderInput("fast", "Fast Provider", "fast", base, "key-fast", 0, 0),
		},
		[]provider.Group{testGroup("g", true, "slow", "fast")},
	)
	tr := fastFallbackTranslator(store)
	started := time.Now()
	got, err := tr.Translate(context.Background(), "Slow provider timeout source.")
	elapsed := time.Since(started)
	if err != nil || got != "这是快速备用提供方的中文译文。" {
		t.Fatalf("Translate = %q, err=%v", got, err)
	}
	if slowCalls.Load() != 1 {
		t.Fatalf("timed-out provider retried: calls=%d, want 1", slowCalls.Load())
	}
	if fastCalls.Load() != 1 {
		t.Fatalf("fallback calls = %d, want 1", fastCalls.Load())
	}
	if elapsed < 800*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("elapsed = %v, want near provider timeout without retry", elapsed)
	}
	metrics := tr.Metrics()
	if metrics.FailureClasses[errClassTimeout] != 1 {
		t.Fatalf("timeout failure class metrics = %#v", metrics)
	}
}

func TestTransientErrorsRetryOnSameProvider(t *testing.T) {
	t.Run("server error and 408", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeTranslationJSON(w, "重试后成功的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 2, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		var delays []time.Duration
		tr.engine.sleep = func(ctx context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			return ctx.Err()
		}
		got, err := tr.Translate(context.Background(), "Retryable server error source.")
		if err != nil || got != "重试后成功的中文译文。" {
			t.Fatalf("Translate = %q, err=%v", got, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
		if len(delays) != 1 || delays[0] < 200*time.Millisecond || delays[0] > 500*time.Millisecond {
			t.Fatalf("backoff delay = %v, want 200-500ms", delays)
		}
		metrics := tr.Metrics()
		if metrics.Attempts != 2 || metrics.Successes != 1 || metrics.Failures != 1 {
			t.Fatalf("metrics = %#v", metrics)
		}
	})

	t.Run("network error", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				if hijacker, ok := w.(http.Hijacker); ok {
					if conn, _, err := hijacker.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			writeTranslationJSON(w, "网络重试成功的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 2, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		got, err := tr.Translate(context.Background(), "Network retry source.")
		if err != nil || got != "网络重试成功的中文译文。" {
			t.Fatalf("Translate = %q, err=%v", got, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("network retry calls = %d, want 2", calls.Load())
		}
	})

	t.Run("validation retry uses explicit prompt", func(t *testing.T) {
		var calls atomic.Int32
		var mu sync.Mutex
		var users []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, user := decodeTranslationRequest(r)
			mu.Lock()
			users = append(users, user)
			mu.Unlock()
			if calls.Add(1) == 1 {
				writeTranslationJSON(w, "Validation retry source. This sentence is long enough that an English echo must be rejected.")
				return
			}
			writeTranslationJSON(w, "校验重试成功的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 2, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		got, err := tr.Translate(context.Background(), "Validation retry source. This sentence is long enough that an English echo must be rejected.")
		if err != nil || got != "校验重试成功的中文译文。" {
			t.Fatalf("Translate = %q, err=%v", got, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("validation retry calls = %d, want 2", calls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(users) != 2 || !strings.Contains(users[0], sourceDataStart) || !strings.Contains(users[0], sourceDataEnd) ||
			!strings.Contains(users[0], "Validation retry source. This sentence is long enough that an English echo must be rejected.") ||
			!strings.Contains(users[1], "把下面这段内容翻译成中文") || !strings.Contains(users[1], sourceDataStart) ||
			!strings.Contains(users[1], sourceDataEnd) || !strings.Contains(users[1], "Validation retry source.") {
			t.Fatalf("validation retry prompts = %#v", users)
		}
	})
}

func TestInvalidOutputFailureDoesNotCooldownProvider(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		// Echo the English source: a validation failure (not_chinese), which is
		// a content problem and must not put the provider into cooldown.
		_, user := decodeTranslationRequest(r)
		start := strings.Index(user, sourceDataStart+"\n")
		end := strings.Index(user, "\n"+sourceDataEnd)
		if start >= 0 && end >= start {
			user = user[start+len(sourceDataStart)+1 : end]
		}
		writeTranslationJSON(w, user)
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 1, 0)},
		[]provider.Group{testGroup("g", true, "p")},
	)
	tr := fastFallbackTranslator(store)
	const source = "This English sentence is long enough that echoing it back must be rejected."
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := tr.Translate(context.Background(), source); !errors.Is(err, ErrAllProvidersFailed) {
			t.Fatalf("attempt %d Translate err = %v, want all_providers_failed", attempt, err)
		}
		if until, ok := tr.engine.cooldownUntil("p"); ok {
			t.Fatalf("attempt %d wrote cooldown until %v after invalid_output", attempt, until)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want 2 (second request must retry immediately)", calls.Load())
	}
	if skips := tr.Metrics().CooldownSkips; skips != 0 {
		t.Fatalf("cooldown skips = %d, want 0", skips)
	}
	if classes := tr.Metrics().FailureClasses; classes[errClassInvalidOutput] != 2 {
		t.Fatalf("invalid_output failures = %d, want 2 (%v)", classes[errClassInvalidOutput], classes)
	}
}

func TestRateLimitRetryAfterCooldownSkipAndRecovery(t *testing.T) {
	t.Run("retry after honors header and success clears cooldown", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			writeTranslationJSON(w, "限流重试成功的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 2, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		var delays []time.Duration
		tr.engine.sleep = func(ctx context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			return ctx.Err()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		got, err := tr.Translate(ctx, "Rate limit retry source.")
		if err != nil || got != "限流重试成功的中文译文。" {
			t.Fatalf("Translate = %q, err=%v", got, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
		if len(delays) != 1 || delays[0] != time.Second {
			t.Fatalf("429 retry delay = %v, want Retry-After 1s", delays)
		}
		if _, cooling := tr.engine.cooldownUntil("p"); cooling {
			t.Fatal("successful retry left provider in cooldown")
		}
	})

	t.Run("cooldown skip with healthy provider and clamp retry-after", func(t *testing.T) {
		now := time.Now()
		var aCalls, bCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			model, _ := decodeTranslationRequest(r)
			if model == "a" {
				aCalls.Add(1)
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			bCalls.Add(1)
			writeTranslationJSON(w, "备用健康提供方的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{
				testProviderInput("a", "A Provider", "a", base, "key-a", 1, 0),
				testProviderInput("b", "B Provider", "b", base, "key-b", 0, 0),
			},
			[]provider.Group{testGroup("g", true, "a", "b")},
		)
		tr := fastFallbackTranslator(store)
		tr.engine.now = func() time.Time { return now }
		for index, source := range []string{"Cooldown source one.", "Cooldown source two."} {
			got, err := tr.Translate(context.Background(), source)
			if err != nil || got != "备用健康提供方的中文译文。" {
				t.Fatalf("call %d = %q, err=%v", index, got, err)
			}
		}
		if aCalls.Load() != 1 || bCalls.Load() != 2 {
			t.Fatalf("calls a=%d b=%d, want a=1 b=2 (cooling provider skipped)", aCalls.Load(), bCalls.Load())
		}
		until, ok := tr.engine.cooldownUntil("a")
		if !ok || !until.Equal(now.Add(30*time.Second)) {
			t.Fatalf("429 cooldown until = %v ok=%v, want now+30s", until, ok)
		}
		if got := tr.Metrics().CooldownSkips; got != 1 {
			t.Fatalf("cooldown skips = %d, want 1", got)
		}
	})

	t.Run("retry-after max clamp", func(t *testing.T) {
		now := time.Now()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 1, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		tr.engine.now = func() time.Time { return now }
		if _, err := tr.Translate(context.Background(), "Rate limit clamp source."); !errors.Is(err, ErrAllProvidersFailed) {
			t.Fatalf("Translate err = %v, want all_providers_failed", err)
		}
		until, ok := tr.engine.cooldownUntil("p")
		if !ok || !until.Equal(now.Add(300*time.Second)) {
			t.Fatalf("429 max clamp until = %v ok=%v, want now+300s", until, ok)
		}
	})

	t.Run("all cooling falls back in order and success recovers", func(t *testing.T) {
		now := time.Now()
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeTranslationJSON(w, "冷却后恢复的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 2, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		tr.engine.now = func() time.Time { return now }
		if _, err := tr.Translate(context.Background(), "All cooling first source."); !errors.Is(err, ErrAllProvidersFailed) {
			t.Fatalf("first Translate err = %v, want all_providers_failed", err)
		}
		if until, ok := tr.engine.cooldownUntil("p"); !ok || !until.Equal(now.Add(time.Minute)) {
			t.Fatalf("401 cooldown = %v ok=%v, want now+60s", until, ok)
		}
		got, err := tr.Translate(context.Background(), "All cooling second source.")
		if err != nil || got != "冷却后恢复的中文译文。" {
			t.Fatalf("fallback Translate = %q, err=%v", got, err)
		}
		if _, ok := tr.engine.cooldownUntil("p"); ok {
			t.Fatal("success during all-cooling fallback did not clear cooldown")
		}
		got, err = tr.Translate(context.Background(), "All cooling third source.")
		if err != nil || got != "冷却后恢复的中文译文。" {
			t.Fatalf("recovered Translate = %q, err=%v", got, err)
		}
		if calls.Load() != 3 {
			t.Fatalf("calls = %d, want 3", calls.Load())
		}
		if got := tr.Metrics().CooldownSkips; got != 0 {
			t.Fatalf("all-cooling fallback counted skipped cooldown: %d", got)
		}
	})
}

func TestRateLimitRetryAfterRespectsRemainingBudget(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		if model == "a" {
			aCalls.Add(1)
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		bCalls.Add(1)
		writeTranslationJSON(w, "预算内切到备用提供方的中文译文。")
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{
			testProviderInput("a", "A Provider", "a", base, "key-a", 2, 0),
			testProviderInput("b", "B Provider", "b", base, "key-b", 0, 0),
		},
		[]provider.Group{testGroup("g", true, "a", "b")},
	)
	tr := fastFallbackTranslator(store)
	var sleeps atomic.Int32
	tr.engine.sleep = func(ctx context.Context, _ time.Duration) error {
		sleeps.Add(1)
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	started := time.Now()
	got, err := tr.Translate(ctx, "Rate limit budget source.")
	if err != nil || got != "预算内切到备用提供方的中文译文。" {
		t.Fatalf("Translate = %q, err=%v", got, err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("retry-after ignored remaining budget: %v", elapsed)
	}
	if aCalls.Load() != 1 || bCalls.Load() != 1 || sleeps.Load() != 0 {
		t.Fatalf("calls a=%d b=%d sleeps=%d, want 1/1/0", aCalls.Load(), bCalls.Load(), sleeps.Load())
	}
	if got := tr.Metrics().FailureClasses[errClassRateLimited]; got != 1 {
		t.Fatalf("rate limit failure metrics = %d", got)
	}
}

func TestEmptyEnabledProviderChainFailsSanitized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("no provider should be called for an empty chain")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	disabled := testProviderInput("p", "Provider P", "m", base, "key-p", 0, 0)
	disabled.Enabled = false
	saveProviderConfig(t, store,
		[]provider.ProviderInput{disabled},
		[]provider.Group{
			testGroup("disabled-group", false, "p"),
			testGroup("empty-group", true),
		},
	)
	tr := fastFallbackTranslator(store)
	_, err := tr.Translate(context.Background(), "Empty chain source.")
	if !errors.Is(err, ErrAllProvidersFailed) || !strings.Contains(err.Error(), "no enabled providers configured") {
		t.Fatalf("err = %v, want all_providers_failed empty chain", err)
	}
	if tr.Metrics().Attempts != 0 {
		t.Fatalf("empty chain attempts = %d", tr.Metrics().Attempts)
	}
}

func TestAllProvidersFailedSanitizedAndTraceMetrics(t *testing.T) {
	const keyA = "secret-provider-key-aaa-111"
	const keyB = "secret-provider-key-bbb-222"
	const source = "Confidential source sentence must not enter trace."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		if model == "a" {
			w.Header().Set("X-Debug", keyA)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"` + keyA + ` upstream failed"}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"` + keyB + ` unauthorized"}`))
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{
			testProviderInput("a", "A Provider", "a", base, keyA, 2, 0),
			testProviderInput("b", "B Provider", "b", base, keyB, 2, 0),
		},
		[]provider.Group{testGroup("g", true, "a", "b")},
	)
	tr := fastFallbackTranslator(store)
	t.Setenv(logging.LevelEnv, "debug")
	t.Setenv(logging.FormatEnv, "json")
	var logs bytes.Buffer
	previousLogger := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previousLogger) })
	traceStore := trace.NewStore(10, 50)
	traceID := traceStore.Start()
	ctx := traceStore.ToContext(context.Background(), traceID)
	_, err := tr.Translate(ctx, source)
	if !errors.Is(err, ErrAllProvidersFailed) || !strings.Contains(err.Error(), "all_providers_failed") {
		t.Fatalf("Translate err = %v, want all_providers_failed", err)
	}
	for _, forbidden := range []string{keyA, keyB, source, server.URL} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("all_providers_failed leaked %q: %s", forbidden, err)
		}
	}
	if !strings.Contains(err.Error(), "provider=a") || !strings.Contains(err.Error(), "provider=b") {
		t.Fatalf("all_providers_failed summary lacks provider ids: %s", err)
	}
	for _, want := range []string{
		"error_class=server_error error_detail=http_status=503",
		"error_class=auth error_detail=http_status=401",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("all_providers_failed summary missing %q: %s", want, err)
		}
	}
	events, ok := traceStore.Snapshot(traceID)
	if !ok || len(events) < 4 {
		t.Fatalf("trace events = %#v ok=%v", events, ok)
	}
	attemptEvents := 0
	for _, event := range events {
		if event.Stage != "translate" || !strings.Contains(event.Detail, "group_id=") {
			continue
		}
		attemptEvents++
		for _, field := range []string{"group_id=", "group_name=", "provider_id=", "provider_name=", "provider_revision=", "chain_index=", "attempt=", "error_class=", "error_detail=", "duration_ms=", "outcome=", "fallback=", "selected=", "unit=", "unit_code="} {
			if !strings.Contains(event.Detail, field) {
				t.Fatalf("trace event missing %s: %s", field, event.Detail)
			}
		}
		if !strings.Contains(event.Detail, "error_detail=http_status=503") && !strings.Contains(event.Detail, "error_detail=http_status=401") {
			t.Fatalf("attempt trace has unexpected error_detail: %s", event.Detail)
		}
		for _, forbidden := range []string{keyA, keyB, source, server.URL} {
			if strings.Contains(event.Detail, forbidden) {
				t.Fatalf("trace leaked %q: %s", forbidden, event.Detail)
			}
		}
	}
	logText := logs.String()
	if !strings.Contains(logText, `"unit":`) {
		t.Fatalf("legacy unit field missing from structured diagnostics: %s", logText)
	}
	if !strings.Contains(logText, `"unit_code":0`) && !strings.Contains(logText, `"unit_code":4`) {
		t.Fatalf("numeric unit_code missing from structured diagnostics: %s", logText)
	}
	if attemptEvents != 3 {
		t.Fatalf("attempt trace events = %d, want 3 (a retried once + b)", attemptEvents)
	}
	metrics := tr.Metrics()
	if metrics.Attempts != 3 || metrics.Successes != 0 || metrics.Failures != 3 || metrics.Fallbacks != 1 {
		t.Fatalf("metrics = %#v", metrics)
	}
	if metrics.FailureClasses[errClassServer] != 2 || metrics.FailureClasses[errClassAuth] != 1 {
		t.Fatalf("failure classes = %#v", metrics.FailureClasses)
	}
	allowed := map[string]bool{}
	for _, class := range FailureClasses() {
		allowed[class] = true
	}
	for class := range metrics.FailureClasses {
		if !allowed[class] {
			t.Fatalf("unbounded failure class label %q", class)
		}
	}
	logText = logs.String()
	for _, want := range []string{
		`"msg":"translate attempt failed"`,
		`"provider_revision"`,
		`"chain_index"`,
		`"selected":false`,
		`"error_detail":"http_status=503"`,
		`"error_detail":"http_status=401"`,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("translate log missing %q: %s", want, logText)
		}
	}
	for _, forbidden := range []string{keyA, keyB, source, server.URL} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("translate log leaked %q: %s", forbidden, logText)
		}
	}
}

func TestProviderReorderRefreshesObservableChain(t *testing.T) {
	var mu sync.Mutex
	var order []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		mu.Lock()
		order = append(order, model)
		mu.Unlock()
		if model == "p1" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		writeTranslationJSON(w, "这是 p2 提供方的中文译文。")
	}))
	defer server.Close()
	store := newProviderStore(t)
	inputs := []provider.ProviderInput{
		testProviderInput("p1", "Provider One", "p1", server.URL, "key-one", 1, 0),
		testProviderInput("p2", "Provider Two", "p2", server.URL, "key-two", 1, 0),
	}
	saveProviderConfig(t, store, inputs, []provider.Group{testGroup("g", true, "p1", "p2")})
	tr := fastFallbackTranslator(store)
	traceStore := trace.NewStore(10, 50)
	firstTrace := traceStore.Start()
	firstCtx := traceStore.ToContext(context.Background(), firstTrace)
	if got, err := tr.Translate(firstCtx, "first source"); err != nil || got != "这是 p2 提供方的中文译文。" {
		t.Fatalf("first Translate = %q, err=%v", got, err)
	}
	firstRevision := store.Snapshot().Revision()
	saveProviderConfig(t, store, inputs, []provider.Group{testGroup("g", true, "p2", "p1")})
	if store.Snapshot().Revision() <= firstRevision {
		t.Fatalf("provider revision did not advance: before=%d after=%d", firstRevision, store.Snapshot().Revision())
	}
	secondTrace := traceStore.Start()
	secondCtx := traceStore.ToContext(context.Background(), secondTrace)
	if got, err := tr.Translate(secondCtx, "second source"); err != nil || got != "这是 p2 提供方的中文译文。" {
		t.Fatalf("second Translate = %q, err=%v", got, err)
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) < 3 || gotOrder[2] != "p2" {
		t.Fatalf("request order = %v, want reordered request to start with p2", gotOrder)
	}
	events, ok := traceStore.Snapshot(secondTrace)
	if !ok {
		t.Fatal("missing second translation trace")
	}
	var attempt, winner bool
	for _, event := range events {
		if event.Stage != "translate" {
			continue
		}
		if strings.Contains(event.Detail, "provider_id=p2") && strings.Contains(event.Detail, "provider_revision=") && strings.Contains(event.Detail, "chain_index=0") && strings.Contains(event.Detail, "selected=true") {
			attempt = true
		}
		if strings.Contains(event.Detail, "winner ") && strings.Contains(event.Detail, "provider_id=p2") && strings.Contains(event.Detail, "provider_revision=") && strings.Contains(event.Detail, "chain_index=0") && strings.Contains(event.Detail, "selected=true") {
			winner = true
		}
	}
	if !attempt || !winner {
		t.Fatalf("second trace missing selected p2 attempt/winner: %#v", events)
	}
}

func TestClassifyAttemptDetails(t *testing.T) {
	engine := &providerEngine{}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name       string
		parent     context.Context
		attemptErr error
		err        error
		wantClass  string
		wantDetail string
	}{
		{"parent canceled", canceled, nil, errors.New("SECRET-RAW"), errClassCanceled, "canceled"},
		{"attempt deadline", context.Background(), context.DeadlineExceeded, nil, errClassTimeout, "timeout"},
		{"attempt canceled", context.Background(), context.Canceled, nil, errClassCanceled, "canceled"},
		{"http status", context.Background(), nil, &httpStatusError{status: http.StatusServiceUnavailable}, errClassServer, "http_status=503"},
		{"http rate limited", context.Background(), nil, &httpStatusError{status: http.StatusTooManyRequests}, errClassRateLimited, "http_status=429"},
		{"validation code", context.Background(), nil, &outputValidationError{reason: "empty translation"}, errClassInvalidOutput, "validation=empty_translation"},
		{"validation explicit code", context.Background(), nil, &outputValidationError{reason: "invalid url placeholder", code: validationCodeDuplicateURL}, errClassInvalidOutput, "validation=duplicate_url_placeholder"},
		{"invalid response", context.Background(), nil, &invalidResponseError{}, errClassInvalidResponse, "invalid_response"},
		{"deadline", context.Background(), nil, context.DeadlineExceeded, errClassTimeout, "timeout"},
		{"canceled", context.Background(), nil, context.Canceled, errClassCanceled, "canceled"},
		{"network timeout", context.Background(), nil, &net.DNSError{IsTimeout: true, Name: "SECRET-NET"}, errClassTimeout, "timeout"},
		{"network", context.Background(), nil, &net.DNSError{Name: "SECRET-NET"}, errClassNetwork, "network"},
		{"other", context.Background(), nil, errors.New("SECRET-RAW"), errClassOther, "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure := engine.classifyAttempt(tc.parent, tc.attemptErr, tc.err)
			if failure.class != tc.wantClass || failure.detail != tc.wantDetail {
				t.Fatalf("classifyAttempt = (%q, %q), want (%q, %q)", failure.class, failure.detail, tc.wantClass, tc.wantDetail)
			}
			if strings.Contains(failure.detail, "SECRET") {
				t.Fatalf("detail leaked raw error: %q", failure.detail)
			}
		})
	}
}

func TestFailedSummaryIncludesErrorDetail(t *testing.T) {
	engine := &providerEngine{}
	summary := engine.failedSummary([]providerRunSummary{{
		groupID: "g", groupName: "Group", providerID: "p", providerName: "Provider",
		attempts: 2, lastClass: errClassServer, lastDetail: "http_status=503",
	}})
	for _, want := range []string{
		"group=g/Group", "provider=p/Provider", "attempts=2",
		"error_class=server_error", "error_detail=http_status=503",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("failedSummary missing %q: %s", want, summary)
		}
	}
}

func TestValidationAttemptDetailLoggedAndTraced(t *testing.T) {
	const (
		source = "SECRET-SOURCE English sentence to translate."
		reply  = "SECRET-OUTPUT English sentence."
		key    = "sk-validation-detail-secret"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, reply)
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, key, 1, 0)},
		[]provider.Group{testGroup("g", true, "p")},
	)
	tr := fastFallbackTranslator(store)
	t.Setenv(logging.LevelEnv, "debug")
	t.Setenv(logging.FormatEnv, "json")
	var logs bytes.Buffer
	previousLogger := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previousLogger) })
	traceStore := trace.NewStore(10, 50)
	traceID := traceStore.Start()
	ctx := traceStore.ToContext(context.Background(), traceID)
	_, err := tr.Translate(ctx, source)
	if !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("Translate err = %v, want all providers failed", err)
	}
	for _, want := range []string{"error_class=invalid_output", "error_detail=validation=not_chinese"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error summary missing %q: %s", want, err)
		}
	}
	events, _ := traceStore.Snapshot(traceID)
	detailFound, rejectedFound := false, false
	for _, event := range events {
		if strings.Contains(event.Detail, "error_detail=validation=not_chinese") {
			detailFound = true
		}
		if strings.Contains(event.Detail, "output_rejected code=not_chinese") {
			rejectedFound = true
		}
	}
	if !detailFound || !rejectedFound {
		t.Fatalf("trace missing validation detail/rejected event: %#v", events)
	}
	logText := logs.String()
	for _, want := range []string{
		`"error_detail":"validation=not_chinese"`,
		`"msg":"translate output rejected"`,
		`"code":"not_chinese"`,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("logs missing %q: %s", want, logText)
		}
	}
	for _, forbidden := range []string{source, reply, key, server.URL} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("logs leaked %q: %s", forbidden, logText)
		}
		encoded := fmt.Sprint(events)
		if strings.Contains(encoded, forbidden) {
			t.Fatalf("trace leaked %q: %s", forbidden, encoded)
		}
	}
}

func TestContextCancelAndDeadlineStopProviders(t *testing.T) {
	t.Run("pre-canceled context makes no requests", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			writeTranslationJSON(w, "不应被调用的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "m", base, "key-p", 0, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := tr.Translate(ctx, "Pre-canceled source."); !errors.Is(err, context.Canceled) {
			t.Fatalf("Translate err = %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("pre-canceled translate made %d HTTP calls", calls.Load())
		}
	})

	t.Run("deadline stops before next provider", func(t *testing.T) {
		var slowCalls, fastCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			model, _ := decodeTranslationRequest(r)
			if model == "slow" {
				slowCalls.Add(1)
				<-r.Context().Done()
				return
			}
			fastCalls.Add(1)
			writeTranslationJSON(w, "不应在超时后调用的中文译文。")
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{
				testProviderInput("slow", "Slow Provider", "slow", base, "key-slow", 2, 5000),
				testProviderInput("fast", "Fast Provider", "fast", base, "key-fast", 0, 0),
			},
			[]provider.Group{testGroup("g", true, "slow", "fast")},
		)
		tr := fastFallbackTranslator(store)
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := tr.Translate(ctx, "Deadline stops chain source.")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Translate err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("deadline Translate took %v", elapsed)
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		for {
			tr.mu.Lock()
			pending := len(tr.pending)
			tr.mu.Unlock()
			if pending == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("deadline translation left pending calls: %d", pending)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if slowCalls.Load() != 1 || fastCalls.Load() != 0 {
			t.Fatalf("calls slow=%d fast=%d, want slow=1 fast=0", slowCalls.Load(), fastCalls.Load())
		}
	})
}

func TestRevisionChangeClearsCachePendingAndCooldown(t *testing.T) {
	t.Run("cache and cooldown invalidate on revision", func(t *testing.T) {
		var mu sync.Mutex
		calls := map[string]int{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			model, _ := decodeTranslationRequest(r)
			mu.Lock()
			calls[model]++
			mu.Unlock()
			switch model {
			case "v1":
				writeTranslationJSON(w, "第一版中文译文。")
			case "v2":
				writeTranslationJSON(w, "第二版中文译文。")
			default:
				writeTranslationJSON(w, "其他版本的中文译文。")
			}
		}))
		defer server.Close()
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "v1", base, "key-p", 0, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		const source = "Revision cache source."
		got, err := tr.Translate(context.Background(), source)
		if err != nil || got != "第一版中文译文。" {
			t.Fatalf("first Translate = %q, err=%v", got, err)
		}
		if got, err = tr.Translate(context.Background(), source); err != nil || got != "第一版中文译文。" {
			t.Fatalf("cached Translate = %q, err=%v", got, err)
		}
		mu.Lock()
		v1Calls := calls["v1"]
		mu.Unlock()
		if v1Calls != 1 {
			t.Fatalf("cache miss before revision: v1 calls=%d", v1Calls)
		}
		input := testProviderInput("p", "Provider P", "v2", base, "key-p", 0, 0)
		saveProviderConfig(t, store, []provider.ProviderInput{input}, []provider.Group{testGroup("g", true, "p")})
		got, err = tr.Translate(context.Background(), source)
		if err != nil || got != "第二版中文译文。" {
			t.Fatalf("revision Translate = %q, err=%v", got, err)
		}
		if got, err = tr.Translate(context.Background(), source); err != nil || got != "第二版中文译文。" {
			t.Fatalf("revision cached Translate = %q, err=%v", got, err)
		}
		mu.Lock()
		v2Calls := calls["v2"]
		mu.Unlock()
		if v2Calls != 1 {
			t.Fatalf("v2 calls = %d, want 1 (cache cleared and repopulated)", v2Calls)
		}

		// A provider failure cools down, but a new revision clears it.
		cooldownStore := newProviderStore(t)
		cooldownServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			model, _ := decodeTranslationRequest(r)
			if model == "old" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeTranslationJSON(w, "修订恢复后的中文译文。")
		}))
		defer cooldownServer.Close()
		cooldownBase := cooldownServer.URL + "/v1"
		saveProviderConfig(t, cooldownStore,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "old", cooldownBase, "key-p", 1, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		ctr := fastFallbackTranslator(cooldownStore)
		if _, err := ctr.Translate(context.Background(), "Cooldown revision source one."); !errors.Is(err, ErrAllProvidersFailed) {
			t.Fatalf("cooldown Translate err = %v", err)
		}
		if _, ok := ctr.engine.cooldownUntil("p"); !ok {
			t.Fatal("401 did not set cooldown before revision")
		}
		saveProviderConfig(t, cooldownStore,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "new", cooldownBase, "key-p", 1, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		if rev := ctr.Revision(); rev == 0 {
			t.Fatal("Revision did not advance")
		}
		if _, ok := ctr.engine.cooldownUntil("p"); ok {
			t.Fatal("revision change did not clear cooldown")
		}
		got, err = ctr.Translate(context.Background(), "Cooldown revision source two.")
		if err != nil || got != "修订恢复后的中文译文。" {
			t.Fatalf("post-revision Translate = %q, err=%v", got, err)
		}
	})

	t.Run("pending call does not survive revision", func(t *testing.T) {
		var oldCalls, newCalls atomic.Int32
		started := make(chan struct{}, 1)
		var releaseOnce sync.Once
		release := make(chan struct{})
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			model, _ := decodeTranslationRequest(r)
			if model == "old" {
				oldCalls.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				writeTranslationJSON(w, "旧版本中文译文。")
				return
			}
			newCalls.Add(1)
			writeTranslationJSON(w, "新版本中文译文。")
		}))
		defer server.Close()
		t.Cleanup(unblock)
		base := server.URL + "/v1"
		store := newProviderStore(t)
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "old", base, "key-p", 0, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		tr := fastFallbackTranslator(store)
		const source = "Pending revision source."
		oldDone := make(chan error, 1)
		go func() {
			_, err := tr.Translate(context.Background(), source)
			oldDone <- err
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("old provider request did not start")
		}
		saveProviderConfig(t, store,
			[]provider.ProviderInput{testProviderInput("p", "Provider P", "new", base, "key-p", 0, 0)},
			[]provider.Group{testGroup("g", true, "p")},
		)
		got, err := tr.Translate(context.Background(), source)
		if err != nil || got != "新版本中文译文。" {
			t.Fatalf("new revision Translate = %q, err=%v", got, err)
		}
		unblock()
		select {
		case <-oldDone:
		case <-time.After(3 * time.Second):
			t.Fatal("stale pending translation did not finish after revision")
		}
		if got, err = tr.Translate(context.Background(), source); err != nil || got != "新版本中文译文。" {
			t.Fatalf("final cached Translate = %q, err=%v", got, err)
		}
		if oldCalls.Load() != 1 || newCalls.Load() != 1 {
			t.Fatalf("calls old=%d new=%d, want 1/1", oldCalls.Load(), newCalls.Load())
		}
	})
}

func TestPendingTranslationRetriesNewRevisionWithoutAnotherRequest(t *testing.T) {
	const source = "Pending revision retry source."
	const oldOutput = "旧版本中文译文。"
	const newOutput = "新版本中文译文。"
	var oldCalls, newCalls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		if model == "old" {
			oldCalls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			writeTranslationJSON(w, oldOutput)
			return
		}
		newCalls.Add(1)
		writeTranslationJSON(w, newOutput)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{testProviderInput("p", "Provider P", "old", server.URL+"/v1", "key-p", 0, 0)},
		[]provider.Group{testGroup("g", true, "p")},
	)
	tr := fastFallbackTranslator(store)
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		text, err := tr.Translate(context.Background(), source)
		done <- result{text: text, err: err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("old pending translation did not start")
	}
	// Save a new revision without starting another Translate or calling Revision.
	saveProviderConfig(t, store,
		[]provider.ProviderInput{testProviderInput("p", "Provider P", "new", server.URL+"/v1", "key-p", 0, 0)},
		[]provider.Group{testGroup("g", true, "p")},
	)
	unblock()
	select {
	case got := <-done:
		if got.err != nil || got.text != newOutput {
			t.Fatalf("old pending waiter = %q, err=%v; want retried new revision %q", got.text, got.err, newOutput)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old pending waiter did not retry new revision")
	}
	if oldCalls.Load() != 1 || newCalls.Load() != 1 {
		t.Fatalf("provider calls old=%d new=%d, want 1/1", oldCalls.Load(), newCalls.Load())
	}
	if got, err := tr.Translate(context.Background(), source); err != nil || got != newOutput {
		t.Fatalf("cached new revision = %q, err=%v", got, err)
	}
	if newCalls.Load() != 1 {
		t.Fatalf("new revision cache miss: calls=%d", newCalls.Load())
	}
}

func TestConcurrentFallbackRace(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		if model == "a" {
			aCalls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		bCalls.Add(1)
		writeTranslationJSON(w, "并发回退成功的中文译文。")
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{
			testProviderInput("a", "A Provider", "a", base, "key-a", 0, 0),
			testProviderInput("b", "B Provider", "b", base, "key-b", 0, 0),
		},
		[]provider.Group{testGroup("g", true, "a", "b")},
	)
	tr := fastFallbackTranslator(store)
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			source := fmt.Sprintf("Concurrent fallback source %d.", index)
			got, err := tr.Translate(context.Background(), source)
			if err != nil || got != "并发回退成功的中文译文。" {
				errs <- fmt.Errorf("worker %d = %q, err=%v", index, got, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if bCalls.Load() != workers {
		t.Fatalf("fallback provider calls = %d, want %d", bCalls.Load(), workers)
	}
	if aCalls.Load() == 0 {
		t.Fatal("primary provider was never called")
	}
	metrics := tr.Metrics()
	if metrics.Successes != workers {
		t.Fatalf("successes = %d, want %d", metrics.Successes, workers)
	}
}

func TestLegacyEnvSingleProvider(t *testing.T) {
	var calls atomic.Int32
	var mu sync.Mutex
	var model, auth, path, accept, origin, xOrigin string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelValue, _ := decodeTranslationRequest(r)
		mu.Lock()
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		accept = r.Header.Get("Accept")
		origin = r.Header.Get("Origin")
		xOrigin = r.Header.Get("X-Origin")
		model = modelValue
		mu.Unlock()
		calls.Add(1)
		writeTranslationJSON(w, "legacy 环境单提供方中文译文。")
	}))
	defer server.Close()
	t.Setenv("PROVIDER_STORE_PATH", filepath.Join(t.TempDir(), "providers.json"))
	t.Setenv("PROVIDER_CONFIG_KEY", testStoreKey())
	t.Setenv("ALLOW_PRIVATE_AI_BASE", "1")
	t.Setenv("TRANSLATE_BASE", server.URL+"/v1")
	t.Setenv("TRANSLATE_KEY", "legacy-test-key")
	t.Setenv("TRANSLATE_MODEL", "legacy-model")
	t.Setenv("TRANSLATE_TIMEOUT", "2000")
	store, err := provider.OpenFromEnv()
	if err != nil {
		t.Fatalf("provider.OpenFromEnv: %v", err)
	}
	if store.Snapshot().Source() != provider.SourceLegacyEnv {
		t.Fatalf("source = %s, want legacy_env", store.Snapshot().Source())
	}
	tr := fastFallbackTranslator(store)
	got, err := tr.Translate(context.Background(), "Legacy env source text.")
	if err != nil || got != "legacy 环境单提供方中文译文。" {
		t.Fatalf("Translate = %q, err=%v", got, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("legacy env calls = %d, want 1", calls.Load())
	}
	mu.Lock()
	gotPath, gotAuth, gotModel := path, auth, model
	gotAccept, gotOrigin, gotXOrigin := accept, origin, xOrigin
	mu.Unlock()
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer legacy-test-key" || gotModel != "legacy-model" {
		t.Fatalf("legacy request path=%q auth=%q model=%q", gotPath, gotAuth, gotModel)
	}
	if gotAccept != "application/json" || gotOrigin != "" || gotXOrigin != "" {
		t.Fatalf("legacy request headers: Accept=%q Origin=%q X-Origin=%q", gotAccept, gotOrigin, gotXOrigin)
	}
}
