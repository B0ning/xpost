package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/translate"
	"xpost/internal/upstream"
)

func ageFullCache(t *testing.T, svc *Service, id string, age time.Duration) {
	t.Helper()
	svc.fullMu.Lock()
	defer svc.fullMu.Unlock()
	entry := svc.fullEntries.entries[fullKey{id: id}]
	if entry == nil {
		t.Fatalf("full cache entry %q missing", id)
	}
	entry.at = time.Now().Add(-age)
}

func fullCacheEntry(t *testing.T, svc *Service, id string) cacheEntry {
	t.Helper()
	svc.fullMu.Lock()
	defer svc.fullMu.Unlock()
	entry := svc.fullEntries.entries[fullKey{id: id}]
	if entry == nil {
		t.Fatalf("full cache entry %q missing", id)
	}
	return entry.value
}

func TestFullPartialTranslationRetriesAfterPartialTTL(t *testing.T) {
	var translationCalls atomic.Int32
	translationServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if translationCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"这是完整的中文译文。"}}]}`)
	}))
	defer translationServer.Close()
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/status/1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"id":"1","text":"Temporary translation failure should be retried.","lang":"en","author":{"name":"Alice","screen_name":"alice"}}}`)
	}))
	defer upstreamServer.Close()

	const partialTTL = 25 * time.Millisecond
	svc := New(Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		Translator: translate.New(translate.Config{
			Base: translationServer.URL, Key: "k", Model: "m",
			Timeout: time.Second, Client: translationServer.Client(),
		}),
		BaseTTL:    time.Hour,
		FullTTL:    time.Hour,
		PartialTTL: partialTTL,
		FullBudget: 5 * time.Second,
	})
	ctx := context.Background()

	first, err := svc.Full(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if first.Translation != "" || !first.TranslationFailed || translationCalls.Load() != 1 {
		t.Fatalf("first full = %q, translation calls = %d; want failed translation", first.Translation, translationCalls.Load())
	}
	if entry := fullCacheEntry(t, svc, "1"); !entry.partial {
		t.Fatal("failed translation was cached as complete")
	}

	ageFullCache(t, svc, "1", 2*partialTTL)
	if cached := svc.CachedFull("1"); cached != nil {
		t.Fatal("expired partial full result was still exposed through CachedFull")
	}
	second, err := svc.Full(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if second.Translation != "这是完整的中文译文。" || second.TranslationFailed || translationCalls.Load() != 2 {
		t.Fatalf("retry full = %q, translation calls = %d", second.Translation, translationCalls.Load())
	}
	if entry := fullCacheEntry(t, svc, "1"); entry.partial {
		t.Fatal("successful retry kept partial cache status")
	}
	if cached := svc.CachedFull("1"); cached == nil || cached.Translation != "这是完整的中文译文。" {
		t.Fatalf("complete result not visible through CachedFull: %#v", cached)
	}

	// A complete result still uses FullTTL, far past PartialTTL.
	ageFullCache(t, svc, "1", 2*partialTTL)
	before, fullBefore, _ := svc.CacheStats()
	third, err := svc.Full(ctx, "1")
	if err != nil || third.Translation != "这是完整的中文译文。" {
		t.Fatalf("cached full = %#v, err=%v", third, err)
	}
	if baseAfter, fullAfter, _ := svc.CacheStats(); fullAfter.Hits != fullBefore.Hits+1 || baseAfter.Hits != before.Hits {
		t.Fatal("complete full cache entry was rebuilt after PartialTTL")
	}
	if translationCalls.Load() != 2 {
		t.Fatalf("complete cache hit called translator: %d", translationCalls.Load())
	}
}

func TestFullPartialParentFailureRetriesAfterPartialTTL(t *testing.T) {
	var parentCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/2/status/1":
			_, _ = io.WriteString(w, `{"status":{"id":"1","text":"主帖正文","lang":"zh","author":{"name":"Main","screen_name":"main"},"replying_to":{"status":"2","screen_name":"parent","display_name":"Parent"}}}`)
		case "/2/status/2":
			if parentCalls.Add(1) == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"status":{"id":"2","text":"父帖正文","lang":"zh","author":{"name":"Parent","screen_name":"parent"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	const partialTTL = 25 * time.Millisecond
	svc := New(Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
			Timeout: time.Second, HTTPClient: server.Client(),
		}),
		BaseTTL: time.Hour, FullTTL: time.Hour, PartialTTL: partialTTL, FullBudget: 5 * time.Second,
	})
	ctx := context.Background()

	first, err := svc.Full(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if first.Parent != nil {
		t.Fatalf("unexpected parent before retry: %#v", first.Parent)
	}
	if entry := fullCacheEntry(t, svc, "1"); !entry.partial {
		t.Fatal("failed parent was cached as complete")
	}

	ageFullCache(t, svc, "1", 2*partialTTL)
	if cached := svc.CachedFull("1"); cached != nil {
		t.Fatal("expired partial full result was still exposed through CachedFull")
	}
	second, err := svc.Full(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if second.Parent == nil || second.Parent.ID != "2" || second.Parent.Text != "父帖正文" {
		t.Fatalf("parent after retry = %#v", second.Parent)
	}
	if got := parentCalls.Load(); got != 2 {
		t.Fatalf("parent calls = %d, want 2", got)
	}
	if entry := fullCacheEntry(t, svc, "1"); entry.partial {
		t.Fatal("successful parent retry kept partial cache status")
	}
	if cached := svc.CachedFull("1"); cached == nil || cached.Parent == nil {
		t.Fatal("complete parent result not visible through CachedFull")
	}
}

func TestFullPartialQuoteFailureRetriesAfterPartialTTL(t *testing.T) {
	var quoteCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/2/status/1":
			_, _ = io.WriteString(w, `{"status":{"id":"1","text":"主帖正文","lang":"zh","author":{"name":"Main","screen_name":"main"},"quote":{"id":"3","text":"基础引用","lang":"zh","author":{"name":"Quote","screen_name":"quote"}}}}`)
		case "/2/status/3":
			if quoteCalls.Add(1) == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"status":{"id":"3","text":"完整引用正文","lang":"zh","author":{"name":"Quote","screen_name":"quote"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	const partialTTL = 25 * time.Millisecond
	svc := New(Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
			Timeout: time.Second, HTTPClient: server.Client(),
		}),
		BaseTTL: time.Hour, FullTTL: time.Hour, PartialTTL: partialTTL, FullBudget: 5 * time.Second,
	})
	ctx := context.Background()

	first, err := svc.Full(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if first.Quote == nil || first.Quote.ID != "3" {
		t.Fatalf("base quote missing: %#v", first.Quote)
	}
	if first.TranslationFailed || first.Quote.TranslationFailed {
		t.Fatal("a quote fetch failure should not mark a translation as failed")
	}
	if entry := fullCacheEntry(t, svc, "1"); !entry.partial {
		t.Fatal("failed quote enrichment was cached as complete")
	}

	ageFullCache(t, svc, "1", 2*partialTTL)
	if cached := svc.CachedFull("1"); cached != nil {
		t.Fatal("expired partial full result was still exposed through CachedFull")
	}
	second, err := svc.Full(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	if second.Quote == nil || second.Quote.Text != "完整引用正文" {
		t.Fatalf("quote after retry = %#v", second.Quote)
	}
	if got := quoteCalls.Load(); got != 2 {
		t.Fatalf("quote calls = %d, want 2", got)
	}
	if entry := fullCacheEntry(t, svc, "1"); entry.partial {
		t.Fatal("successful quote retry kept partial cache status")
	}
	if cached := svc.CachedFull("1"); cached == nil || cached.Quote == nil {
		t.Fatal("complete quote result not visible through CachedFull")
	}
}
