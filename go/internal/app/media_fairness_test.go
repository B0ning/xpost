package app

import "testing"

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
