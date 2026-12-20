package translate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/provider"
)

func TestChainTesterFallsBackAcrossGroupsSanitizesAndIsolatesProduction(t *testing.T) {
	const keyOne = "chain-secret-key-one"
	const keyTwo = "chain-secret-key-two"
	const upstreamBody = "upstream-secret-body-marker"
	const source = "Chain tester source sentence."
	var mu sync.Mutex
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model, _ := decodeTranslationRequest(r)
		mu.Lock()
		calls[model]++
		mu.Unlock()
		if model == "first" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"` + upstreamBody + ` ` + keyOne + `"}`))
			return
		}
		writeTranslationJSON(w, "链路测试中文译文 "+keyTwo)
	}))
	defer server.Close()
	base := server.URL + "/v1"
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{
			testProviderInput("p1", "Provider One", "first", base, keyOne, 2, 0),
			testProviderInput("p2", "Provider Two", "second", base, keyTwo, 0, 0),
		},
		[]provider.Group{
			testGroup("g1", true, "p1"),
			testGroup("g2", true, "p2"),
		},
	)

	result, err := TestChain(context.Background(), store.Snapshot(), source)
	if err != nil {
		t.Fatalf("TestChain: %v", err)
	}
	if !result.OK || result.ProviderID != "p2" || result.ProviderName != "Provider Two" ||
		result.GroupID != "g2" || result.GroupName != "g2" ||
		result.Category != "ok" || result.Code != "OK" ||
		result.LatencyMS < 0 || !strings.Contains(result.Output, "链路测试中文译文") {
		t.Fatalf("result = %#v", result)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %#v, want 2", result.Attempts)
	}
	first, second := result.Attempts[0], result.Attempts[1]
	if first.GroupID != "g1" || first.ProviderID != "p1" || first.OK ||
		first.Category != "auth" || first.ErrorClass != errClassAuth || first.LatencyMS < 0 {
		t.Fatalf("first attempt = %#v", first)
	}
	if second.GroupID != "g2" || second.ProviderID != "p2" || !second.OK ||
		second.Category != "ok" || second.ErrorClass != "" || second.LatencyMS < 0 {
		t.Fatalf("second attempt = %#v", second)
	}
	for _, forbidden := range []string{keyOne, keyTwo, upstreamBody, source, server.URL} {
		if strings.Contains(result.Output, forbidden) {
			t.Fatalf("result output leaked %q: %q", forbidden, result.Output)
		}
		for _, attempt := range result.Attempts {
			combined := attempt.GroupID + attempt.GroupName + attempt.ProviderID + attempt.ProviderName + attempt.Category + attempt.ErrorClass
			if strings.Contains(combined, forbidden) {
				t.Fatalf("attempt leaked %q: %#v", forbidden, attempt)
			}
		}
	}

	// A chain test must not populate the production cache or cooldown state.
	production := New(Config{Providers: store})
	if _, err := production.Translate(context.Background(), source); err != nil {
		t.Fatalf("production Translate: %v", err)
	}
	result, err = TestChain(context.Background(), store.Snapshot(), source)
	if err != nil || !result.OK {
		t.Fatalf("second TestChain = %#v, err=%v", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls["first"] != 3 || calls["second"] != 3 {
		t.Fatalf("provider calls = %v, want isolated chain tests on every call (3/3)", calls)
	}
}

func TestChainTesterIncludesRetryAttempts(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeTranslationJSON(w, "重试后的中文译文。")
	}))
	defer server.Close()
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{testProviderInput("p", "Provider P", "retry", server.URL+"/v1", "key-p", 2, 0)},
		[]provider.Group{testGroup("g", true, "p")},
	)
	result, err := TestChain(context.Background(), store.Snapshot(), "Chain retry source.")
	if err != nil || !result.OK {
		t.Fatalf("TestChain = %#v, err=%v", result, err)
	}
	if calls != 2 || len(result.Attempts) != 2 {
		t.Fatalf("calls=%d attempts=%#v, want retry attempt recorded", calls, result.Attempts)
	}
	if result.Attempts[0].OK || result.Attempts[0].ErrorClass != errClassServer ||
		result.Attempts[0].Category != "http_error" {
		t.Fatalf("failed retry attempt = %#v", result.Attempts[0])
	}
	if !result.Attempts[1].OK || result.Attempts[1].Category != "ok" {
		t.Fatalf("successful retry attempt = %#v", result.Attempts[1])
	}
}

func TestChainTesterContextDeadlineReturnsError(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	store := newProviderStore(t)
	saveProviderConfig(t, store,
		[]provider.ProviderInput{testProviderInput("p", "Provider P", "slow", server.URL+"/v1", "key-p", 2, 5000)},
		[]provider.Group{testGroup("g", true, "p")},
	)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := TestChain(ctx, store.Snapshot(), "Chain deadline source."); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("TestChain err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("TestChain deadline took %v", elapsed)
	}
}

func TestChainTesterNoEnabledProviders(t *testing.T) {
	store := newProviderStore(t)
	disabled := testProviderInput("p", "Provider P", "m", "https://example.com/v1", "key-p", 0, 0)
	disabled.Enabled = false
	saveProviderConfig(t, store,
		[]provider.ProviderInput{disabled},
		[]provider.Group{testGroup("g", false, "p")},
	)
	result, err := TestChain(context.Background(), store.Snapshot(), "Chain empty source.")
	if err != nil || result.OK || result.Code != "CHAIN_TEST_FAILED" ||
		result.ErrorClass != "all_providers_failed" || len(result.Attempts) != 0 {
		t.Fatalf("Result = %#v, err=%v", result, err)
	}
}
