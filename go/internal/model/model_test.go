package model

import (
	"strconv"
	"testing"
)

// A mosaic post can ship nine photos; the old four-item cap dropped the rest.
func TestNormalizeMediaKeepsMosaicPhotos(t *testing.T) {
	raw := make([]map[string]any, 9)
	for i := range raw {
		raw[i] = map[string]any{"type": "photo", "url": "https://pbs.twimg.com/media/p.jpg"}
	}
	if got := len(normalizeMedia(raw)); got != 9 {
		t.Fatalf("media = %d, want 9", got)
	}
}

// A tall screenshot is cut into 1.8:1 pages; the exact boundary decides whether
// the rich renderer asks for a second page at all.
func TestImagePages(t *testing.T) {
	cases := []struct {
		width, height int64
		want          int
	}{
		{1000, 1800, 1},
		{1000, 1801, 2},
		{1000, 3600, 2},
		{1000, 3601, 3},
		{1000, 20000, 9},
		{1000, 0, 1},
		{0, 1000, 1},
		{1 << 31, 1 << 31, 1},
	}
	for _, test := range cases {
		if got := ImagePages(test.width, test.height); got != test.want {
			t.Fatalf("ImagePages(%d, %d) = %d, want %d", test.width, test.height, got, test.want)
		}
	}
}

// FxTwitter reports the preview as status.card; the renderers need a typed
// field instead of re-parsing the raw map at every layer.
func TestNormalizeLinkCard(t *testing.T) {
	tweet := Normalize(map[string]any{
		"id":   "1",
		"text": "body",
		"card": map[string]any{
			"url":         "https://note.com/x",
			"title":       "T",
			"description": "D",
			"domain":      "note.com",
			"image": map[string]any{
				"url": "https://pbs.twimg.com/card_img/1", "width": float64(800), "height": float64(419),
			},
		},
	})
	if tweet.LinkCard == nil {
		t.Fatal("card missing")
	}
	if tweet.LinkCard.Kind != "summary_large_image" {
		t.Fatalf("kind = %q", tweet.LinkCard.Kind)
	}
	if tweet.LinkCard.ImageWidth != 800 {
		t.Fatalf("image width = %d", tweet.LinkCard.ImageWidth)
	}
	if tweet.LinkCard.Domain != "note.com" || tweet.LinkCard.Title != "T" {
		t.Fatalf("card = %#v", tweet.LinkCard)
	}
}

func TestYouTubeThumbnail(t *testing.T) {
	const want = "https://i.ytimg.com/vi/abc123DEF45/maxresdefault.jpg"
	for _, raw := range []string{
		"https://www.youtube.com/watch?v=abc123DEF45&feature=youtu.be",
		"https://m.youtube.com/watch?feature=share&v=abc123DEF45",
		"https://youtube.com/shorts/abc123DEF45?si=x",
		"https://www.youtube.com/live/abc123DEF45",
		"https://www.youtube.com/embed/abc123DEF45",
		"https://youtu.be/abc123DEF45?t=10",
	} {
		if got := (&LinkCard{URL: raw}).YouTubeThumbnail(); got != want {
			t.Fatalf("%s -> %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{
		"https://www.youtube.com/watch?v=short",
		"https://www.youtube.com/watch?v=abcdefghijkl",
		"https://www.youtube.com/playlist?list=abc123DEF45",
		"https://vimeo.com/abc123DEF45",
		"",
	} {
		if got := (&LinkCard{URL: raw}).YouTubeThumbnail(); got != "" {
			t.Fatalf("%s -> %q, want empty", raw, got)
		}
	}
	if got := (*LinkCard)(nil).YouTubeThumbnail(); got != "" {
		t.Fatalf("nil card -> %q", got)
	}
}

// embed_card sits next to the card object, and player posts must keep its type
// even though the renderers never embed a video.
func TestNormalizeLinkCardUsesEmbedCardKind(t *testing.T) {
	tweet := Normalize(map[string]any{
		"id":         "1",
		"embed_card": "player",
		"card":       map[string]any{"url": "https://video.example/watch", "title": "V"},
	})
	if tweet.LinkCard == nil || tweet.LinkCard.Kind != "player" {
		t.Fatalf("card = %#v", tweet.LinkCard)
	}
}

// A card without a display domain still needs a label: the URL hostname is the
// fallback, and a non-http thumbnail is dropped instead of fetched.
func TestNormalizeLinkCardFallsBackToHost(t *testing.T) {
	tweet := Normalize(map[string]any{
		"id": "1",
		"card": map[string]any{
			"url": "https://note.com/hibiki/n/1", "title": "T",
			"image": map[string]any{"url": "javascript:alert(1)", "width": float64(800), "height": float64(419)},
		},
	})
	if tweet.LinkCard == nil {
		t.Fatal("card missing")
	}
	if tweet.LinkCard.Domain != "note.com" {
		t.Fatalf("domain = %q", tweet.LinkCard.Domain)
	}
	if tweet.LinkCard.Image != "" || tweet.LinkCard.ImageWidth != 0 {
		t.Fatalf("javascript thumbnail accepted: %#v", tweet.LinkCard)
	}
	if tweet.LinkCard.Kind != "summary" {
		t.Fatalf("kind = %q", tweet.LinkCard.Kind)
	}
}

// A card is rendered as an <a href>; non-http schemes must not pass through.
func TestNormalizeRejectsJavascriptCard(t *testing.T) {
	tweet := Normalize(map[string]any{
		"id": "1",
		"card": map[string]any{
			"url": "javascript:alert(1)", "title": "X", "image": "https://pbs.twimg.com/card_img/1",
		},
	})
	if tweet.LinkCard != nil {
		t.Fatalf("javascript card accepted: %#v", tweet.LinkCard)
	}
}

// Design §5.3: a preview with neither title nor image keeps the panel so its
// domain and description stay visible to the three renderers.
func TestNormalizeLinkCardKeepsDescriptionOnly(t *testing.T) {
	tweet := Normalize(map[string]any{
		"id": "1",
		"card": map[string]any{
			"url": "https://note.com/hibiki/n/1", "description": "D",
		},
	})
	if tweet.LinkCard == nil {
		t.Fatal("description-only card dropped")
	}
	if tweet.LinkCard.Domain != "note.com" || tweet.LinkCard.Description != "D" {
		t.Fatalf("card = %#v", tweet.LinkCard)
	}
	if tweet.LinkCard.Title != "" || tweet.LinkCard.Image != "" {
		t.Fatalf("unexpected title/image: %#v", tweet.LinkCard)
	}
}

// A card URL needs a hostname: an empty host would render a dead panel.
func TestNormalizeLinkCardRejectsEmptyHost(t *testing.T) {
	for _, raw := range []string{"https://", "http://:8080/x", "https:///path"} {
		tweet := Normalize(map[string]any{
			"id":   "1",
			"card": map[string]any{"url": raw, "title": "T"},
		})
		if tweet.LinkCard != nil {
			t.Fatalf("empty-host card accepted for %q: %#v", raw, tweet.LinkCard)
		}
	}
}

// A24: the F2 quote has no card_name and a null embed_card; only the host/path
// rules can identify its YouTube destination as a player.
func TestLinkCardKindInference(t *testing.T) {
	cases := []struct {
		name          string
		link          string
		width, height int64
		want          string
	}{
		{"youtube watch", "https://www.youtube.com/watch?v=O_zcc6Xl12g&feature=youtu.be", 800, 419, "player"},
		{"youtube shorts", "https://youtube.com/shorts/abc", 0, 0, "player"},
		{"youtube channel is not a video", "https://www.youtube.com/@poteto", 800, 419, "summary_large_image"},
		{"youtube watchlist is not a video", "https://www.youtube.com/watchlist", 800, 419, "summary_large_image"},
		{"youtu.be", "https://youtu.be/abc", 0, 0, "player"},
		{"vimeo numeric", "https://vimeo.com/12345", 0, 0, "player"},
		{"vimeo channel is not a video", "https://vimeo.com/channels/staffpicks", 800, 419, "summary_large_image"},
		{"bilibili video", "https://www.bilibili.com/video/BV1xx", 0, 0, "player"},
		{"b23.tv", "https://b23.tv/abc", 0, 0, "player"},
		{"twitch video", "https://www.twitch.tv/videos/123456", 0, 0, "player"},
		{"twitch clip", "https://www.twitch.tv/someone/clip/xyz", 0, 0, "player"},
		{"dailymotion", "https://www.dailymotion.com/video/x8abc", 0, 0, "player"},
		{"nicovideo", "https://www.nicovideo.jp/watch/sm123", 0, 0, "player"},
		{"note wide image", "https://note.com/x", 800, 419, "summary_large_image"},
		{"small square image", "https://example.com/a", 400, 400, "summary"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tweet := Normalize(map[string]any{
				"id": "1",
				"card": map[string]any{
					"url": tc.link, "title": "T",
					"image": map[string]any{
						"url": "https://pbs.twimg.com/card_img/1", "width": float64(tc.width), "height": float64(tc.height),
					},
				},
			})
			if tweet.LinkCard == nil {
				t.Fatal("card missing")
			}
			if tweet.LinkCard.Kind != tc.want {
				t.Fatalf("kind = %q, want %q", tweet.LinkCard.Kind, tc.want)
			}
		})
	}
}

// An explicit card_name still wins over the host rules, so a non-video page
// the upstream already classified is not re-guessed.
func TestLinkCardExplicitKindWins(t *testing.T) {
	tweet := Normalize(map[string]any{
		"id": "1",
		"card": map[string]any{
			"url": "https://www.youtube.com/watch?v=abc", "title": "T", "card_name": "summary_large_image",
		},
	})
	if tweet.LinkCard == nil || tweet.LinkCard.Kind != "summary_large_image" {
		t.Fatalf("card = %#v", tweet.LinkCard)
	}
}

// card.duration can be seconds or m:ss; the panel wants one stable m:ss label.
func TestLinkCardDuration(t *testing.T) {
	cases := map[any]string{
		float64(754): "12:34",
		"754":        "12:34",
		"12:34":      "12:34",
		"1:02:03":    "62:03",
		"":           "",
		nil:          "",
		"nope":       "",
	}
	for input, want := range cases {
		tweet := Normalize(map[string]any{
			"id": "1",
			"card": map[string]any{
				"url": "https://www.youtube.com/watch?v=abc", "title": "T", "duration": input,
			},
		})
		if tweet.LinkCard == nil {
			t.Fatalf("card missing for duration %#v", input)
		}
		if got := tweet.LinkCard.Duration; got != want {
			t.Fatalf("duration %#v = %q, want %q", input, got, want)
		}
	}
}

// A quote chain deeper than three levels must not vanish silently: the root
// carries the number of dropped levels so both renderers can warn.
func TestNormalizeQuoteOmitted(t *testing.T) {
	build := func(quoteLevels int) *Tweet {
		root := map[string]any{"id": "1", "text": "L1"}
		cursor := root
		for level := 2; level <= quoteLevels+1; level++ {
			quote := map[string]any{
				"id": strconv.Itoa(level), "text": "L" + strconv.Itoa(level),
				"author": map[string]any{"name": "A" + strconv.Itoa(level)},
			}
			cursor["quote"] = quote
			cursor = quote
		}
		return Normalize(root)
	}
	if got := build(3).QuoteOmitted; got != 0 {
		t.Fatalf("three-level chain omitted = %d, want 0", got)
	}
	four := build(4)
	if four.QuoteOmitted != 1 {
		t.Fatalf("four-level chain omitted = %d, want 1", four.QuoteOmitted)
	}
	if four.Quote == nil || four.Quote.Quote == nil || four.Quote.Quote.Quote == nil {
		t.Fatal("three quote levels must survive")
	}
	if four.Quote.Quote.Quote.Quote != nil {
		t.Fatal("fourth quote level must be dropped")
	}
}

func TestNormalizeQuoteDropsInlineCyclesBeforeQuickView(t *testing.T) {
	self := Normalize(map[string]any{"id": "1", "quote": map[string]any{"id": "1"}})
	if self.Quote != nil || self.QuoteOmitted != 1 || self.IsStandalone() {
		t.Fatalf("self quote = %#v", self)
	}
	two := Normalize(map[string]any{
		"id": "1", "quote": map[string]any{"id": "2", "quote": map[string]any{"id": "1"}},
	})
	if two.Quote == nil || two.Quote.ID != "2" || two.Quote.Quote != nil || two.QuoteOmitted != 1 {
		t.Fatalf("two-post cycle = %#v", two)
	}
}

// FxTwitter reports a deleted or restricted quote as a tombstone without an
// id or author. It must survive normalization as a placeholder, not disappear.
func TestNormalizeTombstone(t *testing.T) {
	for name, quote := range map[string]map[string]any{
		"type":   {"type": "tombstone", "reason": "deleted"},
		"reason": {"reason": "protected"},
	} {
		tweet := Normalize(map[string]any{"id": "1", "quote": quote})
		if tweet.Quote == nil || !tweet.Quote.Tombstone {
			t.Fatalf("%s: tombstone quote dropped: %#v", name, tweet.Quote)
		}
	}
	if tweet := Normalize(map[string]any{"id": "2", "type": "tombstone"}); !tweet.Tombstone {
		t.Fatal("top-level tombstone not recognized")
	}
}

func TestIsStandaloneUsesSourceContextNotReplyCount(t *testing.T) {
	if !(&Tweet{Replies: 22}).IsStandalone() {
		t.Fatal("an author may receive replies without this post being a reply")
	}
	for name, tweet := range map[string]*Tweet{
		"reply target": {ReplyingTo: &ReplyTarget{ScreenName: "alice"}},
		"parent":       {Parent: &Tweet{}},
		"quote":        {Quote: &Tweet{Tombstone: true}},
		"omitted":      {QuoteOmitted: 1},
		"tombstone":    {Tombstone: true},
	} {
		if tweet.IsStandalone() {
			t.Errorf("%s: source is not standalone", name)
		}
	}
}

// `-s` removes the quote chain, so its overflow count must not leak into the
// renderers as a phantom "quote too deep" notice.
func TestPruneNoSonClearsQuoteOmitted(t *testing.T) {
	original := &Tweet{ID: "1", QuoteOmitted: 1, Quote: &Tweet{ID: "2"}}
	pruned := original.Prune(View{NoSon: true})
	if pruned.Quote != nil || pruned.QuoteOmitted != 0 {
		t.Fatalf("NoSon kept quote context: %#v", pruned)
	}
	if original.Quote == nil || original.QuoteOmitted != 1 {
		t.Fatal("Prune must not mutate the cached tweet")
	}
}
