package app

import (
	"context"
	"testing"
)

func TestIPConcurrencyBoundsAndReleases(t *testing.T) {
	pool := newIPConcurrency(mediaPerIPLimit)
	releases := make([]func(), 0, mediaPerIPLimit)
	for i := range mediaPerIPLimit {
		release, ok := pool.acquire("client-a")
		if !ok {
			t.Fatalf("slot %d was rejected", i)
		}
		releases = append(releases, release)
	}
	if _, ok := pool.acquire("client-a"); ok {
		t.Fatal("per-IP limit was not enforced")
	}
	other, ok := pool.acquire("client-b")
	if !ok {
		t.Fatal("another IP was blocked by the first IP")
	}
	other()
	for _, release := range releases {
		release()
	}
	if _, ok := pool.acquire("client-a"); !ok {
		t.Fatal("released per-IP slots were not reusable")
	}
}

func TestTelegramCardPreviewAndFinalDoNotShareFairnessSlot(t *testing.T) {
	pool := newIPConcurrency(cardPerIPLimit)
	ctx := context.WithValue(context.Background(), cardClientContextKey{}, "telegram-fetcher")
	preview, ok := pool.acquire(cardFairKey(ctx, telegramThumb))
	if !ok {
		t.Fatal("Telegram preview card was rejected")
	}
	final, ok := pool.acquire(cardFairKey(ctx, telegramFold))
	if !ok {
		preview()
		t.Fatal("Telegram final card was rejected while preview was active")
	}
	if _, ok := pool.acquire(cardFairKey(ctx, telegramFold)); ok {
		final()
		preview()
		t.Fatal("Telegram final card limit was not enforced")
	}
	photoPreview, ok := pool.acquire(cardFairKey(ctx, thumbCard))
	if !ok {
		final()
		preview()
		t.Fatal("photo preview card was rejected")
	}
	web1, ok := pool.acquire(cardFairKey(context.Background(), webCard))
	if !ok {
		final()
		preview()
		t.Fatal("web card missed its independent fairness slot")
	}
	if _, ok := pool.acquire(cardFairKey(context.Background(), webCard)); ok {
		t.Fatal("ordinary web cards must share one per-client slot")
	}
	web1()
	photoPreview()
	final()
	preview()
}

func TestCardAndMediaQuotasAreSeparate(t *testing.T) {
	media := newIPConcurrency(mediaPerIPLimit)
	card := newIPConcurrency(cardPerIPLimit)
	mediaRelease := make([]func(), 0, mediaPerIPLimit)
	for range mediaPerIPLimit {
		release, ok := media.acquire("client-a")
		if !ok {
			t.Fatal("media slot was rejected")
		}
		mediaRelease = append(mediaRelease, release)
	}
	cardRelease, ok := card.acquire("client-a")
	if !ok {
		t.Fatal("media traffic consumed the card quota")
	}
	cardRelease()
	for _, release := range mediaRelease {
		release()
	}
}
