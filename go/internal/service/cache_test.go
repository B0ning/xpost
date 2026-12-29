package service

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCacheBytesEvictLeastRecentlyUsedAndSkipOversize(t *testing.T) {
	now := time.Unix(1, 0)
	// Entry overhead and 400 payload bytes fit two, but not three.
	cache := newBoundedCache[string, string](8, 1100, 800)
	for _, key := range []string{"old", "hot"} {
		cache.put(key, key, 400, now, time.Minute)
	}
	if value, _, ok := cache.get("old", now.Add(time.Second)); !ok || value != "old" {
		t.Fatalf("hot read: %q, %t", value, ok)
	}
	cache.put("large", "large", 801, now, time.Minute)
	if cache.stats.Evicted != 0 || cache.stats.Oversize != 1 {
		t.Fatalf("large input displaced cached posts: %+v", cache.stats)
	}
	cache.put("tail", "tail", 400, now, time.Minute)
	if _, _, ok := cache.get("hot", now); ok {
		t.Fatal("least recently read object survived the byte limit")
	}
	if _, _, ok := cache.get("old", now); !ok || cache.stats.Bytes > 1100 || cache.stats.Evicted != 1 {
		t.Fatalf("hot object or byte budget lost: %+v", cache.stats)
	}
	if _, _, ok := cache.get("old", now.Add(time.Minute)); ok || cache.stats.Expired != 1 {
		t.Fatalf("expiry at the TTL boundary not counted: %+v", cache.stats)
	}
	cache.delete("tail")
	if cache.stats.Items != 0 || cache.stats.Bytes != 0 {
		t.Fatalf("cache bytes were not released: %+v", cache.stats)
	}
}

func TestDefaultBaseFullTTLAndManualRefresh(t *testing.T) {
	var fetches atomic.Int32
	svc := withStatuses(t, Config{}, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":{"id":"1","text":"正文 %d"}}`, fetches.Add(1))
	})
	ctx := t.Context()
	check := func(want string) {
		t.Helper()
		base, err := svc.Base(ctx, "1")
		full, partial, fullErr := svc.FullWithPartial(ctx, "1")
		if err != nil || fullErr != nil || partial || base.Text != want || full.Text != want {
			t.Fatalf("expected %q: base=%+v err=%v full=%+v partial=%t err=%v", want, base, err, full, partial, fullErr)
		}
	}
	age := func(at time.Time) {
		svc.baseMu.Lock()
		svc.base.entries["1"].at = at
		svc.baseMu.Unlock()
		svc.fullMu.Lock()
		svc.fullEntries.entries[fullKey{id: "1"}].at = at
		svc.fullMu.Unlock()
	}
	check("正文 1")
	// Inject stored timestamps instead of sleeping through the real TTL.
	age(time.Now().Add(-179 * time.Second))
	check("正文 1")
	age(time.Now().Add(-180 * time.Second))
	if got := svc.CachedFull("1"); got != nil {
		t.Fatalf("expired full result exposed to read-only cache lookup: %v", got)
	}
	check("正文 2")
	svc.Invalidate("1")
	check("正文 3")
	if got := fetches.Load(); got != 3 {
		t.Fatalf("upstream fetches=%d, want initial, expiry and refresh", got)
	}
}

func TestDefaultPartialTTLAndOversizedEntry(t *testing.T) {
	var requests atomic.Int32
	svc := withStatuses(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/2") {
			if requests.Add(1) == 1 {
				http.NotFound(w, r)
				return
			}
			replyJSON(w, "2", "")
			return
		}
		replyJSON(w, "1", "2")
	})
	ctx := t.Context()
	if _, partial, err := svc.FullWithPartial(ctx, "1"); err != nil || !partial {
		t.Fatalf("expected partial: partial=%t err=%v", partial, err)
	}
	ageFullCache(t, svc, "1", 29*time.Second)
	if _, partial, err := svc.FullWithPartial(ctx, "1"); err != nil || !partial || requests.Load() != 1 {
		t.Fatalf("partial did not hit cache: partial=%t err=%v requests=%d", partial, err, requests.Load())
	}
	ageFullCache(t, svc, "1", 30*time.Second)
	if tweet, partial, err := svc.FullWithPartial(ctx, "1"); err != nil || partial || tweet.Parent == nil || requests.Load() != 2 {
		t.Fatalf("expired partial did not retry: tweet=%+v partial=%t err=%v", tweet, partial, err)
	}

	source := strings.Repeat("x", fullEntryBytes+1)
	big := withStatuses(t, Config{}, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":{"id":"1","text":%q}}`, source)
	})
	if got, err := big.Full(ctx, "1"); err != nil || got.Text != source || big.CachedFull("1") != nil {
		t.Fatalf("large result did not bypass cache: %v", err)
	}
	if base, full, _ := big.CacheStats(); base.Bytes != 0 || full.Bytes != 0 || base.Oversize != 1 || full.Oversize != 1 {
		t.Fatalf("large result retained: base=%+v full=%+v", base, full)
	}
}
