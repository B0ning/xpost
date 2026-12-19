package card

import (
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"xpost/internal/model"
)

// fixtureRenderer returns a renderer plus a local 800×419 card thumbnail, so
// the layout tests never dial pbs.twimg.com.
func fixtureRenderer(t *testing.T) (*Renderer, string) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "image/png")
		_ = png.Encode(w, image.NewRGBA(image.Rect(0, 0, 800, 419)))
	}))
	t.Cleanup(server.Close)
	medium, semibold := fontPaths(t)
	client := server.Client()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client.Transport = rewriteTransport{base: client.Transport, target: target}
	r := New(Config{
		FontFile: medium, SemiboldFile: semibold,
		Client: client, AllowedHosts: map[string]struct{}{"127.0.0.1": {}, "i.ytimg.com": {}},
	})
	if err := r.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	return r, server.URL + "/card.png"
}

// rewriteTransport serves the YouTube thumbnail from the local fixture server:
// the player panel now requests i.ytimg.com, and the test must stay offline.
type rewriteTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (transport rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.EqualFold(req.URL.Hostname(), "i.ytimg.com") {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = transport.target.Scheme
		clone.URL.Host = transport.target.Host
		clone.Host = transport.target.Host
		req = clone
	}
	return transport.base.RoundTrip(req)
}

func cardRenderer(t *testing.T) *Renderer {
	t.Helper()
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	return r
}

// fixtureNoteCard is the F1 payload (x.com/xHibiking/status/…): a Japanese
// note.com post whose body and translation both repeat the card URL. Extracted
// from the real upstream response; ids, timestamps and the thumbnail URL are
// shortened, everything the layout reads is unchanged.
func fixtureNoteCard(imageURL string) map[string]any {
	return map[string]any{
		"id":          "1000000000000000001",
		"url":         "https://x.com/xHibiking/status/1000000000000000001",
		"text":        "LLMを利用したクリプトbotに関する考察・注意点｜あいかわ　ひびき(Hibiki Aikawa) @xHibiking https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw \n\n二日酔いでぶっ倒れてましたが、アドカレの記事投稿しました",
		"translation": "刚睡醒时脑子还是晕晕乎乎的，不过还是发了AdKare的文章。",
		"created_at":  "Sat, 06 Dec 2026 02:57:45 GMT",
		"author": map[string]any{
			"name": "あいかわ　ひびき", "screen_name": "xHibiking",
		},
		"card": map[string]any{
			"url":         "https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw",
			"title":       "LLMを利用したクリプトbotに関する考察・注意点｜あいかわ　ひびき(Hibiki Aikawa)",
			"description": "こちらは botter／AI投資 Advent Calendar 2026 6日目の記事です。 あいかわと申します。 つい先日2ヶ月間かけて15ドルから20000ドルを超える水準まで資産を増やすことに成功し月次A級を達成しました。",
			"domain":      "note.com",
			"image": map[string]any{
				"url":    imageURL,
				"width":  float64(800),
				"height": float64(419),
			},
		},
	}
}

// fixtureYouTubeQuote is the F2 payload (x.com/zachdavis/status/… quoting
// poteto): the quote carries a YouTube card with no card_name and a null
// embed_card, so only the host rules can identify it as a player. The quote
// text repeats the video URL. Extracted from the real upstream response.
func fixtureYouTubeQuote(imageURL string) map[string]any {
	return map[string]any{
		"id":  "1000000000000000002",
		"url": "https://x.com/zachdavis/status/1000000000000000002",
		"text": "A lot of respect for Lauren and the ideas and energy she's brought to the agentic engineering discussion " +
			"but I think her concept of a software factory is the problem, not the answer. \n\n" +
			"> all of this can be done by engineers to improve their codebases so agents do the right thing by default.\n\n" +
			"That's just not a (good/useful) software factory? That's an individual workflow encoded into agents.",
		"created_at": "Mon, 07 Dec 2026 18:12:00 GMT",
		"author":     map[string]any{"name": "zachdavis", "screen_name": "zachdavis"},
		"quote": map[string]any{
			"id":  "2130043464859476063",
			"url": "https://x.com/poteto/status/2130043464859476063",
			"text": "a vague marketing term to sell you a product. it was maybe useful in the beginning, but it has succumb " +
				"to semantic diffusion and lost all meaning. it's far more useful to talk about actual concrete techniques " +
				"and primitives for the agentic era, which is what i cover in my talk\n\n" +
				"all of this can be done by engineers to improve their codebases so agents do the right thing by default. " +
				"the best and most cost effective ways to do so are deterministic: by improving your codebase, using " +
				"static analysis tools, and layering in verification\n\n" +
				"rules and skills and unstructured text should be reserved only for things that actually require agent judgment\n\n" +
				"https://www.youtube.com/watch?v=O_zcc6Xl12g&feature=youtu.be",
			"author": map[string]any{"name": "poteto", "screen_name": "poteto"},
			"card": map[string]any{
				"url":         "https://www.youtube.com/watch?v=O_zcc6Xl12g&feature=youtu.be",
				"title":       "All Code Is Slop (Except Mine) — Lauren Tan, SpaceXSI",
				"description": "11,000 pull requests in one month, with a revert rate around 0.5%. ...",
				"domain":      "www.youtube.com",
				"image": map[string]any{
					"url":    imageURL,
					"width":  float64(800),
					"height": float64(419),
				},
			},
		},
	}
}

func prepareFixture(t *testing.T, r *Renderer, raw map[string]any) []*cardNode {
	t.Helper()
	tweet := model.Normalize(raw)
	if tweet == nil {
		t.Fatal("fixture did not normalize")
	}
	nodes := flatten(tweet)
	r.prepareNodes(context.Background(), nodes)
	return nodes
}

// A5: with a link card, the body and translation lose the matching URL
// entirely; the domain appears only in the panel. F1 is the note.com post, F2
// is the quoted YouTube player.
func TestCardURLRemovedWithCard(t *testing.T) {
	r, imageURL := fixtureRenderer(t)
	f1 := prepareFixture(t, r, fixtureNoteCard(imageURL))
	main := f1[len(f1)-1]
	body := strings.Join(lineTexts(main.lines), "\n")
	translation := strings.Join(lineTexts(main.translation), "\n")
	for name, value := range map[string]string{"body": body, "translation": translation} {
		if strings.Contains(value, "https://") || strings.Contains(value, "note.com") {
			t.Fatalf("F1 %s still holds the card URL or domain: %q", name, value)
		}
	}
	if !strings.Contains(body, "考察・注意点") || !strings.Contains(body, "二日酔い") {
		t.Fatalf("F1 body lost its text: %q", body)
	}
	if main.linkDomain != "note.com" {
		t.Fatalf("F1 panel domain = %q", main.linkDomain)
	}

	f2 := prepareFixture(t, r, fixtureYouTubeQuote(imageURL))
	if len(f2) != 2 {
		t.Fatalf("F2 nodes = %d", len(f2))
	}
	quote := f2[0]
	quoteBody := strings.Join(lineTexts(quote.lines), "\n")
	if strings.Contains(quoteBody, "https://") || strings.Contains(quoteBody, "www.youtube.com") {
		t.Fatalf("F2 quote body still holds the card URL or domain: %q", quoteBody)
	}
	if !strings.Contains(quoteBody, "semantic") {
		t.Fatalf("F2 quote body lost its text: %q", quoteBody)
	}
	if quote.linkDomain != "www.youtube.com" {
		t.Fatalf("F2 panel domain = %q", quote.linkDomain)
	}
}

// The body must keep every non-matching URL as one atomic line: the UAX #14
// wrapper never sees it, and a too-wide URL is elided in the middle.
func TestCardURLAtomic(t *testing.T) {
	r := cardRenderer(t)
	long := "https://example.com/" + strings.Repeat("segment/", 12) + "end"
	lines := r.wrapParagraphs("看这个 "+long+" 谢谢", 1008, 34, 500)
	elided := 0
	for _, line := range lines {
		if strings.Contains(line.text, "https://") {
			t.Fatalf("URL was split across lines: %q", line.text)
		}
		if strings.Contains(line.text, "…") {
			elided++
			if len([]rune(line.text)) > urlLineRunes {
				t.Fatalf("elided URL is %d runes", len([]rune(line.text)))
			}
			if !strings.HasPrefix(line.text, "example.com") {
				t.Fatalf("elided URL lost its host: %q", line.text)
			}
		}
	}
	if elided != 1 {
		t.Fatalf("elided URL lines = %d in %#v", elided, lineTexts(lines))
	}
}

// A25: the F2 quote is 860px wide; its player cover is 820×461 and the whole
// panel stays inside 640–760, so it cannot push the card past 6000.
func TestCardPlayerQuoteHeight(t *testing.T) {
	r, imageURL := fixtureRenderer(t)
	nodes := prepareFixture(t, r, fixtureYouTubeQuote(imageURL))
	if len(nodes) != 2 {
		t.Fatalf("nodes = %d", len(nodes))
	}
	quote := nodes[0]
	if quote.linkKind != "player" {
		t.Fatalf("quote kind = %q", quote.linkKind)
	}
	if quote.linkImage == nil {
		t.Fatal("player cover missing")
	}
	bounds := quote.linkImage.Bounds()
	if bounds.Dx() != 820 || bounds.Dy() != 461 {
		t.Fatalf("cover = %v", bounds)
	}
	if quote.linkHeight < 640 || quote.linkHeight > 760 {
		t.Fatalf("panel height = %.1f", quote.linkHeight)
	}
	if len(quote.linkTitle) == 0 || len(quote.linkTitle) > 2 || len(quote.linkDesc) > 2 {
		t.Fatalf("title=%#v desc=%#v", quote.linkTitle, quote.linkDesc)
	}
	if quote.linkHeight > quote.height {
		t.Fatalf("panel %.1f taller than its node %.1f", quote.linkHeight, quote.height)
	}
}
