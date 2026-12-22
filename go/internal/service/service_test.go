package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/upstream"
)

func TestFullIncludesParentTweet(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/2/status/1":
			_, _ = w.Write([]byte(`{"status":{"id":"1","text":"reply text","author":{"name":"Reply","screen_name":"reply"},
				"replying_to":{"status":"2","screen_name":"parent","display_name":"Parent"},"lang":"en"}}`))
		case "/2/status/2":
			_, _ = w.Write([]byte(`{"status":{"id":"2","text":"parent text","author":{"name":"Parent","screen_name":"parent"},"lang":"en"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	svc := New(Config{Upstream: upstream.New(upstream.Config{
		FXBase: fake.URL, VXBase: fake.URL, FXFallback: fake.URL,
		Timeout: time.Second, HTTPClient: fake.Client(),
	})})
	tweet, err := svc.Full(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if tweet.Parent == nil {
		t.Fatal("parent context missing")
	}
	if tweet.Parent.ID != "2" || tweet.Parent.Text != "parent text" {
		t.Fatalf("parent = %#v", tweet.Parent)
	}

	card, err := svc.Card(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if card.Parent == nil || card.Parent.ID != "2" {
		t.Fatalf("card parent = %#v", card.Parent)
	}
}

func TestFullWithoutParent(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		fmt.Fprint(w, `{"status":{"id":"3","text":"standalone","author":{"name":"Solo","screen_name":"solo"}}}`)
	}))
	defer fake.Close()
	svc := New(Config{Upstream: upstream.New(upstream.Config{
		FXBase: fake.URL, VXBase: fake.URL, FXFallback: fake.URL,
		Timeout: time.Second, HTTPClient: fake.Client(),
	})})
	tweet, err := svc.Full(context.Background(), "3")
	if err != nil {
		t.Fatal(err)
	}
	if tweet.Parent != nil {
		t.Fatalf("unexpected parent: %#v", tweet.Parent)
	}
}

// Cached entries are cloned on every read; a shared LinkCard pointer would be
// copied into concurrent responses and race with later mutation.
func TestServiceCloneLinkCard(t *testing.T) {
	original := &model.Tweet{
		ID: "1",
		LinkCard: &model.LinkCard{
			URL: "https://note.com/x", Domain: "note.com", Title: "T", Kind: "summary_large_image",
		},
	}
	copied := clone(original)
	if copied.LinkCard == original.LinkCard {
		t.Fatal("clone shares the link card pointer")
	}
	copied.LinkCard.Title = "changed"
	if original.LinkCard.Title != "T" {
		t.Fatal("clone mutated the cached link card")
	}
}
