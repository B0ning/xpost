package card

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fogleman/gg"

	"xpost/internal/model"
	"xpost/internal/service"
	"xpost/internal/testutil"
)

func fontPaths(t *testing.T) (string, string) {
	t.Helper()
	medium := filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Medium.ttf")
	semibold := filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Semibold.ttf")
	return medium, semibold
}

// A4: a blank source line is one 16px paragraph gap, never an empty row.
func TestCardParagraphGap16(t *testing.T) {
	r := cardRenderer(t)
	for _, input := range []string{"a\n\nb", "\n\na\n\n\n\nb\n\n"} {
		lines := r.wrapParagraphs(input, 1008, 34, 500)
		if len(lines) != 2 || lines[0].text != "a" || lines[1].text != "b" {
			t.Fatalf("%q -> %#v", input, lineTexts(lines))
		}
		if lines[0].gap != 0 || lines[1].gap != paragraphGap {
			t.Fatalf("%q gaps = %.0f/%.0f", input, lines[0].gap, lines[1].gap)
		}
		if got := textBlockHeight(lines, 34); got != 34*2+paragraphGap {
			t.Fatalf("%q block height = %.1f", input, got)
		}
	}
}

// A sentence stop directly after a no-card URL hangs on the URL line; it must
// never become a line that holds nothing but "。".
func TestCardURLKeepsSentencePunctuation(t *testing.T) {
	r := cardRenderer(t)
	for _, input := range []string{
		"看这个 https://example.com/a。谢谢",
		"看这个 https://example.com/a 。 谢谢",
		"see https://example.com/a. thanks",
	} {
		lines := r.wrapParagraphs(input, 1008, 34, 500)
		urlLine := -1
		for i, line := range lines {
			if strings.Contains(line.text, "example.com") {
				urlLine = i
			}
			if trimmed := strings.TrimSpace(line.text); trimmed == "。" || trimmed == "." {
				t.Fatalf("%q left a punctuation-only line: %#v", input, lineTexts(lines))
			}
		}
		if urlLine < 0 {
			t.Fatalf("%q has no URL line: %#v", input, lineTexts(lines))
		}
		if !strings.HasSuffix(lines[urlLine].text, "。") && !strings.HasSuffix(lines[urlLine].text, ".") {
			t.Fatalf("%q URL line lost its stop: %q", input, lines[urlLine].text)
		}
	}
}

func TestCardSpacesProseAfterQuotedURL(t *testing.T) {
	const url = "https://x.test/中%25文?q=99%25人&n=(1)"
	lines := cardRenderer(t).wrapParagraphs("看「"+url+"」有99%的人", 1008, 34, 500)
	if got := strings.Join(lineTexts(lines), "\n"); !strings.HasSuffix(got, url+"」\n有 99% 的人") {
		t.Fatalf("quoted URL and following text = %q", got)
	}
}

// lineTexts flattens a laid-out block for string assertions; cardLine carries
// the paragraph gap, which the text checks do not care about.
func lineTexts(lines []cardLine) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line.text
	}
	return out
}

func testTweet() *model.Tweet {
	views := int64(1200)
	return &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1", Text: "主帖正文，用来验证 Go 卡片导出。",
		Likes: 10, Retweets: 2, Replies: 1, Views: &views,
		CreatedAt: "Tue, 26 Nov 2026 18:01:29 GMT",
		Author:    model.Author{Name: "主帖作者", ScreenName: "main"},
		Quote: &model.Tweet{
			ID: "2", Text: "第一层引用正文，字体应该保持正常。",
			Author: model.Author{Name: "引用作者", ScreenName: "quote"},
			Quote: &model.Tweet{
				ID: "3", Text: "第二层引用正文。",
				Author: model.Author{Name: "被引用作者", ScreenName: "nested"},
			},
		},
	}
}

func TestAuthorNameFallsBackToScreenNameWhenGlyphsAreMissing(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	missing := &model.Tweet{ID: "missing", Text: "body", Author: model.Author{Name: "𮭟", ScreenName: "kknmoe"}}
	node := flatten(missing)[0]
	renderer.prepareNode(context.Background(), node, []image.Image{nil})
	if node.name != "@kknmoe" {
		t.Fatalf("display name = %q, want visible screen-name fallback", node.name)
	}
	if node.handle != "" {
		t.Fatalf("handle = %q, want duplicate handle cleared", node.handle)
	}

	ordinary := &model.Tweet{ID: "ordinary", Text: "body", Author: model.Author{Name: "Alice", ScreenName: "alice"}}
	ordinaryNode := flatten(ordinary)[0]
	renderer.prepareNode(context.Background(), ordinaryNode, []image.Image{nil})
	if ordinaryNode.name != "Alice" || ordinaryNode.handle != "@alice" {
		t.Fatalf("ordinary author = name %q handle %q", ordinaryNode.name, ordinaryNode.handle)
	}
}

func TestRenderTimelineCard(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	data, err := renderer.Render(context.Background(), testTweet(), "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != width {
		t.Fatalf("width = %d", img.Bounds().Dx())
	}
	if img.Bounds().Dy() < 600 {
		t.Fatalf("height = %d", img.Bounds().Dy())
	}
}

func TestFaceWeightsUseDifferentFonts(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	if renderer.face(34, 500) == renderer.face(34, 600) {
		t.Fatal("medium and semibold faces must not be the same face")
	}
	if renderer.face(34, 900) != renderer.face(34, 600) {
		t.Fatal("all bold weights must resolve to the semibold face")
	}
}

func TestCoverCropsTopSixteenByNine(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	card, err := renderer.Render(context.Background(), testTweet(), "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	cover, err := CoverPNG(card)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(cover))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 1080 {
		t.Fatalf("cover width = %d", img.Bounds().Dx())
	}
	if img.Bounds().Dy() != 566 {
		t.Fatalf("cover height = %d", img.Bounds().Dy())
	}
}

func TestFormatTimestampCST(t *testing.T) {
	for _, raw := range []string{
		"Tue, 26 Nov 2026 18:01:29 GMT",
		"2026-11-26T18:01:29Z",
		"Wed Nov 26 18:01:29 +0000 2026",
	} {
		if got := formatTimestamp(raw); got != "2026/11/27 02:01:29" {
			t.Fatalf("%q -> %q", raw, got)
		}
	}
	if got := formatTimestamp("not a date"); got != "" {
		t.Fatalf("invalid date -> %q", got)
	}
}

func TestFlattenPutsParentBeforeMain(t *testing.T) {
	main := &model.Tweet{ID: "1", Text: "reply"}
	main.Parent = &model.Tweet{ID: "2", Text: "parent"}
	main.Parent.Parent = &model.Tweet{ID: "3", Text: "grandparent"}
	nodes := flatten(main)
	if len(nodes) != 3 {
		t.Fatalf("nodes = %d", len(nodes))
	}
	if nodes[0].tweet.ID != "3" || nodes[1].tweet.ID != "2" || !nodes[2].main {
		t.Fatalf("order = %s, %s, main=%v", nodes[0].tweet.ID, nodes[1].tweet.ID, nodes[2].main)
	}
}

func TestLinkPanelOwnerUsesDisplayedChains(t *testing.T) {
	hiddenParent := &model.Tweet{ID: "15"}
	hiddenBranch := &model.Tweet{ID: "16"}
	parent := &model.Tweet{ID: "11", Parent: &model.Tweet{ID: "12", Parent: &model.Tweet{ID: "13", Parent: hiddenParent}}, Quote: hiddenBranch}
	quote := &model.Tweet{ID: "17"}
	root := &model.Tweet{ID: "10", Parent: parent, Quote: &model.Tweet{ID: "14", Quote: quote}}
	for _, want := range []*model.Tweet{root, parent, quote} {
		if got := LinkPanelOwner(root, want.ID); got != want {
			t.Errorf("owner %s: got %v, want the displayed post", want.ID, got)
		}
	}
	for _, id := range []string{hiddenParent.ID, hiddenBranch.ID, "1"} {
		if got := LinkPanelOwner(root, id); got != nil {
			t.Errorf("non-displayed owner %s returned %s", id, got.ID)
		}
	}
}

func TestTranslationAddsCardHeight(t *testing.T) {
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	plain, err := renderer.Render(context.Background(), testTweet(), "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	translated := testTweet()
	translated.Translation = "这是译文：导出卡现在应显示译文、翻译标签和分隔线。" +
		"长译文会自动换行，并位于原文与媒体之间。"
	data, err := renderer.Render(context.Background(), translated, "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	plainImage, err := png.Decode(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	translatedImage, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if translatedImage.Bounds().Dy() <= plainImage.Bounds().Dy() {
		t.Fatalf("translation did not add height: plain=%d translated=%d", plainImage.Bounds().Dy(), translatedImage.Bounds().Dy())
	}
}

// The user's reading-order decision: translation first with a blue label, then
// the original under a theme-yellow (gold) label. The height uses the same block order.
func TestCardTranslationBeforeOriginal(t *testing.T) {
	r := cardRenderer(t)
	tweet := &model.Tweet{
		ID: "1", Text: "ORIGINAL", Translation: "TRANSLATED",
		Author: model.Author{Name: "A", ScreenName: "a"},
	}
	node := &cardNode{tweet: tweet, fontSize: bodySizeSub, lineHeight: bodyLineSub}
	r.prepareNode(context.Background(), node, nil)
	blocks := node.textBlocks()
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d", len(blocks))
	}
	if blocks[0].label != "译文" || blocks[0].labelColor != blueColor {
		t.Fatalf("first block = %#v", blocks[0])
	}
	if got := strings.Join(lineTexts(blocks[0].lines), "\n"); got != "TRANSLATED" {
		t.Fatalf("first block text = %q", got)
	}
	if blocks[1].label != "原文" || blocks[1].labelColor != goldColor {
		t.Fatalf("second block = %#v", blocks[1])
	}
	if got := strings.Join(lineTexts(blocks[1].lines), "\n"); got != "ORIGINAL" {
		t.Fatalf("second block text = %q", got)
	}
	want := node.bodyY + textBlocksHeight(blocks, node.lineHeight) + 10
	if node.height != want {
		t.Fatalf("height = %.1f, want %.1f", node.height, want)
	}
}

func TestCardSkipsTranslationThatOnlyDiffersByCJKSpacing(t *testing.T) {
	r := cardRenderer(t)
	tweet := &model.Tweet{
		ID: "1", Text: "用React开发，覆盖99%的人", Translation: "用 React 开发，覆盖 99% 的人",
		Author: model.Author{Name: "A", ScreenName: "a"},
	}
	node := &cardNode{tweet: tweet, fontSize: bodySizeSub, lineHeight: bodyLineSub}
	r.prepareNode(context.Background(), node, nil)
	blocks := node.textBlocks()
	if len(blocks) != 1 || blocks[0].label != "" {
		t.Fatalf("spacing-only translation should not add a block: %#v", blocks)
	}
	if got := strings.Join(lineTexts(blocks[0].lines), "\n"); got != tweet.Translation {
		t.Fatalf("card body = %q", got)
	}
}

func TestCardMarksOnlyFailedTranslations(t *testing.T) {
	tweet := &model.Tweet{Text: "English main post.", Lang: "en"}
	node := &cardNode{tweet: tweet, lines: []cardLine{{text: tweet.Text}}}
	if got := node.textBlocks()[0].label; got != "" {
		t.Fatalf("unattempted translation grew a label: %q", got)
	}
	tweet.TranslationFailed = true
	blocks := node.textBlocks()
	if len(blocks) != 1 || !strings.Contains(blocks[0].label, model.TranslationUnavailable) ||
		strings.Join(lineTexts(blocks[0].lines), "") != tweet.Text {
		t.Fatalf("failed translation lost the original or its notice: %+v", blocks)
	}
}

// Translation-only cards carry one body block: the translation, with no 原文
// label and no original text behind it.
func TestCardTranslationOnlyDropsOriginalBlock(t *testing.T) {
	r := cardRenderer(t)
	svc := service.New(service.Config{})
	tweet := &model.Tweet{
		ID: "1", Text: "ORIGINAL", Translation: "TRANSLATED",
		Author: model.Author{Name: "A", ScreenName: "a"},
	}
	projected := svc.Present(tweet, model.View{TranslationOnly: true})
	node := &cardNode{tweet: projected, fontSize: bodySizeSub, lineHeight: bodyLineSub}
	r.prepareNode(context.Background(), node, nil)
	blocks := node.textBlocks()
	if len(blocks) != 1 {
		t.Fatalf("blocks = %d, want only the translation", len(blocks))
	}
	if blocks[0].label != "" {
		t.Fatalf("translation-only card grew a label: %#v", blocks[0].label)
	}
	if got := strings.Join(lineTexts(blocks[0].lines), "\n"); got != "TRANSLATED" {
		t.Fatalf("card body = %q", got)
	}

	untranslated := svc.Present(&model.Tweet{
		ID: "2", Text: "still english", Lang: "en",
		Author: model.Author{Name: "A", ScreenName: "a"},
	}, model.View{TranslationOnly: true})
	node = &cardNode{tweet: untranslated, fontSize: bodySizeSub, lineHeight: bodyLineSub}
	r.prepareNode(context.Background(), node, nil)
	if got := strings.Join(lineTexts(node.textBlocks()[0].lines), "\n"); got != model.TranslationUnavailable {
		t.Fatalf("untranslated card body = %q", got)
	}
}

func TestFormatCountEnglishUnits(t *testing.T) {
	cases := map[int64]string{
		999:           "999",
		1000:          "1K",
		12345:         "12.3K",
		1_200_000:     "1.2M",
		2_000_000_000: "2B",
	}
	for input, want := range cases {
		if got := formatCount(input); got != want {
			t.Fatalf("formatCount(%d) = %q, want %q", input, got, want)
		}
	}
}

// A long-form article must not spill its whole body into the card: the preview
// is bounded by design so the post itself stays the focus.
func TestArticlePreviewIsBounded(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	body := make([]model.ArticleBlock, 0, 80)
	for i := 0; i < 80; i++ {
		body = append(body, model.ArticleBlock{Type: "p", Text: "这是一个很长的段落，用来确认导出卡不会把整篇文章都塞进去。"})
	}
	quote := &model.Tweet{
		ID: "2", Author: model.Author{Name: "Q", ScreenName: "q"},
		Text:    "https://x.com/i/article/1",
		Article: &model.Article{Title: "Meet the Cohort", URL: "https://x.com/i/article/1", Body: body},
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "Main", ScreenName: "main"}, Text: "主帖正文",
		Quote: quote,
	}
	nodes := flatten(tweet)
	if len(nodes) != 2 {
		t.Fatalf("nodes = %d", len(nodes))
	}
	r.prepareNodes(context.Background(), nodes)
	q := nodes[0]
	if len(q.articleTitle) == 0 || len(q.articleTitle) > 2 {
		t.Fatalf("article title lines = %#v", q.articleTitle)
	}
	if len(q.articleExcerpt) == 0 || len(q.articleExcerpt) > 3 {
		t.Fatalf("article excerpt lines = %#v", q.articleExcerpt)
	}
	if len(q.lines) != 0 {
		t.Fatalf("bare article url must not render as body text: %#v", q.lines)
	}
	if q.articleSource == "" {
		t.Fatal("article source label missing")
	}
}

func TestCardStaticGIFSizing(t *testing.T) {
	for _, mode := range []struct {
		name  string
		album bool
	}{
		{"default", false},
		{"telegram_album", true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				mediaType        string
				sourceW, sourceH int
				wantWidth, wantH float64
			}{
				{"gif", 296, 128, 1008, 1008 * (128.0 / 296)},
				{"GIF", 296, 128, 1008, 1008 * (128.0 / 296)},
				{"photo", 296, 128, 296, 128},
				{"video", 296, 128, 296, 128},
				// A 7:4 height-to-width ratio passes the tall-media filter but
				// exceeds the 1600px height cap at full width.
				{"gif", 300, 525, 1600.0 / 1.75, 1600},
			} {
				name := tc.mediaType + "_" + strconv.Itoa(tc.sourceW) + "x" + strconv.Itoa(tc.sourceH)
				t.Run(name, func(t *testing.T) {
					bounds := image.Rect(0, 0, tc.sourceW, tc.sourceH)
					var poster image.Image
					if strings.EqualFold(tc.mediaType, "gif") {
						var data bytes.Buffer
						frame := image.NewPaletted(bounds, color.Palette{color.Black, color.White})
						if err := gif.Encode(&data, frame, nil); err != nil {
							t.Fatal(err)
						}
						var err error
						poster, err = gif.Decode(&data)
						if err != nil {
							t.Fatal(err)
						}
					} else {
						poster = image.NewRGBA(bounds)
					}
					node := &cardNode{
						tweet:         &model.Tweet{Media: []model.Media{{Type: tc.mediaType}}},
						main:          true,
						telegramAlbum: mode.album,
					}
					r := &Renderer{}
					r.prepareNode(context.Background(), node, []image.Image{nil, poster})
					if len(node.media) != 1 || node.omitted != 0 {
						t.Fatalf("media count = %d, omitted = %d; want 1, 0", len(node.media), node.omitted)
					}
					if hint := node.mediaHint(); hint != "" {
						t.Fatalf("single media hint = %q, want empty", hint)
					}
					media := node.media[0]
					if math.Abs(media.width-tc.wantWidth) > 1e-9 || math.Abs(media.height-tc.wantH) > 1e-9 {
						t.Fatalf("media geometry = %g×%g, want %g×%g", media.width, media.height, tc.wantWidth, tc.wantH)
					}
				})
			}
		})
	}
}

// Keep the legacy tall-photo filter and Telegram album omission for posts
// with reply context; the standalone row is tested separately below.
func TestTelegramAlbumCardOmitsMultiPhotoNodes(t *testing.T) {
	r := cardRenderer(t)
	media := []model.Media{
		{Type: "photo", URL: "https://pbs.twimg.com/media/HZi2Iu3aAAAxfWh.jpg?name=orig", Width: 724, Height: 1376},
		{Type: "photo", URL: "https://pbs.twimg.com/media/HZi2I6Ma8AAfOaj.jpg?name=orig", Width: 720, Height: 1372},
		{Type: "photo", URL: "https://pbs.twimg.com/media/HZi2JFtbsAAjVm7.jpg?name=orig", Width: 1324, Height: 2294},
	}
	avatar := image.NewRGBA(image.Rect(0, 0, 10, 10))
	images := make([]image.Image, 4)
	images[0] = avatar
	for i, item := range media {
		images[i+1] = image.NewRGBA(image.Rect(0, 0, int(item.Width), int(item.Height)))
	}
	makeTweet := func(items []model.Media) *model.Tweet {
		return &model.Tweet{
			ID: "2132654694128648394", Text: "JEPA", Author: model.Author{Name: "A", ScreenName: "a"},
			ReplyingTo: &model.ReplyTarget{ID: "parent"},
			Media:      append([]model.Media(nil), items...),
		}
	}
	// Web/-p cards for replies still filter the first two tall originals.
	common := &cardNode{tweet: makeTweet(media), main: true, fontSize: bodySizeMain, lineHeight: bodyLineMain}
	r.prepareNode(context.Background(), common, images)
	if len(common.media) != 1 || common.omitted != 2 || common.media[0].image != images[3] {
		t.Fatalf("default card = media %d omitted %d, want only third", len(common.media), common.omitted)
	}
	// Telegram album card: all three post photos are in the rich fold album;
	// the card omits them and points at the fold.
	album := &cardNode{tweet: makeTweet(media), main: true, fontSize: bodySizeMain, lineHeight: bodyLineMain, telegramAlbum: true}
	r.prepareNode(context.Background(), album, images)
	if len(album.media) != 0 || album.omitted != 3 {
		t.Fatalf("album card = media %d omitted %d, want no photos and 3 omitted", len(album.media), album.omitted)
	}
	// Single photo keeps the existing ratio rule (and stays visible when it fits).
	singleImage := image.NewRGBA(image.Rect(0, 0, 1200, 800))
	single := &cardNode{tweet: makeTweet([]model.Media{{
		Type: "photo", URL: "https://pbs.twimg.com/media/single.jpg", Width: 1200, Height: 800,
	}}), main: true, fontSize: bodySizeMain, lineHeight: bodyLineMain, telegramAlbum: true}
	r.prepareNode(context.Background(), single, []image.Image{avatar, singleImage})
	if len(single.media) != 1 || single.omitted != 0 || single.media[0].image != singleImage {
		t.Fatalf("single photo card = media %d omitted %d", len(single.media), single.omitted)
	}
	// Every node is evaluated independently: a quoted post with two photos
	// omits its own photos in album mode too.
	quoteTweet := makeTweet(media[:2])
	quoteTweet.ID = "quote"
	parentTweet := makeTweet(nil)
	parentTweet.Quote = quoteTweet
	nodes := flatten(parentTweet)
	if len(nodes) != 2 {
		t.Fatalf("flatten nodes = %d", len(nodes))
	}
	quote := nodes[0]
	quote.telegramAlbum = true
	quote.fontSize, quote.lineHeight = bodySizeSub, bodyLineSub
	r.prepareNode(context.Background(), quote, images[:3])
	if len(quote.media) != 0 || quote.omitted != 2 {
		t.Fatalf("quote album card = media %d omitted %d", len(quote.media), quote.omitted)
	}
	// Videos and link previews are not post photos and are not removed with the
	// photo album.
	mixed := makeTweet(append(append([]model.Media(nil), media[:2]...), model.Media{
		Type: "video", URL: "https://video.twimg.com/v.mp4", Thumb: "https://pbs.twimg.com/thumb.jpg",
	}))
	mixed.LinkCard = &model.LinkCard{
		URL: "https://example.com/x", Domain: "example.com", Title: "link", Image: "https://pbs.twimg.com/card_img/1",
	}
	videoThumb := image.NewRGBA(image.Rect(0, 0, 640, 360))
	linkThumb := image.NewRGBA(image.Rect(0, 0, 320, 168))
	mixedNode := &cardNode{tweet: mixed, main: true, fontSize: bodySizeMain, lineHeight: bodyLineMain, telegramAlbum: true}
	r.prepareNode(context.Background(), mixedNode, []image.Image{avatar, images[1], images[2], videoThumb, linkThumb})
	if len(mixedNode.media) != 1 || mixedNode.omitted != 2 || mixedNode.media[0].image != videoThumb {
		t.Fatalf("mixed album card = media %d omitted %d, want video only", len(mixedNode.media), mixedNode.omitted)
	}
	if mixedNode.linkImage == nil {
		t.Fatal("link preview thumbnail was removed with the photo album")
	}
}

// A tall video thumbnail (464x848, ratio ≈ 1.8276 > 1.8) is omitted from the
// card as a video, not reported as a photo: the post has no images at all.
func TestTallVideoThumbHintNamesVideo(t *testing.T) {
	r := cardRenderer(t)
	tweet := &model.Tweet{
		ID: "2133732569195933887", Text: "video", Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Media: []model.Media{{
			Type: "video", URL: "https://video.twimg.com/amplify_video/1/vid/avc1/464x848/clip.mp4",
			Thumb: "https://pbs.twimg.com/amplify_video_thumb/1.jpg", Width: 464, Height: 848,
		}},
	}
	images := []image.Image{nil, image.NewRGBA(image.Rect(0, 0, 464, 848))}
	node := flatten(tweet)[0]
	node.standalone, node.telegramAlbum = tweet.IsStandalone(), true
	r.prepareNode(context.Background(), node, images)
	if len(node.media) != 0 || node.omitted != 1 {
		t.Fatalf("tall video: media=%d omitted=%d, want 0/1", len(node.media), node.omitted)
	}
	if got := node.mediaHint(); got != "共 1 个视频，点击折叠回复查看" {
		t.Fatalf("album video hint = %q", got)
	}
	node.noFold = true
	if got := node.mediaHint(); got != "1 个视频未显示，请查看原帖" {
		t.Fatalf("noFold video hint = %q", got)
	}
}

// More than one GIF in a node stays in the folded reply: the static card
// draws none and names GIFs in the hint, independent of the album mode.
func TestMultiGIFCardOmitsGIFsAndNamesThem(t *testing.T) {
	r := cardRenderer(t)
	gifs := []model.Media{
		{Type: "gif", URL: "https://pbs.twimg.com/tweet_video_thumb/g1.jpg", Width: 480, Height: 480},
		{Type: "GIF", URL: "https://pbs.twimg.com/tweet_video_thumb/g2.jpg", Width: 400, Height: 400},
		{Type: "gif", URL: "https://pbs.twimg.com/tweet_video_thumb/g3.jpg", Width: 480, Height: 480},
		{Type: "Gif", URL: "https://pbs.twimg.com/tweet_video_thumb/g4.jpg", Width: 400, Height: 400},
	}
	images := make([]image.Image, 5)
	for index := range gifs {
		images[index+1] = image.NewRGBA(image.Rect(0, 0, 480, 480))
	}
	tweet := &model.Tweet{
		ID: "2134124679422193754", Text: "gifs", Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Media: gifs,
	}
	album := flatten(tweet)[0]
	album.standalone, album.telegramAlbum = tweet.IsStandalone(), true
	r.prepareNode(context.Background(), album, images)
	if len(album.media) != 0 || album.omitted != 4 {
		t.Fatalf("album 4 GIFs: media=%d omitted=%d, want 0/4", len(album.media), album.omitted)
	}
	if got := album.mediaHint(); got != "共 4 个 GIF，点击折叠回复查看" {
		t.Fatalf("album 4 GIF hint = %q", got)
	}
	web := flatten(tweet)[0]
	web.standalone = tweet.IsStandalone()
	r.prepareNode(context.Background(), web, images)
	if len(web.media) != 0 || web.omitted != 4 {
		t.Fatalf("web 4 GIFs: media=%d omitted=%d, want 0/4", len(web.media), web.omitted)
	}
	if got := web.mediaHint(); got != "4 个 GIF 未显示，请查看原帖" {
		t.Fatalf("web 4 GIF hint = %q", got)
	}

	// Quotes and parents follow the same GIF rule; a lone GIF still draws.
	quoteTweet := &model.Tweet{
		ID: "quote", Text: "quote", Author: model.Author{Name: "Alice", ScreenName: "alice"}, Media: gifs[:2],
	}
	parentTweet := &model.Tweet{
		ID: "parent", Text: "parent", Author: model.Author{Name: "Alice", ScreenName: "alice"}, Media: gifs[2:3],
	}
	parentTweet.Quote = quoteTweet
	nodes := flatten(parentTweet)
	if len(nodes) != 2 {
		t.Fatalf("flatten nodes = %d", len(nodes))
	}
	r.prepareNode(context.Background(), nodes[0], images[:3])
	if len(nodes[0].media) != 0 || nodes[0].omitted != 2 || nodes[0].mediaHint() != "2 个 GIF 未显示，请查看原帖" {
		t.Fatalf("quote 2 GIFs: media=%d omitted=%d hint=%q", len(nodes[0].media), nodes[0].omitted, nodes[0].mediaHint())
	}
	r.prepareNode(context.Background(), nodes[1], []image.Image{nil, images[3]})
	if len(nodes[1].media) != 1 || nodes[1].omitted != 0 || nodes[1].mediaHint() != "" {
		t.Fatalf("parent single GIF: media=%d omitted=%d hint=%q", len(nodes[1].media), nodes[1].omitted, nodes[1].mediaHint())
	}
}

// GIF thumbnails that the card will not draw are never downloaded.
func TestMultiGIFCardSkipsGIFDownloads(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		requests = append(requests, req.URL.RequestURI())
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()
	medium, semibold := fontPaths(t)
	r := New(Config{
		FontFile: medium, SemiboldFile: semibold, Client: testutil.MediaClient(upstream, testutil.MediaHost),
		AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
	})
	if err := r.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	tweet := &model.Tweet{ID: "2134124679422193754", Text: "gifs", Author: model.Author{Name: "Alice", ScreenName: "alice"}}
	for index := range 4 {
		target := testutil.MediaOrigin + "/gif/" + strconv.Itoa(index)
		tweet.Media = append(tweet.Media, model.Media{
			Type: "gif", URL: target, Thumb: target, Width: 480, Height: 480,
		})
	}
	for _, album := range []bool{true, false} {
		if _, err := r.RenderWithOptions(context.Background(), tweet, "", RenderOptions{Standalone: true, TelegramAlbum: album}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 0 {
		t.Fatalf("omitted GIF thumbnails were downloaded: %v", requests)
	}
}

func TestMixedOmittedMediaHintListsTypes(t *testing.T) {
	r := cardRenderer(t)
	photo := model.Media{Type: "photo", URL: "https://pbs.twimg.com/media/p.jpg", Width: 1200, Height: 800}
	gif := model.Media{Type: "gif", URL: "https://pbs.twimg.com/tweet_video_thumb/g.jpg", Width: 480, Height: 480}
	tallVideo := model.Media{
		Type: "video", URL: "https://video.twimg.com/v.mp4", Thumb: "https://pbs.twimg.com/thumb.jpg",
		Width: 464, Height: 848,
	}
	photoImage := image.NewRGBA(image.Rect(0, 0, 1200, 800))
	gifImage := image.NewRGBA(image.Rect(0, 0, 480, 480))
	videoImage := image.NewRGBA(image.Rect(0, 0, 464, 848))
	prepare := func(tweet *model.Tweet, images []image.Image) *cardNode {
		node := flatten(tweet)[0]
		node.standalone, node.telegramAlbum = tweet.IsStandalone(), true
		r.prepareNode(context.Background(), node, images)
		return node
	}

	t.Run("one photo and two gifs keeps the photo", func(t *testing.T) {
		tweet := &model.Tweet{ID: "1", Text: "mixed", Author: model.Author{Name: "Alice"}, Media: []model.Media{photo, gif, gif}}
		node := prepare(tweet, []image.Image{nil, photoImage, gifImage, gifImage})
		if len(node.media) != 1 || node.omitted != 2 || node.omittedMedia.photos != 0 || node.omittedMedia.gifs != 2 {
			t.Fatalf("media=%d omitted=%d counts=%+v", len(node.media), node.omitted, node.omittedMedia)
		}
		if got := node.mediaHint(); got != "另有 2 个 GIF，请在折叠正文中查看" {
			t.Fatalf("hint = %q", got)
		}
	})

	t.Run("four mixed media are all omitted", func(t *testing.T) {
		tweet := &model.Tweet{
			ID: "1", Text: "mixed", Author: model.Author{Name: "Alice"},
			Media: []model.Media{photo, tallVideo, gif, gif},
		}
		node := prepare(tweet, []image.Image{nil, photoImage, videoImage, gifImage, gifImage})
		if len(node.media) != 0 || node.omitted != 4 || node.omittedMedia.photos != 1 ||
			node.omittedMedia.videos != 1 || node.omittedMedia.gifs != 2 {
			t.Fatalf("media=%d omitted=%d counts=%+v", len(node.media), node.omitted, node.omittedMedia)
		}
		if got := node.mediaHint(); got != "共 1 张图片、1 个视频、2 个 GIF，点击折叠回复查看" {
			t.Fatalf("hint = %q", got)
		}
	})

	t.Run("no media drawn uses the total form", func(t *testing.T) {
		tweet := &model.Tweet{
			ID: "1", Text: "mixed", Author: model.Author{Name: "Alice"},
			Media: []model.Media{tallVideo, gif, gif},
		}
		node := prepare(tweet, []image.Image{nil, videoImage, gifImage, gifImage})
		if len(node.media) != 0 || node.omitted != 3 {
			t.Fatalf("media=%d omitted=%d", len(node.media), node.omitted)
		}
		if got := node.mediaHint(); got != "共 1 个视频、2 个 GIF，点击折叠回复查看" {
			t.Fatalf("hint = %q", got)
		}
	})
}

func TestOmittedMediaCountsFollowEachSkipReason(t *testing.T) {
	r := cardRenderer(t)
	t.Run("failed downloads", func(t *testing.T) {
		tweet := &model.Tweet{ID: "1", Text: "x", Author: model.Author{Name: "Alice"}, Media: []model.Media{
			{Type: "photo", URL: "https://pbs.twimg.com/p.jpg"},
			{Type: "video", URL: "https://video.twimg.com/v.mp4"},
			{Type: "gif", URL: "https://pbs.twimg.com/g.jpg"},
		}}
		node := flatten(tweet)[0]
		node.standalone, node.telegramAlbum = tweet.IsStandalone(), true
		r.prepareNode(context.Background(), node, []image.Image{nil, nil, nil, nil})
		if len(node.media) != 0 || node.omitted != 3 {
			t.Fatalf("media=%d omitted=%d", len(node.media), node.omitted)
		}
		if got := node.mediaHint(); got != "共 1 张图片、1 个视频、1 个 GIF，点击折叠回复查看" {
			t.Fatalf("hint = %q", got)
		}
	})
	t.Run("height budget omits a video", func(t *testing.T) {
		tall := image.NewRGBA(image.Rect(0, 0, 1200, 1800))
		tweet := &model.Tweet{ID: "1", Text: "x", Author: model.Author{Name: "Alice"}, Media: []model.Media{
			{Type: "video", URL: "https://video.twimg.com/1.mp4"},
			{Type: "video", URL: "https://video.twimg.com/2.mp4"},
		}}
		node := flatten(tweet)[0]
		node.standalone, node.telegramAlbum = tweet.IsStandalone(), true
		r.prepareNode(context.Background(), node, []image.Image{nil, tall, tall})
		if len(node.media) != 1 || node.omitted != 1 || node.omittedMedia.videos != 1 {
			t.Fatalf("media=%d omitted=%d counts=%+v", len(node.media), node.omitted, node.omittedMedia)
		}
		if got := node.mediaHint(); got != "另有 1 个视频，请在折叠正文中查看" {
			t.Fatalf("hint = %q", got)
		}
	})
	t.Run("over max media counts every type", func(t *testing.T) {
		tweet := &model.Tweet{ID: "1", Text: "x", Author: model.Author{Name: "Alice"}, Media: []model.Media{
			{Type: "photo"}, {Type: "photo"}, {Type: "photo"}, {Type: "video"}, {Type: "gif"},
		}}
		node := flatten(tweet)[0]
		// A reply keeps the legacy >maxMedia path; standalone >3 is covered separately.
		node.standalone, node.telegramAlbum = false, true
		r.prepareNode(context.Background(), node, make([]image.Image, 6))
		if len(node.media) != 0 || node.omitted != 5 {
			t.Fatalf("media=%d omitted=%d", len(node.media), node.omitted)
		}
		if got := node.mediaHint(); got != "共 3 张图片、1 个视频、1 个 GIF，点击折叠回复查看" {
			t.Fatalf("hint = %q", got)
		}
	})
	t.Run("album photo omission and multi GIF rule count separately", func(t *testing.T) {
		tweet := &model.Tweet{ID: "1", Text: "x", Author: model.Author{Name: "Alice"}, Media: []model.Media{
			{Type: "photo"}, {Type: "photo"}, {Type: "gif"}, {Type: "gif"},
		}}
		node := flatten(tweet)[0]
		// A reply keeps the album-photo and multi-GIF omissions separate.
		node.standalone, node.telegramAlbum = false, true
		r.prepareNode(context.Background(), node, make([]image.Image, 5))
		if len(node.media) != 0 || node.omitted != 4 {
			t.Fatalf("media=%d omitted=%d", len(node.media), node.omitted)
		}
		if got := node.mediaHint(); got != "共 2 张图片、2 个 GIF，点击折叠回复查看" {
			t.Fatalf("hint = %q", got)
		}
	})
}

func TestStandalonePhotoRowCounts(t *testing.T) {
	r := cardRenderer(t)
	for _, caption := range []string{"", "caption"} {
		for count := 0; count <= 4; count++ {
			tweet := &model.Tweet{Text: caption, Replies: 22, Media: make([]model.Media, count)}
			images := make([]image.Image, count+1)
			for i := range tweet.Media {
				tweet.Media[i] = model.Media{Type: "photo", URL: "https://pbs.twimg.com/a.jpg"}
				images[i+1] = image.NewRGBA(image.Rect(0, 40, 100, 245)) // beyond the legacy tall cutoff
			}
			node := flatten(tweet)[0]
			node.standalone, node.telegramAlbum = tweet.IsStandalone(), true
			r.prepareNode(context.Background(), node, images)
			shown := count
			if count > 3 {
				shown = 0
			}
			if len(node.media) != shown || node.omitted != count-shown {
				t.Fatalf("caption %q, %d photos: drawn %d, omitted %d", caption, count, len(node.media), node.omitted)
			}
			if count > 3 {
				if node.omittedMedia.photos != 4 || node.mediaHint() != "共 4 张图片，点击折叠回复查看" {
					t.Fatalf("caption %q, %d photos: counts=%+v hint=%q", caption, count, node.omittedMedia, node.mediaHint())
				}
			} else if hint := node.mediaHint(); hint != "" {
				t.Fatalf("caption %q, %d photos: unexpected hint %q", caption, count, hint)
			}
			if (len(node.lines) > 0) != (caption != "") {
				t.Fatalf("caption %q, %d photos: text %#v", caption, count, node.lines)
			}
			for i, m := range node.media {
				if m.image != images[i+1] {
					t.Fatalf("photo %d is out of source order", i)
				}
			}
		}
	}
	t.Run("community note retains album omission", func(t *testing.T) {
		tweet := &model.Tweet{
			Text: "caption", CommunityNote: &model.CommunityNote{Text: "context"},
			Media: []model.Media{{Type: "photo"}, {Type: "photo"}},
		}
		node := flatten(tweet)[0]
		node.standalone, node.telegramAlbum = tweet.IsStandalone(), true
		photo := image.NewRGBA(image.Rect(0, 0, 40, 100))
		r.prepareNode(context.Background(), node, []image.Image{nil, photo, photo})
		if len(node.media) != 0 || node.omitted != len(tweet.Media) {
			t.Fatalf("community-note card drew %d photos and omitted %d, want all photos in the fold only", len(node.media), node.omitted)
		}
	})
}

func TestStandalonePhotoRowPixelsAndDownloads(t *testing.T) {
	colors := []color.RGBA{{R: 255, A: 255}, {G: 255, A: 255}, {B: 255, A: 255}}
	widths := []int{100, 120, 110}
	var mu sync.Mutex
	requests := map[string]int{}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		requests[req.URL.RequestURI()]++
		mu.Unlock()
		i, err := strconv.Atoi(strings.TrimPrefix(req.URL.Path, "/original/"))
		if err != nil || i < 0 || i >= len(widths) || req.URL.Query().Get("name") != "orig" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		img := image.NewRGBA(image.Rect(0, 0, widths[i], 250))
		draw.Draw(img, img.Bounds(), image.NewUniform(colors[i]), image.Point{}, draw.Src)
		_ = png.Encode(w, img)
	}))
	defer upstream.Close()
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold, Client: testutil.MediaClient(upstream, testutil.MediaHost), AllowedHosts: map[string]struct{}{testutil.MediaHost: {}}})
	photoMedia := func(i int) model.Media {
		return model.Media{
			Type: "photo", URL: testutil.MediaOrigin + "/original/" + strconv.Itoa(i) + "?name=orig",
			Thumb: testutil.MediaOrigin + "/thumb/" + strconv.Itoa(i), Width: 99, Height: 99,
		}
	}
	tweet := &model.Tweet{ID: "1", Text: "caption", Author: model.Author{Name: "Alice"}, Replies: 22}
	for i := range 3 {
		tweet.Media = append(tweet.Media, photoMedia(i))
	}
	data, err := r.RenderWithOptions(context.Background(), tweet, "", RenderOptions{Standalone: true, TelegramAlbum: true})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	// 100:120:110 widths over 1008px give cumulative boundaries 305, 672, 1008.
	// All three are 250px tall upstream, so the planned row is 764px high.
	const rowTop, rowHeight = 282, 764
	bounds := []int{36, 341, 708, 1044}
	for i, want := range colors {
		for _, x := range []int{bounds[i], bounds[i+1] - 1} {
			for _, y := range []int{rowTop, rowTop + rowHeight - 1} {
				if got := img.At(x, y); !rgbaEqual(got, want) {
					t.Fatalf("photo %d pixel (%d,%d) = %v, want %v", i, x, y, got, want)
				}
			}
		}
	}
	if !rgbaEqual(img.At(bounds[0]-1, rowTop), bgColor) || !rgbaEqual(img.At(bounds[3], rowTop), bgColor) ||
		!rgbaEqual(img.At(bounds[0], rowTop+rowHeight), bgColor) {
		t.Fatal("row exceeded planned dimensions or outer margins")
	}
	// A standalone post over the media cap keeps every item in the fold: a
	// captioned four-photo post must not fetch originals or thumbnails.
	four := &model.Tweet{ID: "2", Text: "caption", Author: model.Author{Name: "Alice"}, Replies: 22}
	for i := range 4 {
		four.Media = append(four.Media, photoMedia(i))
	}
	for _, caption := range []string{"caption", ""} {
		four.Text = caption
		if _, err := r.RenderWithOptions(context.Background(), four, "", RenderOptions{Standalone: true, TelegramAlbum: true}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("four-media card added downloads: %v", requests)
	}
	for i := range 3 {
		if requests["/original/"+strconv.Itoa(i)+"?name=orig"] != 1 {
			t.Fatalf("did not fetch only the first three originals once: %v", requests)
		}
	}
	for _, extra := range []string{"/original/3?name=orig", "/thumb/0", "/thumb/1", "/thumb/2", "/thumb/3"} {
		if requests[extra] != 0 {
			t.Fatalf("unexpected four-media request %s: %v", extra, requests)
		}
	}
}

func TestStandaloneMediaOverThreeOmitsAll(t *testing.T) {
	r := cardRenderer(t)
	photo := model.Media{Type: "photo", URL: "https://pbs.twimg.com/media/p.jpg", Width: 100, Height: 100}
	gif := model.Media{Type: "gif", URL: "https://pbs.twimg.com/tweet_video_thumb/g.jpg", Width: 100, Height: 100}
	video := model.Media{
		Type: "video", URL: "https://video.twimg.com/v.mp4", Thumb: "https://pbs.twimg.com/thumb.jpg",
		Width: 100, Height: 100,
	}
	prepare := func(tweet *model.Tweet, album bool) *cardNode {
		node := flatten(tweet)[0]
		node.standalone, node.telegramAlbum = true, album
		images := make([]image.Image, len(tweet.Media)+1)
		for i := range tweet.Media {
			images[i+1] = image.NewRGBA(image.Rect(0, 0, 100, 100))
		}
		r.prepareNode(context.Background(), node, images)
		return node
	}

	t.Run("four photos with caption", func(t *testing.T) {
		tweet := &model.Tweet{
			ID: "1", Text: "caption", Author: model.Author{Name: "Alice", ScreenName: "alice"},
			Media: []model.Media{photo, photo, photo, photo},
		}
		album := prepare(tweet, true)
		if len(album.media) != 0 || album.omitted != 4 || album.omittedMedia.photos != 4 || album.photoRow {
			t.Fatalf("album media=%d omitted=%d counts=%+v row=%v",
				len(album.media), album.omitted, album.omittedMedia, album.photoRow)
		}
		if got := album.mediaHint(); got != "共 4 张图片，点击折叠回复查看" {
			t.Fatalf("album hint = %q", got)
		}
		album.noFold = true
		if got := album.mediaHint(); got != "4 张图片未显示，请查看原帖" {
			t.Fatalf("noFold hint = %q", got)
		}
		web := prepare(tweet, false)
		if len(web.media) != 0 || web.omitted != 4 || web.omittedMedia.photos != 4 {
			t.Fatalf("web media=%d omitted=%d counts=%+v", len(web.media), web.omitted, web.omittedMedia)
		}
		if got := web.mediaHint(); got != "4 张图片未显示，请查看原帖" {
			t.Fatalf("web hint = %q", got)
		}
	})

	t.Run("three photos and one video", func(t *testing.T) {
		tweet := &model.Tweet{
			ID: "1", Text: "mixed", Author: model.Author{Name: "Alice", ScreenName: "alice"},
			Media: []model.Media{photo, photo, photo, video},
		}
		album := prepare(tweet, true)
		if len(album.media) != 0 || album.omitted != 4 ||
			album.omittedMedia.photos != 3 || album.omittedMedia.videos != 1 {
			t.Fatalf("album media=%d omitted=%d counts=%+v",
				len(album.media), album.omitted, album.omittedMedia)
		}
		if got := album.mediaHint(); got != "共 3 张图片、1 个视频，点击折叠回复查看" {
			t.Fatalf("album hint = %q", got)
		}
		web := prepare(tweet, false)
		if got := web.mediaHint(); got != "3 张图片、1 个视频未显示，请查看原帖" {
			t.Fatalf("web hint = %q", got)
		}
	})

	t.Run("two photos and two GIFs", func(t *testing.T) {
		tweet := &model.Tweet{
			ID: "1", Text: "mixed", Author: model.Author{Name: "Alice", ScreenName: "alice"},
			Media: []model.Media{photo, photo, gif, gif},
		}
		album := prepare(tweet, true)
		if len(album.media) != 0 || album.omitted != 4 ||
			album.omittedMedia.photos != 2 || album.omittedMedia.gifs != 2 {
			t.Fatalf("album media=%d omitted=%d counts=%+v",
				len(album.media), album.omitted, album.omittedMedia)
		}
		if got := album.mediaHint(); got != "共 2 张图片、2 个 GIF，点击折叠回复查看" {
			t.Fatalf("album hint = %q", got)
		}
		web := prepare(tweet, false)
		if got := web.mediaHint(); got != "2 张图片、2 个 GIF 未显示，请查看原帖" {
			t.Fatalf("web hint = %q", got)
		}
	})

	t.Run("attached blocks and sensitive flag keep the cap", func(t *testing.T) {
		tweet := &model.Tweet{
			ID: "1", Text: "caption", Author: model.Author{Name: "Alice", ScreenName: "alice"},
			Media:             []model.Media{photo, photo, photo, photo},
			PossiblySensitive: true,
			Poll: &model.Poll{
				Options:    []model.PollOption{{Label: "A", Votes: 1, Percentage: 100}},
				TotalVotes: 1,
			},
			Article:       &model.Article{ID: "9", Title: "文", Body: []model.ArticleBlock{{Type: "p", Text: "正文"}}},
			LinkCard:      &model.LinkCard{URL: "https://example.com/a", Domain: "example.com", Title: "Link"},
			CommunityNote: &model.CommunityNote{Text: "note"},
		}
		album := prepare(tweet, true)
		if len(album.media) != 0 || album.omitted != 4 || album.omittedMedia.photos != 4 {
			t.Fatalf("media=%d omitted=%d counts=%+v", len(album.media), album.omitted, album.omittedMedia)
		}
		if got := album.mediaHint(); got != "共 4 张图片，点击折叠回复查看" {
			t.Fatalf("hint = %q", got)
		}
	})
}

func TestNonStandaloneFourPhotosKeepLegacyRules(t *testing.T) {
	r := cardRenderer(t)
	photos := make([]model.Media, 4)
	for i := range photos {
		photos[i] = model.Media{Type: "photo", URL: "https://pbs.twimg.com/p.jpg", Width: 100, Height: 100}
	}
	main := &model.Tweet{
		ID: "1", Text: "main", Author: model.Author{Name: "Main", ScreenName: "main"},
		Quote: &model.Tweet{
			ID: "2", Text: "quote", Author: model.Author{Name: "Quote", ScreenName: "quote"}, Media: photos,
		},
	}
	images := make([]image.Image, len(photos)+1)
	for i := range images {
		images[i] = image.NewRGBA(image.Rect(0, 0, 100, 100))
	}
	web := flatten(main)[0]
	if web.standalone {
		t.Fatal("quote node must not be standalone")
	}
	web.telegramAlbum = false
	r.prepareNode(context.Background(), web, images)
	if len(web.media) != 4 || web.omitted != 0 || web.mediaHint() != "" {
		t.Fatalf("web quote media=%d omitted=%d hint=%q", len(web.media), web.omitted, web.mediaHint())
	}
	album := flatten(main)[0]
	album.telegramAlbum = true
	r.prepareNode(context.Background(), album, images)
	if len(album.media) != 0 || album.omitted != 4 || album.omittedMedia.photos != 4 {
		t.Fatalf("album quote media=%d omitted=%d counts=%+v",
			len(album.media), album.omitted, album.omittedMedia)
	}
	if got := album.mediaHint(); got != "共 4 张图片，点击折叠回复查看" {
		t.Fatalf("album quote hint = %q", got)
	}
}

func TestOmittedHintUsesPanelGap(t *testing.T) {
	photoColor := color.RGBA{R: 200, G: 80, B: 40, A: 255}
	photo := image.NewRGBA(image.Rect(0, 0, 100, 100))
	draw.Draw(photo, photo.Bounds(), image.NewUniform(photoColor), image.Point{}, draw.Src)
	var photoPNG bytes.Buffer
	if err := png.Encode(&photoPNG, photo); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "image/png")
		_, _ = w.Write(photoPNG.Bytes())
	}))
	defer server.Close()
	medium, semibold := fontPaths(t)
	r := New(Config{
		FontFile: medium, SemiboldFile: semibold, Client: testutil.MediaClient(server, testutil.MediaHost),
		AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
	})
	if err := r.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	photoMedia := model.Media{Type: "photo", URL: testutil.MediaOrigin + "/photo.png", Width: 100, Height: 100}
	gifMedia := model.Media{Type: "gif", URL: testutil.MediaOrigin + "/gif.jpg", Width: 100, Height: 100}
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{photoMedia, gifMedia, gifMedia},
	}
	node := flatten(tweet)[0]
	node.standalone, node.telegramAlbum = true, true
	r.prepareNode(context.Background(), node, []image.Image{nil, photo, photo, photo})
	if len(node.media) != 1 || node.omitted != 2 || node.omittedMedia.gifs != 2 {
		t.Fatalf("media=%d omitted=%d counts=%+v", len(node.media), node.omitted, node.omittedMedia)
	}
	const wantGap = 12.0
	if panelGap != wantGap {
		t.Fatalf("panelGap = %g, want %g", panelGap, wantGap)
	}
	if want := node.bodyY + node.media[0].height + 2*wantGap + 34 + 10; node.height != want {
		t.Fatalf("height = %.1f, want %.1f with %gpx media→hint gap", node.height, want, wantGap)
	}
	data, err := r.RenderWithOptions(context.Background(), tweet, "", RenderOptions{Standalone: true, TelegramAlbum: true})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if wantHeight := float64(padding) + node.height + 16 + 78; float64(img.Bounds().Dy()) != wantHeight {
		t.Fatalf("canvas height = %d, want %.0f", img.Bounds().Dy(), wantHeight)
	}
	photoBottom := -1
	for y := 0; y < img.Bounds().Dy(); y++ {
		for x := padding; x < width-padding; x++ {
			if rgbaEqual(img.At(x, y), photoColor) {
				photoBottom = y + 1
				break
			}
		}
	}
	if photoBottom < 0 {
		t.Fatal("photo was not rendered")
	}
	// Render the same hint text at the expected 12px-below-photo position and
	// require the card's first hint ink row to match it.
	wantHintY := photoBottom + int(wantGap)
	control := gg.NewContext(600, 420)
	control.SetColor(bgColor)
	control.DrawRectangle(0, 0, 600, 420)
	control.Fill()
	r.drawTextWeight(control, node.mediaHint(), padding, float64(wantHintY), 26, muteColor, 500)
	controlInkTop := -1
	for y := 0; y < 420 && controlInkTop < 0; y++ {
		for x := 0; x < 600; x++ {
			if !rgbaEqual(control.Image().At(x, y), bgColor) {
				controlInkTop = y
				break
			}
		}
	}
	if controlInkTop == -1 {
		t.Fatal("control hint rendered no pixels")
	}
	inkTop := -1
	for y := photoBottom; y < img.Bounds().Dy() && inkTop < 0; y++ {
		for x := padding; x < width-padding; x++ {
			if !rgbaEqual(img.At(x, y), bgColor) {
				inkTop = y
				break
			}
		}
	}
	if inkTop != controlInkTop {
		t.Fatalf("hint ink top = %d, want %d (expected hint y=%d, photo bottom %d, gap %g)",
			inkTop, controlInkTop, wantHintY, photoBottom, wantGap)
	}
}

func TestStandalonePhotoRowKeepsContextAndHonestHints(t *testing.T) {
	r := cardRenderer(t)
	tweet := &model.Tweet{ID: "1", Text: "caption", Quote: &model.Tweet{ID: "2"},
		Media: []model.Media{{Type: "photo"}, {Type: "photo"}},
	}
	svc := service.New(service.Config{})
	for _, view := range []model.View{{}, {NoSon: true}} {
		projected := svc.Present(tweet, view)
		nodes := flatten(projected)
		node := nodes[len(nodes)-1]
		node.standalone, node.telegramAlbum = projected.Standalone, true
		photo := image.NewRGBA(image.Rect(0, 0, 100, 100))
		r.prepareNode(context.Background(), node, []image.Image{nil, photo, photo})
		if len(node.media) != 0 || node.omitted != 2 || !strings.Contains(node.mediaHint(), "折叠") {
			t.Fatalf("thread/hidden quote policy changed: %#v", node)
		}
		node.noFold = true
		if hint := node.mediaHint(); !strings.Contains(hint, "原帖") || strings.Contains(hint, "折叠") {
			t.Fatalf("no-media fallback advertised unavailable photos: %q", hint)
		}
	}
}

// A standalone zero-text photo card must stay inside the Telegram rich-media
// byte and height budget. The whole card scales proportionally, so the photo
// row keeps its original aspect ratio without cropping or padding.
func TestStandaloneZeroTextPhotoCardRespectsPNGBudget(t *testing.T) {
	flat := image.NewRGBA(image.Rect(0, 0, 720, 1052))
	draw.Draw(flat, flat.Bounds(), image.NewUniform(color.RGBA{R: 200, G: 100, B: 50, A: 255}), image.Point{}, draw.Src)
	noisy := image.NewRGBA(image.Rect(0, 0, 720, 1052))
	state := uint32(0x9e3779b9)
	for y := range noisy.Bounds().Dy() {
		for x := range noisy.Bounds().Dx() {
			state ^= state << 13
			state ^= state >> 17
			state ^= state << 5
			off := noisy.PixOffset(x, y)
			noisy.Pix[off] = uint8(state)
			noisy.Pix[off+1] = uint8(state >> 8)
			noisy.Pix[off+2] = uint8(state >> 16)
			noisy.Pix[off+3] = 255
		}
	}
	for _, tc := range []struct {
		name  string
		photo image.Image
	}{
		{"flat height cap", flat},
		{"noisy byte cap", noisy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var photoPNG bytes.Buffer
			if err := png.Encode(&photoPNG, tc.photo); err != nil {
				t.Fatal(err)
			}
			avatar := image.NewRGBA(image.Rect(0, 0, 400, 400))
			draw.Draw(avatar, avatar.Bounds(), image.NewUniform(color.RGBA{100, 150, 200, 255}), image.Point{}, draw.Src)
			var avatarPNG bytes.Buffer
			if err := png.Encode(&avatarPNG, avatar); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("content-type", "image/png")
				if strings.Contains(req.URL.Path, "avatar") {
					_, _ = w.Write(avatarPNG.Bytes())
					return
				}
				_, _ = w.Write(photoPNG.Bytes())
			}))
			defer server.Close()
			medium, semibold := fontPaths(t)
			r := New(Config{
				FontFile: medium, SemiboldFile: semibold, Client: testutil.MediaClient(server, testutil.MediaHost),
				AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
			})
			if err := r.Ready(); err != nil {
				t.Skip(err)
			}
			photoURL := testutil.MediaOrigin + "/photo.png"
			tweet := &model.Tweet{
				ID: "2133767368656", URL: "https://x.com/Fuzzy_Crunch/status/2133767368656",
				Standalone: true,
				Author:     model.Author{Name: "MyGOdeth", ScreenName: "Fuzzy_Crunch", Avatar: testutil.MediaOrigin + "/avatar.png"},
				Media:      []model.Media{{Type: "photo", URL: photoURL, Thumb: photoURL, Width: 720, Height: 1052}},
			}
			data, err := r.RenderWithOptions(context.Background(), tweet, tweet.URL, RenderOptions{
				Standalone: true, TelegramAlbum: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(data) > maxCardPNGBytes {
				t.Fatalf("card PNG = %d bytes, over %d budget", len(data), maxCardPNGBytes)
			}
			cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if format != "png" {
				t.Fatalf("card format = %q", format)
			}
			if cfg.Width > width || cfg.Height > maxPhotoCardHeight {
				t.Fatalf("card = %dx%d, want <=%dx%d", cfg.Width, cfg.Height, width, maxPhotoCardHeight)
			}
			wantRatio := float64(width) / 1809 // 336px chrome + 1473px photo row.
			if ratio := float64(cfg.Width) / float64(cfg.Height); math.Abs(ratio-wantRatio) > 0.005 {
				t.Fatalf("aspect = %.4f, want %.4f (%dx%d)", ratio, wantRatio, cfg.Width, cfg.Height)
			}
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			nonBlack := 0
			for y := 0; y < img.Bounds().Dy(); y += 4 {
				for x := 0; x < img.Bounds().Dx(); x += 4 {
					if !rgbaEqual(img.At(x, y), bgColor) {
						nonBlack++
					}
				}
			}
			if nonBlack < 100 {
				t.Fatalf("scaled card lost its rendered content: %d sampled pixels", nonBlack)
			}
		})
	}
}

// Past four photos the card stays text-only: a four-image grid implied the post
// had four photos while the rest vanished.
func TestManyPhotosKeepCardTextOnly(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	build := func(count int) (*cardNode, []image.Image) {
		tweet := &model.Tweet{ID: "1", Text: "photos", Author: model.Author{Name: "Alice", ScreenName: "alice"}}
		images := make([]image.Image, count+1)
		for i := 0; i < count; i++ {
			tweet.Media = append(tweet.Media, model.Media{Type: "photo", URL: "https://pbs.twimg.com/media/p.jpg"})
			images[i+1] = image.NewRGBA(image.Rect(0, 0, 100, 100))
		}
		return &cardNode{tweet: tweet, main: true}, images
	}
	many, images := build(9)
	r.prepareNode(context.Background(), many, images)
	if len(many.media) != 0 || many.omitted != 9 {
		t.Fatalf("many media=%d omitted=%d", len(many.media), many.omitted)
	}
	four, images := build(4)
	r.prepareNode(context.Background(), four, images)
	if len(four.media) != 4 || four.omitted != 0 {
		t.Fatalf("four media=%d omitted=%d", len(four.media), four.omitted)
	}
}

// The panel is the only place the domain may appear: the body copy of the same
// destination is deleted, not replaced (design §4.4).
func TestCardRemovesCardURLFromBody(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "あいかわ", ScreenName: "xHibiking"},
		Text:        "LLMを利用したクリプトbotに関する考察・注意点 https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw \n\n二日酔いでぶっ倒れてましたが、アドカレの記事投稿しました",
		Translation: "翻訳 https://note.com/hibiki/n/nfa0a46d09e0b?utm_source=x です",
		LinkCard: &model.LinkCard{
			URL: "https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw", Domain: "note.com",
			Title: "LLMを利用したクリプトbotに関する考察・注意点", Description: "こちらは botter／AI投資 Advent Calendar 2026 6日目の記事です。",
		},
	}
	nodes := flatten(tweet)
	r.prepareNodes(context.Background(), nodes)
	node := nodes[len(nodes)-1]
	joined := strings.Join(lineTexts(node.lines), "\n")
	if strings.Contains(joined, "https://") || strings.Contains(joined, "note.com") {
		t.Fatalf("body still holds the card URL or domain: %q", joined)
	}
	if !strings.Contains(joined, "考察・注意点") || !strings.Contains(joined, "二日酔い") {
		t.Fatalf("body lost its text: %q", joined)
	}
	if node.linkDomain != "note.com" || node.linkHeight <= 0 || node.linkHeight > linkSummaryMaxHeight {
		t.Fatalf("panel domain=%q height=%.1f", node.linkDomain, node.linkHeight)
	}
	if len(node.linkTitle) == 0 || len(node.linkTitle) > 2 || len(node.linkDesc) > 2 {
		t.Fatalf("title=%#v desc=%#v", node.linkTitle, node.linkDesc)
	}
	translations := strings.Join(lineTexts(node.translation), "\n")
	if strings.Contains(translations, "https://") || strings.Contains(translations, "note.com") {
		t.Fatalf("translation still holds the card URL or domain: %q", translations)
	}
}

// The thumbnail is cover-cropped, never stretched: a square source still fills
// the 320×168 slot without changing the panel bounds.
func TestLinkThumbnailIsCoverCropped(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "A", ScreenName: "a"}, Text: "body",
		LinkCard: &model.LinkCard{
			URL: "https://note.com/x", Domain: "note.com", Title: "T", Image: "https://pbs.twimg.com/card_img/1",
		},
	}
	node := &cardNode{tweet: tweet, main: true}
	r.prepareLinkCard(node, float64(width-padding*2), image.NewRGBA(image.Rect(0, 0, 1000, 1000)))
	if node.linkImage == nil {
		t.Fatal("thumbnail not prepared")
	}
	if bounds := node.linkImage.Bounds(); bounds.Dx() != 320 || bounds.Dy() != 168 {
		t.Fatalf("thumbnail = %v", bounds)
	}
	if node.linkHeight > linkSummaryMaxHeight {
		t.Fatalf("panel height = %.1f", node.linkHeight)
	}
}

// A23: summary and summary_large_image keep the cover on the right at
// 320×168 / 240×126; player puts a full-width 16:9 cover on top with a 72px
// play badge and the "视频" chip.
func TestCardLinkKindLayouts(t *testing.T) {
	r := cardRenderer(t)
	cover := image.NewRGBA(image.Rect(0, 0, 800, 419))
	for _, kind := range []string{"summary", "summary_large_image"} {
		for _, main := range []bool{true, false} {
			tweet := &model.Tweet{
				ID: "1", Author: model.Author{Name: "A", ScreenName: "a"}, Text: "body",
				LinkCard: &model.LinkCard{
					URL: "https://note.com/x", Domain: "note.com", Title: "标题", Description: "摘要",
					Kind: kind, Image: "https://pbs.twimg.com/card_img/1",
				},
			}
			node := &cardNode{tweet: tweet, main: main, fontSize: bodySizeMain, lineHeight: bodyLineMain}
			bodyWidth := float64(width - padding*2)
			wantW, wantH := 320.0, 168.0
			if !main {
				bodyWidth = float64(subTextW)
				wantW, wantH = 240.0, 126.0
			}
			r.prepareLinkCard(node, bodyWidth, cover)
			if node.linkImage == nil {
				t.Fatalf("%s main=%v: cover missing", kind, main)
			}
			if bounds := node.linkImage.Bounds(); float64(bounds.Dx()) != wantW || float64(bounds.Dy()) != wantH {
				t.Fatalf("%s main=%v thumbnail = %v", kind, main, bounds)
			}
			if node.linkHeight > linkSummaryMaxHeight {
				t.Fatalf("%s main=%v height = %.1f", kind, main, node.linkHeight)
			}
		}
	}

	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "A", ScreenName: "a"}, Text: "body",
		LinkCard: &model.LinkCard{
			URL: "https://www.youtube.com/watch?v=x", Domain: "www.youtube.com",
			Title: "视频标题", Description: "摘要", Kind: "player", Image: "https://pbs.twimg.com/card_img/1",
		},
	}
	node := &cardNode{tweet: tweet, main: true, fontSize: bodySizeMain, lineHeight: bodyLineMain}
	r.prepareLinkCard(node, float64(width-padding*2), cover)
	if bounds := node.linkImage.Bounds(); bounds.Dx() != 968 || bounds.Dy() != 545 {
		t.Fatalf("player main cover = %v", bounds)
	}
	sub := &cardNode{tweet: tweet, fontSize: bodySizeSub, lineHeight: bodyLineSub}
	r.prepareLinkCard(sub, float64(subTextW), cover)
	if bounds := sub.linkImage.Bounds(); bounds.Dx() != 820 || bounds.Dy() != 461 {
		t.Fatalf("player sub cover = %v", bounds)
	}
	if sub.linkHeight > linkPlayerMaxHeight {
		t.Fatalf("player sub panel height = %.1f", sub.linkHeight)
	}
}

// A23 pixel half: the play badge darkens the cover under its circle and the
// "视频" chip paints a translucent black plate over the cover's top-left.
func TestPlayBadgeAndChipPixels(t *testing.T) {
	r := cardRenderer(t)
	dc := gg.NewContext(300, 200)
	dc.SetRGB(1, 0, 0)
	dc.DrawRectangle(0, 0, 300, 200)
	dc.Fill()
	r.drawPlayBadge(dc, 150, 100, linkPlaySize)
	dc.SetRGB(1, 0, 0)
	dc.DrawRectangle(220, 0, 80, 200)
	dc.Fill()
	r.drawOverlayChip(dc, 10, 10, "视频", 20)
	img := dc.Image()
	read := func(x, y int) uint32 {
		value, _, _, _ := img.At(x, y).RGBA()
		return value >> 8
	}
	if inside := read(150, 75); inside > 120 {
		t.Fatalf("play circle does not dim the cover: red=%d", inside)
	}
	if outside := read(230, 100); outside < 200 {
		t.Fatalf("cover outside the play circle is dimmed: red=%d", outside)
	}
	if chip := read(12, 25); chip > 120 {
		t.Fatalf("video chip has no overlay plate: red=%d", chip)
	}
}

// The link thumbnail travels through its own download slot after the media, so
// prepareNode can attach it without inventing a Media entry.
func TestCardFetchesLinkThumbnailFromOwnSlot(t *testing.T) {
	medium, semibold := fontPaths(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "image/png")
		_ = png.Encode(w, image.NewRGBA(image.Rect(0, 0, 800, 419)))
	}))
	defer server.Close()
	r := New(Config{
		FontFile: medium, SemiboldFile: semibold,
		Client: testutil.MediaClient(server, testutil.MediaHost), AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
	})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "A", ScreenName: "a"}, Text: "body",
		LinkCard: &model.LinkCard{
			URL: "https://note.com/x", Domain: "note.com", Title: "T", Image: testutil.MediaOrigin + "/thumb.png",
		},
	}
	nodes := flatten(tweet)
	r.prepareNodes(context.Background(), nodes)
	node := nodes[len(nodes)-1]
	if node.linkImage == nil {
		t.Fatal("thumbnail not fetched from the link slot")
	}
	if bounds := node.linkImage.Bounds(); bounds.Dx() != 320 || bounds.Dy() != 168 {
		t.Fatalf("thumbnail = %v", bounds)
	}
	if node.linkHeight < 20+168+20 {
		t.Fatalf("panel height = %.1f", node.linkHeight)
	}
}

func TestNoMediaOmitsContentImagesAndKeepsHints(t *testing.T) {
	var mu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		requests[req.URL.Path]++
		mu.Unlock()
		w.Header().Set("content-type", "image/png")
		_ = png.Encode(w, image.NewRGBA(image.Rect(0, 0, 480, 320)))
	}))
	defer server.Close()
	medium, semibold := fontPaths(t)
	r := New(Config{
		FontFile: medium, SemiboldFile: semibold,
		Client: testutil.MediaClient(server, testutil.MediaHost), AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
	})
	if err := r.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	url := testutil.MediaOrigin
	tweet := &model.Tweet{
		ID: "123", URL: "https://x.com/alice/status/123", Text: "Readable body", Standalone: true,
		Author: model.Author{Name: "Alice", ScreenName: "alice", Avatar: url + "/avatar.png"},
		Media: []model.Media{
			{Type: "photo", URL: url + "/photo.png"},
			{Type: "video", URL: url + "/video.mp4", Thumb: url + "/video.png"},
		},
		LinkCard: &model.LinkCard{
			URL: "https://example.com/post", Domain: "example.com", Title: "Link title",
			Description: "Link description", Image: url + "/link.png",
		},
		Article: &model.Article{
			Title: "Article title", URL: "https://x.com/i/article/123", Cover: url + "/cover.png",
			PreviewText: "Article preview",
		},
	}
	full, err := r.RenderWithOptions(context.Background(), tweet, tweet.URL, RenderOptions{Standalone: true})
	if err != nil {
		t.Fatal(err)
	}
	fullConfig, err := png.DecodeConfig(bytes.NewReader(full))
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	before := map[string]int{}
	for _, path := range []string{"/photo.png", "/video.png", "/link.png", "/cover.png"} {
		before[path] = requests[path]
		if before[path] == 0 {
			t.Fatalf("default render did not fetch %s: %v", path, requests)
		}
	}
	mu.Unlock()
	noMedia, err := r.RenderWithOptions(context.Background(), tweet, tweet.URL, RenderOptions{Standalone: true, NoMedia: true})
	if err != nil {
		t.Fatal(err)
	}
	noMediaConfig, err := png.DecodeConfig(bytes.NewReader(noMedia))
	if err != nil {
		t.Fatal(err)
	}
	if noMediaConfig.Width != fullConfig.Width || noMediaConfig.Height >= fullConfig.Height {
		t.Fatalf("no-media size = %dx%d, full = %dx%d", noMediaConfig.Width, noMediaConfig.Height, fullConfig.Width, fullConfig.Height)
	}
	mu.Lock()
	for path, count := range before {
		if requests[path] != count {
			t.Fatalf("no-media render fetched %s: before=%d after=%d", path, count, requests[path])
		}
	}
	mu.Unlock()
	node := &cardNode{noMedia: true, omitted: 3, omittedMedia: mediaCounts{photos: 2, videos: 1}}
	if got := node.mediaHint(); got != "无图模式：已省略 2 张图片、1 个视频" {
		t.Fatalf("no-media hint = %q", got)
	}
}

func rgbaEqual(c color.Color, want color.RGBA) bool {
	r, g, b, a := c.RGBA()
	return uint8(r>>8) == want.R && uint8(g>>8) == want.G &&
		uint8(b>>8) == want.B && uint8(a>>8) == want.A
}

// The article link already lives in the panel below, so the body must not end
// with the same URL glued to its last sentence.
func TestStripArticleURL(t *testing.T) {
	article := &model.Article{ID: "2129742444761862144", Title: "文章标题", URL: "https://x.com/i/article/2129742444761862144"}
	text := "很遗憾，我已经彻底告别了我的学生时代。\n\n很高兴，我已经彻底告别了我的学生时代。 https://x.com/i/article/2129742444761862144"
	got := stripArticleURL(text, article)
	if strings.Contains(got, "https://x.com/i/article/") {
		t.Fatalf("article URL still in body: %q", got)
	}
	if got != "很遗憾，我已经彻底告别了我的学生时代。\n\n很高兴，我已经彻底告别了我的学生时代。" {
		t.Fatalf("body = %q", got)
	}
	// A URL on its own line must not leave a blank paragraph behind.
	if got := stripArticleURL("正文\n\n"+article.URL, article); got != "正文" {
		t.Fatalf("standalone article URL left %q", got)
	}
}

// Matching by destination must remove tracking parameters in either direction,
// so no dangling "?s=20" (or a bare URL when only the Article has the query)
// survives in the body.
func TestStripArticleURLMatchesByDestination(t *testing.T) {
	cases := []struct {
		name, body, link string
	}{
		{"body query", "正文 https://x.com/i/article/1?s=20", "https://x.com/i/article/1"},
		{"article query", "正文 https://x.com/i/article/1", "https://x.com/i/article/1?s=20"},
		{"trailing slash", "正文 https://x.com/i/article/1/", "https://x.com/i/article/1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stripArticleURL(tc.body, &model.Article{Title: "文章标题", URL: tc.link})
			if got != "正文" {
				t.Fatalf("body = %q", got)
			}
		})
	}
}

// Without a title there is no panel to carry the link, so the body keeps its
// only copy of the URL.
func TestUntitledArticleKeepsBodyURL(t *testing.T) {
	text := "正文 https://x.com/i/article/1"
	article := &model.Article{URL: "https://x.com/i/article/1"}
	if got := stripArticleURL(text, article); got != text {
		t.Fatalf("untitled article stripped body: %q", got)
	}
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "Main", ScreenName: "main"},
		Text: text, Article: article,
	}
	nodes := flatten(tweet)
	r.prepareNodes(context.Background(), nodes)
	main := nodes[0]
	if len(main.articleTitle) != 0 {
		t.Fatalf("untitled article opened a panel: %#v", main.articleTitle)
	}
	if body := strings.Join(lineTexts(main.lines), "\n"); !strings.Contains(body, "https://x.com/i/article/1") {
		t.Fatalf("body lost its only article URL: %q", body)
	}
}

// Blank lines are folded only when a URL was actually removed; an Article post
// that never mentioned the URL must keep its original paragraph spacing.
func TestStripArticleURLBlankLines(t *testing.T) {
	article := &model.Article{Title: "文章标题", URL: "https://x.com/i/article/1"}
	text := "第一段。\n\n\n\n第二段。"
	if got := stripArticleURL(text, article); got != text {
		t.Fatalf("blank lines changed without a URL: %q", got)
	}
	text = "第一段。\n\n" + article.URL + "\n\n\n\n第二段。"
	if got := stripArticleURL(text, article); got != "第一段。\n\n第二段。" {
		t.Fatalf("blank lines around removed URL = %q", got)
	}
}

func TestMainBodyDropsArticleURL(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	article := &model.Article{
		ID: "1", URL: "https://x.com/i/article/1", Title: "文章标题",
		Body: []model.ArticleBlock{{Type: "p", Text: "文章摘要。"}},
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "Main", ScreenName: "main"},
		Text:    "第一段。\n\n第二段，句末 https://x.com/i/article/1",
		Article: article,
	}
	nodes := flatten(tweet)
	r.prepareNodes(context.Background(), nodes)
	main := nodes[len(nodes)-1]
	if len(main.lines) == 0 {
		t.Fatal("main body rendered no text")
	}
	body := strings.Join(lineTexts(main.lines), "\n")
	if strings.Contains(body, "https://x.com/i/article/") {
		t.Fatalf("article URL still rendered: %q", body)
	}
	if !strings.Contains(body, "第二段") {
		t.Fatalf("body lost text: %q", body)
	}
}

// The article panel uses the shared panel component: 20px inner padding, 12px
// outer margin, no blue left bar. Text never touches the card edge.
func TestArticlePanelLayout(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	article := &model.Article{
		ID: "1", URL: "https://x.com/i/article/1", Title: "长文章标题",
		Body: []model.ArticleBlock{{Type: "p", Text: "短摘要。"}},
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "Main", ScreenName: "main"},
		Text: "正文", Article: article,
	}
	nodes := flatten(tweet)
	r.prepareNodes(context.Background(), nodes)
	node := nodes[0]
	if len(node.articleTitle) != 1 || len(node.articleExcerpt) != 1 {
		t.Fatalf("fixture lines title=%d excerpt=%d", len(node.articleTitle), len(node.articleExcerpt))
	}
	if node.articleSource != "全文 · x.com" {
		t.Fatalf("source label = %q", node.articleSource)
	}
	if panelSourceSize != 22 || panelSourceWeight != 600 {
		t.Fatalf("source style = %.1f/%d", panelSourceSize, panelSourceWeight)
	}
	data, err := r.Render(context.Background(), tweet, "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	bodyX := float64(padding)
	bodyW := float64(width - padding*2)
	textWidth := bodyW - panelPad*2
	for _, line := range node.articleTitle {
		if r.measure(line, panelTitleSize, panelTitleWeight) > textWidth {
			t.Fatalf("title line overflows: %q", line)
		}
	}
	for _, line := range node.articleExcerpt {
		if r.measure(line, panelDescSize, panelDescWeight) > textWidth {
			t.Fatalf("excerpt line overflows: %q", line)
		}
	}
	if r.measure(node.articleSource, panelSourceSize, panelSourceWeight) > textWidth {
		t.Fatalf("source line overflows: %q", node.articleSource)
	}
	panelTop := padding + node.bodyY + textBlockHeight(node.lines, node.lineHeight) + panelGap
	panelHeight := articlePanelHeight(len(node.articleTitle), len(node.articleExcerpt), 0)
	probeX := width - padding - 30
	first, last := -1, -1
	for y := range img.Bounds().Dy() {
		if !rgbaEqual(img.At(probeX, y), panelColor) {
			continue
		}
		if first < 0 {
			first = y
		}
		last = y
	}
	if first != int(panelTop)+1 {
		t.Fatalf("panel fill starts at %d, want %d", first, int(panelTop)+1)
	}
	if !rgbaEqual(img.At(probeX, first-1), lineColor) {
		t.Fatal("panel top edge is not the 1px border colour")
	}
	if got := float64(last - first + 1); got != panelHeight-2 {
		t.Fatalf("panel fill height = %.1f, want %.1f", got, panelHeight-2)
	}
	// Panel bottom + the card's 10px tail reaches the footer separator.
	if got := img.Bounds().Dy() - 78 - 16 - (last + 1); got != 11 {
		t.Fatalf("bottom gap = %d", got)
	}
	// No blue left bar: the left edge is fill one pixel inside the stroke.
	middle := (first + last) / 2
	if !rgbaEqual(img.At(int(bodyX)+1, middle), panelColor) {
		t.Fatal("article panel still draws a coloured left bar")
	}
	for y := first + int(panelRadius) + 1; y < last-int(panelRadius); y++ {
		for x := int(bodyX) + 2; x < int(bodyX+panelPad); x++ {
			if !rgbaEqual(img.At(x, y), panelColor) {
				t.Fatalf("text reaches left inset at (%d,%d)", x, y)
			}
		}
		for x := int(bodyX+bodyW) - int(panelPad) + 1; x < int(bodyX+bodyW)-1; x++ {
			if !rgbaEqual(img.At(x, y), panelColor) {
				t.Fatalf("text reaches right inset at (%d,%d)", x, y)
			}
		}
	}
}

// An article cover uses the same right column as the link card: 320×168 on the
// main post, 240×126 on a sub post, and the panel grows to fit it.
func TestArticlePanelWithCover(t *testing.T) {
	r := cardRenderer(t)
	cover := image.NewRGBA(image.Rect(0, 0, 800, 419))
	article := &model.Article{
		ID: "1", URL: "https://x.com/i/article/1", Title: "长文章标题", Cover: "https://pbs.twimg.com/cover.jpg",
		Body: []model.ArticleBlock{{Type: "p", Text: "短摘要。"}},
	}
	for _, tc := range []struct {
		main      bool
		bodyWidth float64
		width     int
		height    int
	}{
		{true, float64(width - padding*2), 320, 168},
		{false, float64(subTextW), 240, 126},
	} {
		node := &cardNode{tweet: &model.Tweet{Article: article}, main: tc.main}
		r.prepareArticlePreview(node, article, tc.bodyWidth, cover)
		if node.articleImage == nil {
			t.Fatalf("main=%v cover missing", tc.main)
		}
		if bounds := node.articleImage.Bounds(); bounds.Dx() != tc.width || bounds.Dy() != tc.height {
			t.Fatalf("main=%v cover = %v", tc.main, bounds)
		}
		if node.articleHeight < float64(tc.height)+panelPad*2 {
			t.Fatalf("main=%v panel height = %.1f", tc.main, node.articleHeight)
		}
	}
}

// A three-node card must grow exactly by the line-height delta: the node gaps
// and the 10px tail are part of the height contract, not slack.
func TestCardHeightFollowsTypeScale(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	data, err := r.Render(context.Background(), testTweet(), "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	// padding 36 + quote (88+42+10) + gap 24 + quote 24 + main (184+50+10)
	// + tail 16 + footer 78.
	if img.Bounds().Dy() != 702 {
		t.Fatalf("height = %d", img.Bounds().Dy())
	}
}

// A1: the card background is pure black at two opposite corners, which also
// proves the canvas is not inheriting the old #0B0F14.
func TestCardBackgroundPureBlack(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	data, err := r.Render(context.Background(), testTweet(), "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	bounds := img.Bounds()
	for _, point := range [][2]int{{4, 4}, {bounds.Dx() - 4, bounds.Dy() - 4}} {
		if !rgbaEqual(img.At(point[0], point[1]), color.RGBA{0, 0, 0, 255}) {
			t.Fatalf("pixel %v is not pure black", point)
		}
	}
}

// A2: the link panel is #16181C inside a 1px #2F3336 stroke.
func TestCardPanelSurface(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "A", ScreenName: "a"}, Text: "body",
		LinkCard: &model.LinkCard{
			URL: "https://note.com/x", Domain: "note.com", Title: "标题", Description: "摘要",
		},
	}
	data, err := r.Render(context.Background(), tweet, "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	centreX := width / 2
	first := -1
	for y := range img.Bounds().Dy() {
		if rgbaEqual(img.At(centreX, y), panelColor) {
			first = y
			break
		}
	}
	if first < 1 {
		t.Fatal("panel fill not found")
	}
	if !rgbaEqual(img.At(centreX, first-1), lineColor) {
		t.Fatal("panel top edge is not the 1px border colour")
	}
	if !rgbaEqual(img.At(width-padding-40, first+40), panelColor) {
		t.Fatal("panel interior is not #16181C")
	}
	last := first
	for y := first; y < img.Bounds().Dy(); y++ {
		if !rgbaEqual(img.At(centreX, y), panelColor) {
			break
		}
		last = y
	}
	if !rgbaEqual(img.At(centreX, last+1), lineColor) {
		t.Fatal("panel bottom edge is not the 1px border colour")
	}
	// 12px rounded corner: the panel's top-left pixel belongs to the background,
	// not to the fill.
	if !rgbaEqual(img.At(padding+1, first), bgColor) {
		t.Fatal("panel corner is not rounded")
	}
}

// A3: the active type scale is fixed at 34/50 and 28/42; the panel title stays
// 30/38 so the link card and the article block share one rhythm.
func TestCardTypeScale(t *testing.T) {
	nodes := flatten(testTweet())
	if len(nodes) != 3 {
		t.Fatalf("nodes = %d", len(nodes))
	}
	for _, sub := range nodes[:2] {
		if sub.fontSize != 28 || sub.lineHeight != 42 {
			t.Fatalf("sub node = %.0f/%.0f", sub.fontSize, sub.lineHeight)
		}
	}
	main := nodes[2]
	if main.fontSize != 34 || main.lineHeight != 50 {
		t.Fatalf("main node = %.0f/%.0f", main.fontSize, main.lineHeight)
	}
	if panelTitleSize != 30 || panelTitleLine != 38 {
		t.Fatalf("panel title = %.0f/%.0f", panelTitleSize, panelTitleLine)
	}
}

// A10: the footer carries a bookmark metric and keeps the five-metric row plus
// the timestamp inside the 1008px content width.
func TestCardBookmarkFooter(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	tweet := testTweet()
	tweet.Bookmarks = 7654321
	metrics := r.footerMetrics(tweet)
	last := metrics[len(metrics)-1]
	if last.kind != "bookmark" || last.value != "7.7M" {
		t.Fatalf("last metric = %#v", last)
	}
	if iconVisualBottom("bookmark") != 21 {
		t.Fatalf("bookmark baseline = %.1f", iconVisualBottom("bookmark"))
	}
	dateText := formatTimestamp(tweet.CreatedAt)
	spacing := r.footerSpacing(metrics, dateText)
	if right := float64(padding) + r.footerRowWidth(metrics, spacing); right > 1044 {
		t.Fatalf("metrics end at %.1f", right)
	}

	render := func(bookmarks int64) image.Image {
		subject := testTweet()
		subject.Bookmarks = bookmarks
		data, err := r.Render(context.Background(), subject, "https://x.com/a/status/1")
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	withBookmark, without := render(7654321), render(0)
	changed := 0
	for y := withBookmark.Bounds().Dy() - 70; y < withBookmark.Bounds().Dy()-10; y++ {
		for x := padding; x < width-padding; x++ {
			if !rgbaEqual(withBookmark.At(x, y), func() color.RGBA {
				r0, g0, b0, a0 := without.At(x, y).RGBA()
				return color.RGBA{uint8(r0 >> 8), uint8(g0 >> 8), uint8(b0 >> 8), uint8(a0 >> 8)}
			}()) {
				changed++
			}
		}
	}
	if changed == 0 {
		t.Fatal("bookmark metric is not drawn in the footer")
	}
}

// C5: a four-level quote chain keeps the deepest three nodes, labels them from
// the direct quote (1) and puts the over-limit notice above the group.
func TestCardQuoteLabelsAndOverLimitHint(t *testing.T) {
	raw := map[string]any{"id": "1", "text": "MAIN", "author": map[string]any{"name": "Main", "screen_name": "main"}}
	cursor := raw
	for level := 2; level <= 5; level++ {
		quote := map[string]any{
			"id": strconv.Itoa(level), "text": "L" + strconv.Itoa(level),
			"author": map[string]any{"name": "Q" + strconv.Itoa(level), "screen_name": "q" + strconv.Itoa(level)},
		}
		cursor["quote"] = quote
		cursor = quote
	}
	nodes := flatten(model.Normalize(raw))
	if len(nodes) != 4 {
		t.Fatalf("nodes = %d", len(nodes))
	}
	for i, want := range []string{"引用 3", "引用 2", "引用 1"} {
		if nodes[i].label != want {
			t.Fatalf("node %d label = %q, want %q", i, nodes[i].label, want)
		}
	}
	if nodes[0].hint != "引用超过 3 层，仅显示最深 3 层" {
		t.Fatalf("hint = %q", nodes[0].hint)
	}
	if nodes[1].hint != "" || nodes[2].hint != "" {
		t.Fatalf("hint must only sit above the group: %q / %q", nodes[1].hint, nodes[2].hint)
	}
}

// The parent chain is capped at three displayed nodes and counts the older
// replies instead of dropping them silently.
func TestCardParentLabelsAndOverLimitHint(t *testing.T) {
	main := &model.Tweet{ID: "1", Text: "MAIN", Author: model.Author{Name: "Main", ScreenName: "main"}}
	cursor := main
	for level := 2; level <= 5; level++ {
		parent := &model.Tweet{
			ID: strconv.Itoa(level), Text: "P" + strconv.Itoa(level),
			Author: model.Author{Name: "P" + strconv.Itoa(level), ScreenName: "p" + strconv.Itoa(level)},
		}
		cursor.Parent = parent
		cursor = parent
	}
	nodes := flatten(main)
	if len(nodes) != 4 {
		t.Fatalf("nodes = %d", len(nodes))
	}
	for i, want := range []string{"回复 3", "回复 2", "回复 1"} {
		if nodes[i].label != want {
			t.Fatalf("node %d label = %q, want %q", i, nodes[i].label, want)
		}
	}
	if nodes[0].hint != "另有 1 条更早的回复未显示" {
		t.Fatalf("hint = %q", nodes[0].hint)
	}
}

// The notice row is part of the node height, so the 6000px clip accounts for it.
func TestCardContextHintAddsHeight(t *testing.T) {
	r := cardRenderer(t)
	tweet := &model.Tweet{ID: "2", Text: "body", Author: model.Author{Name: "A", ScreenName: "a"}}
	plain := &cardNode{tweet: tweet, fontSize: bodySizeSub, lineHeight: bodyLineSub}
	hinted := &cardNode{tweet: tweet, fontSize: bodySizeSub, lineHeight: bodyLineSub}
	hinted.hint = "引用超过 3 层，仅显示最深 3 层"
	hinted.hintHeight = contextHintHeight
	r.prepareNode(context.Background(), plain, nil)
	r.prepareNode(context.Background(), hinted, nil)
	if hinted.height != plain.height+contextHintHeight {
		t.Fatalf("hinted height = %.1f, plain = %.1f", hinted.height, plain.height)
	}
}

// C5: a tombstone quote keeps its node as a placeholder instead of an empty
// body, and the card still renders.
func TestCardTombstonePlaceholder(t *testing.T) {
	raw := map[string]any{
		"id": "1", "text": "MAIN", "author": map[string]any{"name": "Main", "screen_name": "main"},
		"quote": map[string]any{"type": "tombstone", "reason": "deleted"},
	}
	tweet := model.Normalize(raw)
	nodes := flatten(tweet)
	if len(nodes) != 2 {
		t.Fatalf("nodes = %d", len(nodes))
	}
	r := cardRenderer(t)
	r.prepareNodes(context.Background(), nodes)
	quote := nodes[0]
	if !quote.tweet.Tombstone || !quote.unavailable {
		t.Fatalf("tombstone quote not flagged: %#v", quote.tweet)
	}
	if len(quote.lines) != 0 || quote.height < quote.bodyY+contextHintLine {
		t.Fatalf("tombstone body = %#v height = %.1f", lineTexts(quote.lines), quote.height)
	}
	if _, err := r.Render(context.Background(), tweet, "https://x.com/a/status/1"); err != nil {
		t.Fatal(err)
	}
}

// A tombstoned main post must not inherit the quote-node fallback name: the
// card shows 原帖不可用 with a normal main header and body offset.
func TestCardMainTombstonePlaceholder(t *testing.T) {
	tweet := &model.Tweet{ID: "1", Tombstone: true}
	nodes := flatten(tweet)
	if len(nodes) != 1 || !nodes[0].main {
		t.Fatalf("nodes = %#v", nodes)
	}
	r := cardRenderer(t)
	r.prepareNodes(context.Background(), nodes)
	node := nodes[0]
	if !node.unavailable || node.name != "原帖不可用" || node.bodyY != 184 {
		t.Fatalf("main tombstone = %#v", node)
	}
	if want := 184 + contextHintLine + 10; node.height != want {
		t.Fatalf("height = %.1f, want %.1f", node.height, want)
	}
	if _, err := r.Render(context.Background(), tweet, "https://x.com/a/status/1"); err != nil {
		t.Fatal(err)
	}
}

func TestLinkImageURLPrefersYouTubeThumbnail(t *testing.T) {
	tweet := &model.Tweet{LinkCard: &model.LinkCard{
		Kind: "player", URL: "https://www.youtube.com/watch?v=abc123DEF45", Image: "https://pbs.twimg.com/card_img/1",
	}}
	if got := linkImageURL(tweet); got != "https://i.ytimg.com/vi/abc123DEF45/maxresdefault.jpg" {
		t.Fatalf("player cover = %q", got)
	}
	tweet.LinkCard.Kind = "summary_large_image"
	if got := linkImageURL(tweet); got != "https://pbs.twimg.com/card_img/1" {
		t.Fatalf("summary cover = %q", got)
	}
	tweet.LinkCard.Kind = "player"
	tweet.LinkCard.URL = "https://vimeo.com/123"
	if got := linkImageURL(tweet); got != "https://pbs.twimg.com/card_img/1" {
		t.Fatalf("non-YouTube cover = %q", got)
	}
}

func TestAvatarImageURLUsesLargeVariant(t *testing.T) {
	cases := map[string]string{
		"": "",
		"https://pbs.twimg.com/profile_images/1/abc_normal.jpg":     "https://pbs.twimg.com/profile_images/1/abc_400x400.jpg",
		"https://pbs.twimg.com/profile_images/1/abc_200x200.png":    "https://pbs.twimg.com/profile_images/1/abc_400x400.png",
		"https://pbs.twimg.com/profile_images/1/abc_normal.jpg?x=1": "https://pbs.twimg.com/profile_images/1/abc_400x400.jpg?x=1",
		"https://example.com/a_normal.jpg":                          "https://example.com/a_normal.jpg",
	}
	for input, want := range cases {
		if got := avatarImageURL(input); got != want {
			t.Fatalf("avatarImageURL(%q) = %q, want %q", input, got, want)
		}
	}
}
