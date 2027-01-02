package translate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"xpost/internal/progress"
	"xpost/internal/provider"
)

// Each request observes the note the user would see at that moment: first try,
// retry on the same provider, then the fallback provider.
func TestTranslateReportsRetryAndProviderFallback(t *testing.T) {
	tracker := progress.New()
	var mu sync.Mutex
	var notes []progress.Note
	observe := func() {
		mu.Lock()
		defer mu.Unlock()
		notes = append(notes, tracker.Snapshot().Note)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		observe()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		observe()
		writeTranslationJSON(w, "你好，世界")
	}))
	defer working.Close()
	store := newProviderStore(t)
	saveProviderConfig(t, store, []provider.ProviderInput{
		testProviderInput("first", "First", "m1", failing.URL+"/v1", "k1", 2, 5000),
		testProviderInput("second", "Second", "m2", working.URL+"/v1", "k2", 2, 5000),
	}, []provider.Group{testGroup("main", true, "first", "second")})

	ctx := progress.WithTracker(context.Background(), tracker)
	if _, err := fastFallbackTranslator(store).Translate(ctx, "Hello world"); err != nil {
		t.Fatal(err)
	}
	want := []progress.Note{
		{},
		{Kind: progress.NoteTranslateRetry, Attempt: 2, Max: 2},
		{Kind: progress.NoteTranslateFallback, Attempt: 2, Max: 2},
	}
	if !slices.Equal(notes, want) {
		t.Fatalf("notes = %+v, want %+v", notes, want)
	}
	if left := tracker.Snapshot().Note; left != (progress.Note{}) {
		t.Fatalf("note left behind: %+v", left)
	}
}
