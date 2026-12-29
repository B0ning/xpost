package app

import (
	"fmt"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/service"
)

func TestCardCacheEvictsOldestByEntryLimit(t *testing.T) {
	entries := map[string]*cardEntry{}
	base := time.Unix(1000, 0)
	const limit = 5
	for i := range 8 {
		key := fmt.Sprintf("id-%02d", i)
		putCardCacheEntry(entries, key, &cardEntry{
			image: []byte{byte(i)}, at: base.Add(time.Duration(i) * time.Second),
		}, limit, 1<<20, base.Add(10*time.Second))
	}
	if len(entries) != limit {
		t.Fatalf("entries = %d, want %d", len(entries), limit)
	}
	for i := range 3 {
		if _, ok := entries[fmt.Sprintf("id-%02d", i)]; ok {
			t.Fatalf("oldest entry id-%02d was not evicted", i)
		}
	}
	if _, ok := entries["id-07"]; !ok {
		t.Fatal("newest entry was evicted")
	}
}

func TestCardCacheEvictsByByteLimit(t *testing.T) {
	entries := map[string]*cardEntry{}
	now := time.Unix(2000, 0)
	const limit = int64(1000)
	chunk := func(size int, offset time.Duration) *cardEntry {
		return &cardEntry{image: make([]byte, size), at: now.Add(offset)}
	}
	putCardCacheEntry(entries, "one", chunk(400, 0), 10, limit, now.Add(10*time.Second))
	putCardCacheEntry(entries, "two", chunk(400, time.Second), 10, limit, now.Add(10*time.Second))
	if got := cardEntriesBytes(entries); got != 800 {
		t.Fatalf("bytes = %d, want 800", got)
	}
	putCardCacheEntry(entries, "three", chunk(400, 2*time.Second), 10, limit, now.Add(10*time.Second))
	if got := cardEntriesBytes(entries); got > limit {
		t.Fatalf("bytes = %d exceed limit %d", got, limit)
	}
	if _, ok := entries["one"]; ok {
		t.Fatal("oldest entry was not evicted under byte pressure")
	}
	if _, ok := entries["two"]; !ok {
		t.Fatal("live entry two was evicted")
	}
	if _, ok := entries["three"]; !ok {
		t.Fatal("new entry three was evicted")
	}

	oversized := map[string]*cardEntry{}
	putCardCacheEntry(oversized, "huge", chunk(2000, 0), 10, limit, now.Add(10*time.Second))
	if len(oversized) != 0 {
		t.Fatalf("oversized entry was cached: %d entries", len(oversized))
	}
}

func TestCardCacheExpiryCleanup(t *testing.T) {
	now := time.Unix(3000, 0)
	entries := map[string]*cardEntry{
		"expired": {image: []byte{1}, at: now.Add(-cardTTL)},
		"stale":   {image: []byte{2}, at: now.Add(-2 * cardTTL)},
		"live":    {image: []byte{3}, at: now.Add(-cardTTL + time.Second)},
	}
	if got := getCardCacheEntry(entries, "expired", now); got != nil {
		t.Fatal("expired entry was returned")
	}
	if _, ok := entries["expired"]; ok {
		t.Fatal("expired entry was not deleted on lookup")
	}
	if got := getCardCacheEntry(entries, "live", now); got == nil {
		t.Fatal("live entry was dropped")
	}
	putCardCacheEntry(entries, "fresh", &cardEntry{image: []byte{4}, at: now}, 10, 1000, now)
	if _, ok := entries["stale"]; ok {
		t.Fatal("stale entry survived insertion cleanup")
	}
	if _, ok := entries["live"]; !ok {
		t.Fatal("live entry was pruned during cleanup")
	}
	if _, ok := entries["fresh"]; !ok {
		t.Fatal("fresh entry missing")
	}
}

func TestCoverCacheBoundsAndExpiry(t *testing.T) {
	entries := map[string]coverEntry{}
	now := time.Unix(4000, 0)
	putCoverCacheEntry(entries, "a", coverEntry{image: make([]byte, 400), at: now}, 10, 1000, now)
	putCoverCacheEntry(entries, "b", coverEntry{image: make([]byte, 400), at: now.Add(time.Second)}, 10, 1000, now.Add(time.Second))
	putCoverCacheEntry(entries, "c", coverEntry{image: make([]byte, 400), at: now.Add(2 * time.Second)}, 10, 1000, now.Add(2*time.Second))
	if coverEntriesBytes(entries) > 1000 {
		t.Fatalf("cover bytes = %d", coverEntriesBytes(entries))
	}
	if _, ok := entries["a"]; ok {
		t.Fatal("oldest cover was not evicted")
	}
	expired := now.Add(cardTTL + time.Minute)
	if _, ok := getCoverCacheEntry(entries, "b", expired); ok {
		t.Fatal("expired cover was returned")
	}
	if _, ok := entries["b"]; ok {
		t.Fatal("expired cover was not removed")
	}
}

func TestInvalidateCardsClearsCoverAndPanelCaches(t *testing.T) {
	now := time.Now()
	s := &server{
		cfg:   Config{Tweets: service.New(service.Config{})},
		fails: map[string]failureEntry{"123#tg": {at: now, err: errCardBusy}, "1234": {at: now, err: errCardBusy}},
		cards: map[string]*cardEntry{
			"123":     {at: now},
			"123#tg":  {at: now},
			"123#f":   {at: now},
			"1234":    {at: now},
			"1234#tg": {at: now},
		},
		linkPanels: map[string]*cardEntry{
			"123#link-panel":  {at: now},
			"1234#link-panel": {at: now},
		},
		covers: map[string]coverEntry{
			"123":     {image: []byte{1}, at: now},
			"123#tg":  {image: []byte{2}, at: now},
			"1234":    {image: []byte{3}, at: now},
			"1234#tg": {image: []byte{4}, at: now},
		},
	}
	s.invalidateTweet("123")
	if s.cardVersion("123") == "" || s.cardVersion("1234") != "" || s.fails["123#tg"].err != nil || s.fails["1234"].err == nil {
		t.Fatal("refresh did not isolate the generation and failure cooldown")
	}
	for _, key := range []string{"123", "123#tg", "123#f"} {
		if _, ok := s.cards[key]; ok {
			t.Fatalf("card %q survived invalidation", key)
		}
	}
	if _, ok := s.cards["1234"]; !ok {
		t.Fatal("unrelated card was invalidated")
	}
	if _, ok := s.linkPanels["123#link-panel"]; ok {
		t.Fatal("link panel survived invalidation")
	}
	if _, ok := s.linkPanels["1234#link-panel"]; !ok {
		t.Fatal("unrelated link panel was invalidated")
	}
	for _, key := range []string{"123", "123#tg"} {
		if _, ok := s.covers[key]; ok {
			t.Fatalf("cover %q survived invalidation", key)
		}
	}
	if _, ok := s.covers["1234"]; !ok {
		t.Fatal("unrelated cover was invalidated")
	}
}

func TestCardCacheKeepsUploadAndTelegramKeysSeparate(t *testing.T) {
	entries := map[string]*cardEntry{}
	now := time.Unix(5000, 0)
	upload := &cardEntry{image: []byte("upload"), at: now}
	telegram := &cardEntry{image: []byte("album"), at: now.Add(time.Second)}
	putCardCacheEntry(entries, cardKey("42", model.View{}, webCard), upload, maxCachedCards, maxCardCacheBytes, now.Add(2*time.Second))
	putCardCacheEntry(entries, cardKey("42", model.View{}, telegramFold), telegram, maxCachedCards, maxCardCacheBytes, now.Add(2*time.Second))
	if len(entries) != 2 || cardEntriesBytes(entries) != int64(len(upload.image)+len(telegram.image)) {
		t.Fatalf("separate keys collapsed: entries=%d bytes=%d", len(entries), cardEntriesBytes(entries))
	}
	if entries[cardKey("42", model.View{}, webCard)] != upload ||
		entries[cardKey("42", model.View{}, telegramFold)] != telegram {
		t.Fatal("upload and Telegram entries interfered")
	}
}
