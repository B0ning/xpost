package app

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"xpost/internal/logging"
	"xpost/internal/model"
)

func TestCardViewReadsFlags(t *testing.T) {
	cases := []struct {
		query string
		want  model.View
	}{
		{"", model.View{}},
		{"?noFather=1", model.View{NoFather: true}},
		{"?noSon=1", model.View{NoSon: true}},
		{"?f=1&s=1", model.View{NoFather: true, NoSon: true}},
		{"?flags=fs", model.View{NoFather: true, NoSon: true}},
		{"?flags=f", model.View{NoFather: true}},
		{"?flags=s", model.View{NoSon: true}},
		{"?translationOnly=1", model.View{TranslationOnly: true}},
		{"?t=1", model.View{TranslationOnly: true}},
		{"?flags=t", model.View{TranslationOnly: true}},
		{"?f=1&t=1", model.View{NoFather: true, TranslationOnly: true}},
		{"?flags=fst", model.View{NoFather: true, NoSon: true, TranslationOnly: true}},
		{"?flags=fsT", model.View{NoFather: true, NoSon: true, TranslationOnly: true}},
		{"?noMedia=1", model.View{NoMedia: true}},
		{"?n=1", model.View{NoMedia: true}},
		{"?flags=n", model.View{NoMedia: true}},
		{"?flags=fnt", model.View{NoFather: true, TranslationOnly: true, NoMedia: true}},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/api/card/123"+tc.query, nil)
		if got := cardView(r); got != tc.want {
			t.Fatalf("%q = %#v, want %#v", tc.query, got, tc.want)
		}
	}
}

func TestCardKeySeparatesViews(t *testing.T) {
	seen := map[string]bool{}
	for mask := range 16 {
		view := model.View{
			NoFather:        mask&1 != 0,
			NoSon:           mask&2 != 0,
			TranslationOnly: mask&4 != 0,
			NoMedia:         mask&8 != 0,
		}
		key := cardKey("123", view, webCard)
		if seen[key] {
			t.Fatalf("duplicate cache key %q for %#v", key, view)
		}
		seen[key] = true
	}
	if key := cardKey("123", model.View{TranslationOnly: true}, webCard); key != "123#t" {
		t.Fatalf("translation-only key = %q", key)
	}
	if key := cardKey("123", model.View{NoFather: true, TranslationOnly: true}, webCard); key != "123#ft" {
		t.Fatalf("combined key = %q", key)
	}
	if key := cardKey("123", model.View{NoMedia: true}, webCard); key != "123#n" {
		t.Fatalf("no-media key = %q", key)
	}
	if key := cardKey("123", model.View{NoMedia: true}, linkPanel); key != "123"+"#n#link-panel" {
		t.Fatalf("no-media link panel key = %q", key)
	}
	if key := cardKey("123", model.View{}, linkPanel); key != "123#link-panel" {
		t.Fatalf("link panel key = %q", key)
	}
}

func TestCardEventCarriesView(t *testing.T) {
	t.Setenv(logging.LevelEnv, "debug")
	previous := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	cardEvent(context.Background(), "cache", "hit", "", 0, cardViewField(model.View{NoMedia: true}))
	if !strings.Contains(logs.String(), `"event":"card_render"`) ||
		!strings.Contains(logs.String(), `"view":"n"`) {
		t.Fatalf("card event lacks view: %s", logs.String())
	}
}

func TestTweetViewIgnoresCardOnlyNoMedia(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/tweet?url=123&noMedia=1&flags=fn", nil)
	view := viewFromQuery(r.URL.Query())
	if view.NoMedia || !view.NoFather {
		t.Fatalf("tweet view = %#v, want card-only no-media parameter ignored", view)
	}
}

func TestCardKeySeparatesTelegramAlbumCardKey(t *testing.T) {
	seen := map[string]bool{}
	for mask := range 16 {
		view := model.View{
			NoFather: mask&1 != 0, NoSon: mask&2 != 0, TranslationOnly: mask&4 != 0, NoMedia: mask&8 != 0,
		}
		for _, policy := range []cardPolicy{
			webCard, telegramFold, telegramNoFold,
			thumbCard, telegramThumb, telegramNoFoldThumb,
		} {
			key := cardKey("123", view, policy)
			if seen[key] {
				t.Fatalf("duplicate card cache key %q for %#v policy=%v", key, view, policy)
			}
			seen[key] = true
		}
	}
	base := cardKey("123", model.View{}, webCard)
	album := cardKey("123", model.View{}, telegramFold)
	if base != "123" || album != "123#tg" {
		t.Fatalf("card keys = default %q album %q", base, album)
	}
	if thumb := cardKey("123", model.View{}, telegramThumb); thumb != "123#tg-thumb" {
		t.Fatalf("thumb card key = %q", thumb)
	}
	if !strings.HasPrefix(album, "123#") {
		t.Fatalf("Telegram album key must stay under card invalidation prefix: %q", album)
	}
}

func TestRequestCardPolicy(t *testing.T) {
	for query, want := range map[string]cardPolicy{
		"":                                 webCard,
		"?noFold=1":                        webCard,
		"?telegram=album":                  telegramFold,
		"?telegram=album&noFold=1":         telegramNoFold,
		"?telegram=fallback":               webCard,
		"?telegram=first":                  webCard,
		"?telegram=1":                      webCard,
		"?telegram=unknown":                webCard,
		"?thumb=1":                         thumbCard,
		"?telegram=fallback&thumb=1":       thumbCard,
		"?telegram=album&thumb=1":          telegramThumb,
		"?telegram=album&noFold=1&thumb=1": telegramNoFoldThumb,
		"?telegram=album&thumb=0":          telegramFold,
	} {
		r := httptest.NewRequest("GET", "/api/card/123"+query, nil)
		if got := requestCardPolicy(r); got != want {
			t.Fatalf("%q policy = %v, want %v", query, got, want)
		}
	}
}
