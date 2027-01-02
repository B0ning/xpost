package rich

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"xpost/internal/model"
)

func sampleTweet() *model.Tweet {
	return &model.Tweet{
		ID: "123", URL: "https://x.com/alice/status/123", Text: "hello <world>", Translation: "你好 <世界>",
		Author: model.Author{Name: "Alice & Bob", ScreenName: "alice"},
		Media: []model.Media{
			{Type: "photo", URL: "https://pbs.twimg.com/a.jpg"},
			{Type: "video", VideoURL: "https://video.twimg.com/a.mp4", Thumb: "https://pbs.twimg.com/a.jpg"},
		},
		Article: &model.Article{Title: "Article", Body: []model.ArticleBlock{
			{Type: "heading", Text: "Head"},
			{Type: "list", Text: "one"},
			{Type: "list", Text: "two"},
			{Type: "quote", Text: "quoted"},
		}},
		Quote: &model.Tweet{
			ID: "456", Text: "quoted text", Author: model.Author{Name: "Carol", ScreenName: "carol"},
			Quote: &model.Tweet{ID: "789", Text: "nested", Author: model.Author{Name: "Dave", ScreenName: "dave"}},
		},
	}
}

func TestBuildRichMessageStructure(t *testing.T) {
	html := BuildWith(sampleTweet(), Options{
		CardURL: "https://xpost.test/api/card/123", VideoBase: "https://xpost.test", IncludeMedia: true,
		Comment: "user comment",
	})
	for _, want := range []string{
		`<figure><img src="https://xpost.test/api/card/123"/></figure>`,
		`<footer><a href="https://x.com/alice/status/123">`,
		`<details><summary>点我看全文 · 2 层引用</summary>`,
		`<p><b>Alice &amp; Bob (@alice)</b></p><p>&nbsp;</p>`,
		// Labels sit tight against their body; one blank paragraph is the gap
		// before 原文.
		`<p><b>译文</b></p><p>你好 &lt;世界&gt;</p><p>&nbsp;</p><p><b>原文</b></p><p>hello &lt;world&gt;</p>`,
		`<hr/>`,
		`<p><i>视频</i></p><figure><video src="https://xpost.test/api/video/mp4?u=https%3A%2F%2Fvideo.twimg.com%2Fa.mp4"></video></figure>`,
		`<figure><img src="https://xpost.test/api/img/media.jpg?u=https%3A%2F%2Fpbs.twimg.com%2Fa.jpg"/></figure>`,
		`<p>&nbsp;</p><blockquote><p><b>长文章</b></p><p>&nbsp;</p><h3>Article</h3><p>&nbsp;</p><h4>Head</h4>`,
		`<ul><li>one</li><li>two</li></ul>`,
		`<blockquote><p>quoted</p></blockquote>`,
		`<p><b>⤷ 引用 1 · Carol (@carol)</b></p>`,
		`<p><b>⤷⤷ 引用 2 · Dave (@dave)</b></p>`,
		`<hr/>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	for _, unwanted := range []string{"Q1", "<script>"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("unexpected %q in %s", unwanted, html)
		}
	}
	// The whole body, main post included, sits in the fold; the card and the
	// source link stay above it.
	mainAt := strings.Index(html, "Alice &amp; Bob (@alice)")
	foldAt := strings.Index(html, "<details>")
	if mainAt < 0 || foldAt < 0 || mainAt < foldAt {
		t.Fatalf("main post must be inside the fold: main=%d fold=%d", mainAt, foldAt)
	}
}

func TestBuildFoldSpacesUnitsWithoutChangingURLs(t *testing.T) {
	tweet := sampleTweet()
	tweet.Text = "有99%的人看https://x.test/中%25文?q=25℃以上&n=1"
	tweet.Translation = "约3‰左右，转90°时"
	html := BuildWithoutMedia(tweet, "https://xpost.test/api/card/123", "https://xpost.test")
	_, fold, ok := strings.Cut(html, "<details>")
	if !ok || !strings.Contains(fold, "<p>约 3‰ 左右，转 90° 时</p>") ||
		!strings.Contains(fold, "<p>有 99% 的人看 https://x.test/中%25文?q=25℃以上&amp;n=1</p>") {
		t.Fatalf("unexpected folded text: %s", html)
	}
}

func TestBuildWithoutMedia(t *testing.T) {
	html := BuildWithoutMedia(sampleTweet(), "https://xpost.test/api/card/123", "https://xpost.test")
	if strings.Contains(html, "<video") || strings.Contains(html, "/api/img") {
		t.Fatalf("media should be omitted: %s", html)
	}
	if !strings.Contains(html, "<p>hello &lt;world&gt;</p>") {
		t.Fatalf("main post missing: %s", html)
	}
	if !strings.Contains(html, "<details>") {
		t.Fatalf("body missing its fold: %s", html)
	}
}

func TestBuildEscapesAndSanitizesSource(t *testing.T) {
	tweet := sampleTweet()
	tweet.URL = "https://evil.example/alice/status/123"
	html := Build(tweet, "", "")
	if strings.Contains(html, "evil.example/alice") {
		t.Fatalf("untrusted source url leaked: %s", html)
	}
	if !strings.Contains(html, "https://x.com/alice/status/123") {
		t.Fatalf("fallback source missing: %s", html)
	}
}

func TestBuildSourceFooterStripsTrackingQuery(t *testing.T) {
	tweet := sampleTweet()
	tweet.URL = "https://x.com/alice/status/123?s=20&t=abc#media"
	html := Build(tweet, "", "")
	if strings.Contains(html, "?s=20") || strings.Contains(html, "?t=") {
		t.Fatalf("source footer leaked tracking query: %s", html)
	}
	if !strings.Contains(html, `<footer><a href="https://x.com/alice/status/123">https://x.com/alice/status/123</a>`) {
		t.Fatalf("source footer did not use canonical URL: %s", html)
	}
}

func TestArticleFooterStripsTrackingQuery(t *testing.T) {
	tweet := sampleTweet()
	tweet.Article.URL = "https://x.com/i/article/456?s=20&t=abc#media"
	got := articleFooterHTML(tweet, "ABCD1234")
	if strings.Contains(got, "?s=20") || strings.Contains(got, "?t=") {
		t.Fatalf("article footer leaked tracking query: %s", got)
	}
	if !strings.Contains(got, `href="https://x.com/i/article/456"`) {
		t.Fatalf("article footer did not use canonical URL: %s", got)
	}
}

func TestLinkCardHTTPURLStripsTrackingParameters(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"https://note.com/a?utm_source=x&v=1", "https://note.com/a?v=1"},
		{"https://note.com/a?sub_rt=share_pw&v=1", "https://note.com/a?v=1"},
		{"https://x.com/a/status/1?s=20&foo=bar", "https://x.com/a/status/1"},
		{"https://youtube.com/watch?v=a%2Bb&utm_campaign=x&v=2#chapter", "https://youtube.com/watch?v=a%2Bb&v=2#chapter"},
		{`https://note.com/a%2fb?foo=A%2bB&foo="quoted"&empty=&sort=off`, `https://note.com/a%2fb?foo=A%2bB&foo="quoted"&empty=&sort=off`},
	} {
		if got := linkCardHTTPURL(tc.raw); got != tc.want {
			t.Errorf("linkCardHTTPURL(%q) = %q; want %q", tc.raw, got, tc.want)
		}
	}
}

func TestBuildArticleTelegraphStripsTrackingQuery(t *testing.T) {
	tweet := sampleTweet()
	html := BuildArticleTelegraph(tweet, "https://x.com/i/article/456?s=20&t=abc", Options{})
	if strings.Contains(html, "?s=20") || strings.Contains(html, "?t=") {
		t.Fatalf("article telegraph link leaked query: %s", html)
	}
	if !strings.Contains(html, `href="https://x.com/i/article/456"`) {
		t.Fatalf("article telegraph link did not use canonical URL: %s", html)
	}
}

func TestBuildNil(t *testing.T) {
	if Build(nil, "", "") != "" {
		t.Fatal("nil tweet should produce empty html")
	}
}

func TestParentContextBeforeMain(t *testing.T) {
	tweet := &model.Tweet{
		ID: "10", Text: "reply text", Author: model.Author{Name: "Replier", ScreenName: "replier"},
		Parent: &model.Tweet{
			ID: "9", Text: "parent text", Author: model.Author{Name: "Parent", ScreenName: "parent"},
			Parent: &model.Tweet{ID: "8", Text: "grandparent text", Author: model.Author{Name: "Grand", ScreenName: "grand"}},
		},
	}
	html := BuildWith(tweet, Options{IncludeMedia: true, Comment: "评价"})
	parentAt := strings.Index(html, "parent text")
	replyAt := strings.Index(html, "reply text")
	grandAt := strings.Index(html, "grandparent text")
	if parentAt < 0 || replyAt < 0 || grandAt < 0 {
		t.Fatalf("parent context missing: %s", html)
	}
	// Reading order inside the fold: oldest ancestor, then parent, then the reply.
	if grandAt > parentAt || parentAt > replyAt {
		t.Fatalf("wrong parent order: grand=%d parent=%d reply=%d", grandAt, parentAt, replyAt)
	}
	if !strings.Contains(html, "⤷ 上文 1 · Parent (@parent)") || !strings.Contains(html, "⤷ 上文 2 · Grand (@grand)") {
		t.Fatalf("parent context needs numbered labels: %s", html)
	}

	detailsEnd := strings.Index(html, "</details>")
	commentAt := strings.Index(html, "<blockquote><p>评价</p></blockquote>")
	if detailsEnd < 0 || commentAt < detailsEnd {
		t.Fatalf("comment must directly follow details without an extra separator: %s", html)
	}
	// Main post separated from the parent context above it.
	mainAuthor := strings.Index(html, "Replier (@replier)")
	before := html[:mainAuthor]
	if strings.LastIndex(before, "<hr/>") < strings.Index(before, "parent text") {
		t.Fatalf("main post must be preceded by a separator: %s", html)
	}
}

func TestQuoteOrderDeepestFirst(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "MAIN", Author: model.Author{Name: "Main", ScreenName: "main"},
		Quote: &model.Tweet{
			ID: "2", Text: "OUTER", Author: model.Author{Name: "Outer", ScreenName: "outer"},
			Quote: &model.Tweet{ID: "3", Text: "INNER", Author: model.Author{Name: "Inner", ScreenName: "inner"}},
		},
	}
	html := Build(tweet, "", "https://x.test")
	inner := strings.Index(html, "INNER")
	outer := strings.Index(html, "OUTER")
	main := strings.Index(html, "MAIN")
	if inner < 0 || outer < 0 || main < 0 {
		t.Fatalf("missing text: %s", html)
	}
	// Inside the fold the deepest quote comes first, then the outer quote, then
	// the main post.
	if !(inner < outer && outer < main) {
		t.Fatalf("reading order wrong: inner=%d outer=%d main=%d", inner, outer, main)
	}
	if !strings.Contains(html, "⤷ 引用 1 · Outer (@outer)") || !strings.Contains(html, "⤷⤷ 引用 2 · Inner (@inner)") {
		t.Fatalf("quote labels wrong: %s", html)
	}
}

// A16: replies and quotes use distinct, numbered labels; exactly one rule
// separates the context from the main post, and the fold has no edge rule.
func TestRichThreadGrammar(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "MAIN", Author: model.Author{Name: "Main", ScreenName: "main"},
		Parent: &model.Tweet{ID: "9", Text: "PARENT", Author: model.Author{Name: "Parent", ScreenName: "parent"}},
		Quote:  &model.Tweet{ID: "2", Text: "QUOTE", Author: model.Author{Name: "Quote", ScreenName: "quote"}},
	}
	html := BuildWith(tweet, Options{})
	for _, want := range []string{
		`<p><b>⤷ 上文 1 · Parent (@parent)</b></p>`,
		`<p><b>⤷ 引用 1 · Quote (@quote)</b></p>`,
		`<hr/><p><b>Main (@main)</b></p>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	if !strings.Contains(html, "⤷") {
		t.Fatalf("quote depth arrow missing: %s", html)
	}
	if strings.Contains(html, "<blockquote><p><b>引用") {
		t.Fatalf("quotes must not use blockquote: %s", html)
	}
	if strings.Count(beforeMain(html, "Main (@main)"), "<hr/>") != 2 {
		t.Fatalf("want one rule between context groups and one before the main post: %s", html)
	}
	// A15: no bare rule right after the summary or right before </details>.
	open := strings.Index(html, "</summary>")
	if open < 0 || strings.HasPrefix(html[open+len("</summary>"):], "<hr/>") {
		t.Fatalf("fold starts with a rule: %s", html)
	}
	closeAt := strings.Index(html, "</details>")
	if closeAt < 0 || strings.HasSuffix(html[:closeAt], "<hr/>") {
		t.Fatalf("fold ends with a rule: %s", html)
	}
}

// A20: the summary names what is folded, and a plain post shows no zero count.
func TestRichSummaryCounts(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "main", Author: model.Author{Name: "Main", ScreenName: "main"},
		Parent: &model.Tweet{
			ID: "2", Text: "parent", Author: model.Author{Name: "Parent", ScreenName: "parent"},
			Parent: &model.Tweet{ID: "3", Text: "grand", Author: model.Author{Name: "Grand", ScreenName: "grand"}},
		},
		Quote: &model.Tweet{ID: "4", Text: "quote", Author: model.Author{Name: "Quote", ScreenName: "quote"}},
	}
	if html := BuildWith(tweet, Options{}); !strings.Contains(html, `<summary>点我看全文 · 2 条上文 · 1 层引用</summary>`) {
		t.Fatalf("summary counts wrong: %s", html)
	}
	plain := &model.Tweet{ID: "5", Text: "plain", Author: model.Author{Name: "P", ScreenName: "p"}}
	if html := BuildWith(plain, Options{}); !strings.Contains(html, `<summary>点我看全文</summary>`) || strings.Contains(html, "0 条上文") || strings.Contains(html, "0 层引用") {
		t.Fatalf("plain summary wrong: %s", html)
	}
}

// The reply context is capped at three levels; the older layers are counted
// instead of printed.
func TestRichParentDepthCap(t *testing.T) {
	tweet := &model.Tweet{ID: "1", Text: "main", Author: model.Author{Name: "A", ScreenName: "a"}}
	cursor := tweet
	for index := 2; index <= 5; index++ {
		parent := &model.Tweet{
			ID: strconv.Itoa(index), Text: "parent " + strconv.Itoa(index),
			Author: model.Author{Name: "P" + strconv.Itoa(index), ScreenName: "p" + strconv.Itoa(index)},
		}
		cursor.Parent = parent
		cursor = parent
	}
	html := BuildWith(tweet, Options{})
	for _, want := range []string{
		`<p><i>另有 1 条更早的回复未显示</i></p>`,
		`⤷ 上文 1 · P2 (@p2)`,
		`⤷ 上文 3 · P4 (@p4)`,
		`<summary>点我看全文 · 3 条上文</summary>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	if strings.Contains(html, "P5 (@p5)") || strings.Contains(html, "parent 5") {
		t.Fatalf("fourth parent leaked: %s", html)
	}
}

// Only the first two quote levels get a container; deeper ones stay paragraphs.
func TestRichQuoteNestingCap(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "MAIN", Author: model.Author{Name: "Main", ScreenName: "main"},
		Quote: &model.Tweet{
			ID: "2", Text: "OUTER", Author: model.Author{Name: "Outer", ScreenName: "outer"},
			Quote: &model.Tweet{
				ID: "3", Text: "INNER", Author: model.Author{Name: "Inner", ScreenName: "inner"},
				Quote: &model.Tweet{ID: "4", Text: "DEEP", Author: model.Author{Name: "Deep", ScreenName: "deep"}},
			},
		},
	}
	html := BuildWith(tweet, Options{})
	if strings.Count(html, "<blockquote>") != 0 {
		t.Fatalf("quotes must not use blockquote: %s", html)
	}
	if !strings.Contains(html, `<p><b>⤷⤷⤷ 引用 3 · Deep (@deep)</b></p>`) {
		t.Fatalf("deepest quote must carry three arrows: %s", html)
	}
}

// beforeMain is the folded body above the main author line.
func beforeMain(html, author string) string {
	if at := strings.Index(html, author); at >= 0 {
		return html[:at]
	}
	return html
}

func TestMediaFilterKeepsWantedItems(t *testing.T) {
	tweet := &model.Tweet{
		ID: "9", Text: "with media", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{
			{Type: "photo", URL: "https://pbs.twimg.com/one.jpg"},
			{Type: "photo", URL: "https://pbs.twimg.com/two.png"},
		},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true, AllowMedia: photosOnly})
	if !strings.Contains(html, "one.jpg") {
		t.Fatalf("first item should be kept: %s", html)
	}
	if strings.Contains(html, "two.png") {
		t.Fatalf("second item should be dropped: %s", html)
	}
}

func photosOnly(_ string, index int) bool { return index == 0 }

func TestImageURLKeepsExtension(t *testing.T) {
	for source, want := range map[string]string{
		"https://pbs.twimg.com/media/X.png?name=orig":  "/api/img/media.png?u=",
		"https://pbs.twimg.com/media/X.webp":           "/api/img/media.webp?u=",
		"https://pbs.twimg.com/media/X.jpg?name=large": "/api/img/media.jpg?u=",
	} {
		got := mediaURL("https://x.test", "/api/img", source, imageExt(source))
		if !strings.HasPrefix(got, "https://x.test"+want) {
			t.Fatalf("%s -> %s (want prefix %s)", source, got, want)
		}
	}
}

// A long-form article must be summarized in the message, not inlined: an
// unbounded article pushes the whole message behind Telegram's "显示更多".
func TestArticleIsSummarized(t *testing.T) {
	body := make([]model.ArticleBlock, 0, 60)
	for range 60 {
		body = append(body, model.ArticleBlock{Type: "p", Text: strings.Repeat("这是一段很长的正文。", 20)})
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{Name: "A", ScreenName: "a"}, Text: "主帖",
		Article: &model.Article{Title: "标题", URL: "https://x.com/i/article/9", Body: body},
	}
	html := BuildWith(tweet, Options{})
	if len([]rune(html)) > 2000 {
		t.Fatalf("article not summarized: %d runes", len([]rune(html)))
	}
	if !strings.Contains(html, `<h3><a href="https://x.com/i/article/9">标题</a></h3>`) {
		t.Fatalf("article title not linked: %s", html)
	}
	if !strings.Contains(html, `全文：<a href="https://x.com/i/article/9">x.com</a>`) {
		t.Fatalf("article link missing: %s", html)
	}
	if !strings.Contains(html, "文章共 12000 字，此处显示开头") {
		t.Fatalf("truncation notice missing: %s", html)
	}
}

// A long-form article is quoted, labelled and linked: the post body keeps the
// last sentence clean and the block carries the link instead.
func TestArticleRenderedAsQuotedBlock(t *testing.T) {
	const articleID = "2129742444761862144"
	tweet := &model.Tweet{
		ID: "2129747980282737127", URL: "https://x.com/GenAI_is_real/status/2129747980282737127",
		Text:   "很遗憾，我已经彻底告别了我的学生时代。\n\n很高兴，我已经彻底告别了我的学生时代。 https://x.com/i/article/" + articleID,
		Author: model.Author{Name: "GenAI is real", ScreenName: "GenAI_is_real"},
		Article: &model.Article{
			ID: articleID, Title: "年末总结·二",
			Body: []model.ArticleBlock{
				{Type: "p", Text: "11 月的时候，学长学姐们邀请我去做一次分享。"},
				{Type: "p", Text: "收到邀请时，我只能苦笑。"},
			},
		},
	}
	html := BuildWith(tweet, Options{})
	labelAt := strings.Index(html, "长文章")
	if labelAt < 0 {
		t.Fatalf("article label missing: %s", html)
	}
	if body := html[:labelAt]; strings.Contains(body, "https://x.com/i/article/") {
		t.Fatalf("body repeats the article url: %s", body)
	}
	if !strings.Contains(html, "<p>很高兴，我已经彻底告别了我的学生时代。</p>") {
		t.Fatalf("last sentence lost or padded: %s", html)
	}
	if !strings.Contains(html, `<p>&nbsp;</p><blockquote><p><b>长文章</b></p><p>&nbsp;</p><h3><a href="https://x.com/i/article/`+articleID+`">年末总结·二</a></h3><p>&nbsp;</p>`) {
		t.Fatalf("article block header wrong: %s", html)
	}
	if !strings.Contains(html, `<p>&nbsp;</p><p>全文：<a href="https://x.com/i/article/`+articleID+`">x.com</a></p></blockquote>`) {
		t.Fatalf("article footer wrong: %s", html)
	}
}

// The article link may close the post body or sit on its own line; the block
// carries it either way, and no empty paragraph may be left behind.
func TestArticleLinkStrippedFromBody(t *testing.T) {
	const articleID = "2129742444761862144"
	article := &model.Article{ID: articleID, Title: "年末总结·二"}
	for _, test := range []struct{ name, value, want string }{
		{"inline", "学生时代。 https://x.com/i/article/" + articleID, "学生时代。"},
		{"own line", "第一段。\nhttps://x.com/i/article/" + articleID + "\n第二段。", "第一段。\n第二段。"},
		{"absent", "第一段。\n\n第二段。", "第一段。\n\n第二段。"},
		// Blank lines on both sides of the removed line must not double up.
		{"blank around own line", "第一段。\n\nhttps://x.com/i/article/" + articleID + "\n\n第二段。", "第一段。\n\n第二段。"},
	} {
		if got := stripArticleURL(test.value, article); got != test.want {
			t.Fatalf("%s: %q -> %q (want %q)", test.name, test.value, got, test.want)
		}
	}
}

// X appends tracking parameters to the same article link; the whole token goes,
// in either direction, and no query string is left dangling.
func TestArticleLinkMatchedByDestination(t *testing.T) {
	const link = "https://x.com/i/article/9"
	for _, test := range []struct {
		name, articleURL, value, want string
	}{
		{"body carries query", link, "学生时代。 " + link + "?s=20", "学生时代。"},
		{"card carries query", link + "?s=20", "学生时代。 " + link, "学生时代。"},
		{"trailing slash", link, "学生时代。 " + link + "/", "学生时代。"},
		{"other urls kept", link, "看 https://example.com/a 和 " + link + "?s=20", "看 https://example.com/a 和"},
	} {
		article := &model.Article{URL: test.articleURL, Title: "文"}
		if got := stripArticleURL(test.value, article); got != test.want {
			t.Fatalf("%s: %q -> %q (want %q)", test.name, test.value, got, test.want)
		}
	}
}

// An article without a title renders no block, so removing its link would throw
// the body's only copy away. The guard is in stripArticleURL and writeArticle.
func TestEmptyTitleArticleKeepsBodyLink(t *testing.T) {
	const text = "学生时代。 https://x.com/i/article/9"
	article := &model.Article{ID: "9", Body: []model.ArticleBlock{{Type: "p", Text: "正文"}}}
	if got := stripArticleURL(text, article); got != text {
		t.Fatalf("empty title must keep the body link: %q -> %q", text, got)
	}
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1", Text: text,
		Author: model.Author{Name: "A", ScreenName: "a"}, Article: article,
	}
	html := BuildWith(tweet, Options{})
	if !strings.Contains(html, "https://x.com/i/article/9") {
		t.Fatalf("body link dropped with no block to carry it: %s", html)
	}
	if strings.Contains(html, "长文章") {
		t.Fatalf("empty title must render no article block: %s", html)
	}
}

// The removed URL line must not leave a doubled paragraph break behind.
func TestArticleLinkLeavesNoDoubleBlankParagraph(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1", Text: "第一段。\n\nhttps://x.com/i/article/9\n\n第二段。",
		Author: model.Author{Name: "A", ScreenName: "a"}, Article: &model.Article{ID: "9", Title: "文"},
	}
	html := BuildWith(tweet, Options{})
	if !strings.Contains(html, "<p>第一段。</p><p>&nbsp;</p><p>第二段。</p>") {
		t.Fatalf("body paragraphs not folded correctly: %s", html)
	}
	collapsed := BuildWith(&model.Tweet{
		ID: "2", Author: model.Author{Name: "A", ScreenName: "a"}, Text: "第一段。\n\n\n\n第二段。",
	}, Options{})
	if !strings.Contains(collapsed, "<p>第一段。</p><p>&nbsp;</p><p>第二段。</p>") ||
		strings.Contains(collapsed, "<p>&nbsp;</p><p>&nbsp;</p>") {
		t.Fatalf("consecutive blank lines must collapse to one: %s", collapsed)
	}
}

// A pure article carrier's body is only the article URL, which the article
// block owns. The author separator must not be doubled before the block.
func TestArticleCarrierHasSingleAuthorGap(t *testing.T) {
	const articleID = "2120892917719961600"
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/waveking1314/status/1",
		Text:   "https://x.com/i/article/" + articleID,
		Author: model.Author{Name: "WaveKing", ScreenName: "waveking1314"},
		Article: &model.Article{
			ID: articleID, Title: "如何用 Fable 5.2 全天候开发交易策略",
			Body: []model.ArticleBlock{
				{Type: "p", Text: "第一段"},
				{Type: "heading", Text: "小标题"},
				{Type: "list", Text: "项一"},
			},
		},
	}
	html := BuildWith(tweet, Options{})
	want := `<p><b>WaveKing (@waveking1314)</b></p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`
	if !strings.Contains(html, want) {
		t.Fatalf("author/article separator wrong: %s", html)
	}
	if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
		t.Fatalf("article carrier doubled the blank paragraph: %s", html)
	}
	for _, block := range []string{
		`<p>第一段</p>`, `<h4>小标题</h4>`, `<ul><li>项一</li></ul>`,
		`全文：<a href="https://x.com/i/article/` + articleID + `">x.com</a>`,
	} {
		if !strings.Contains(html, block) {
			t.Fatalf("article block %q missing: %s", block, html)
		}
	}
}

// When the post still has body text after the article URL is stripped, the
// article keeps its normal one-paragraph gap from that body.
func TestArticleBodyKeepsSingleGap(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1",
		Text:   "正文内容 https://x.com/i/article/9",
		Author: model.Author{Name: "A", ScreenName: "a"},
		Article: &model.Article{
			ID: "9", Title: "文", Body: []model.ArticleBlock{{Type: "p", Text: "文章正文"}},
		},
	}
	html := BuildWith(tweet, Options{})
	if !strings.Contains(html, `<p>正文内容</p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`) {
		t.Fatalf("body/article separator wrong: %s", html)
	}
	if strings.Contains(html, `<p>正文内容</p><blockquote>`) {
		t.Fatalf("body/article separator missing: %s", html)
	}
	if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
		t.Fatalf("body/article doubled the blank paragraph: %s", html)
	}
}

// With no author line, the article block still starts from a single blank
// paragraph and keeps its content.
func TestArticleCarrierWithoutAuthor(t *testing.T) {
	const articleID = "9"
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/i/status/1",
		Text: "https://x.com/i/article/" + articleID,
		Article: &model.Article{
			ID: articleID, Title: "文章", Body: []model.ArticleBlock{{Type: "p", Text: "文章正文"}},
		},
	}
	html := BuildWith(tweet, Options{})
	want := `<details><summary>点我看全文</summary><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`
	if !strings.Contains(html, want) {
		t.Fatalf("authorless article separator wrong: %s", html)
	}
	if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
		t.Fatalf("authorless article doubled the blank paragraph: %s", html)
	}
	for _, block := range []string{
		`<h3><a href="https://x.com/i/article/9">文章</a></h3>`,
		`<p>文章正文</p>`,
		`全文：<a href="https://x.com/i/article/9">x.com</a>`,
	} {
		if !strings.Contains(html, block) {
			t.Fatalf("authorless article block %q missing: %s", block, html)
		}
	}
}

// Media written after the author line needs its own gap before the article;
// omitting that media reuses the author line's separator instead of adding one.
func TestMediaBeforeArticleGap(t *testing.T) {
	newTweet := func() *model.Tweet {
		return &model.Tweet{
			ID: "1", URL: "https://x.com/a/status/1",
			Author:  model.Author{Name: "A", ScreenName: "a"},
			Media:   []model.Media{{Type: "photo", URL: "https://pbs.twimg.com/media/a.jpg"}},
			Article: &model.Article{ID: "9", Title: "文章", Body: []model.ArticleBlock{{Type: "p", Text: "文章正文"}}},
		}
	}
	t.Run("media included", func(t *testing.T) {
		html := BuildWith(newTweet(), Options{IncludeMedia: true})
		want := `<figure><img src="https://pbs.twimg.com/media/a.jpg"/></figure><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`
		if !strings.Contains(html, want) {
			t.Fatalf("media/article separator wrong: %s", html)
		}
		if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
			t.Fatalf("media/article doubled the blank paragraph: %s", html)
		}
	})
	t.Run("media omitted", func(t *testing.T) {
		html := BuildWith(newTweet(), Options{IncludeMedia: false})
		want := `<p><b>A (@a)</b></p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`
		if !strings.Contains(html, want) {
			t.Fatalf("media-omitted article separator wrong: %s", html)
		}
		if strings.Contains(html, "<figure>") || strings.Contains(html, "pbs.twimg.com/media/a.jpg") {
			t.Fatalf("media omitted option still rendered media: %s", html)
		}
		if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
			t.Fatalf("media-omitted article doubled the blank paragraph: %s", html)
		}
	})
}

// A body containing only whitespace around the article URL collapses away and
// must not add a second blank paragraph before the article block.
func TestWhitespaceArticleCarrierHasSingleGap(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1",
		Text:   "\n  \nhttps://x.com/i/article/9\n \n",
		Author: model.Author{Name: "A", ScreenName: "a"},
		Article: &model.Article{
			ID: "9", Title: "文章", Body: []model.ArticleBlock{{Type: "p", Text: "文章正文"}},
		},
	}
	html := BuildWith(tweet, Options{})
	want := `<p><b>A (@a)</b></p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`
	if !strings.Contains(html, want) {
		t.Fatalf("whitespace article separator wrong: %s", html)
	}
	if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
		t.Fatalf("whitespace article doubled the blank paragraph: %s", html)
	}
	if !strings.Contains(html, `<h3><a href="https://x.com/i/article/9">文章</a></h3>`) ||
		!strings.Contains(html, `<p>文章正文</p>`) {
		t.Fatalf("whitespace article content missing: %s", html)
	}
}

// Article blocks in parent and quote context follow the same single-gap rule.
func TestContextArticleGaps(t *testing.T) {
	article := func(id, title string) *model.Article {
		return &model.Article{
			ID: id, Title: title,
			Body: []model.ArticleBlock{{Type: "p", Text: title + "正文"}},
		}
	}
	for _, tc := range []struct {
		name                  string
		parentText, quoteText string
		wantParent, wantQuote string
	}{
		{
			name:       "article only",
			parentText: "https://x.com/i/article/8",
			quoteText:  "https://x.com/i/article/9",
			wantParent: `<p><b>⤷ 上文 1 · Parent (@parent)</b></p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`,
			wantQuote:  `<p><b>⤷ 引用 1 · Quote (@quote)</b></p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`,
		},
		{
			name:       "body and article",
			parentText: "父帖正文 https://x.com/i/article/8",
			quoteText:  "引用正文 https://x.com/i/article/9",
			wantParent: `<p>父帖正文</p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`,
			wantQuote:  `<p>引用正文</p><p>&nbsp;</p><blockquote><p><b>长文章</b></p>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tweet := &model.Tweet{
				ID: "1", Text: "主帖", Author: model.Author{Name: "Main", ScreenName: "main"},
				Parent: &model.Tweet{
					ID: "2", Text: tc.parentText, Author: model.Author{Name: "Parent", ScreenName: "parent"},
					Article: article("8", "父文章"),
				},
				Quote: &model.Tweet{
					ID: "3", Text: tc.quoteText, Author: model.Author{Name: "Quote", ScreenName: "quote"},
					Article: article("9", "引文章"),
				},
			}
			html := BuildWith(tweet, Options{})
			for _, want := range []string{tc.wantParent, tc.wantQuote} {
				if !strings.Contains(html, want) {
					t.Fatalf("context article separator missing %q: %s", want, html)
				}
			}
			if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
				t.Fatalf("context article doubled the blank paragraph: %s", html)
			}
		})
	}
}

// Safe mode also uses the author paragraph as the article gap instead of
// emitting two consecutive blank paragraphs.
func TestSafeArticleCarrierHasSingleGap(t *testing.T) {
	const articleID = "9"
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1",
		Text:   "https://x.com/i/article/" + articleID,
		Author: model.Author{Name: "A", ScreenName: "a"},
		Article: &model.Article{
			ID: articleID, Title: "文章", Body: []model.ArticleBlock{{Type: "p", Text: "正文"}},
		},
	}
	html := BuildWith(tweet, Options{Safe: true})
	want := `<p><b>A (@a)</b></p><p>&nbsp;</p><p><b>长文章</b></p>`
	if !strings.Contains(html, want) {
		t.Fatalf("safe author/article separator wrong: %s", html)
	}
	if strings.Contains(html, "<p>&nbsp;</p><p>&nbsp;</p>") {
		t.Fatalf("safe article doubled the blank paragraph: %s", html)
	}
	if !strings.Contains(html, `<b><a href="https://x.com/i/article/9">文章</a></b>`) ||
		!strings.Contains(html, `<p>正文</p>`) {
		t.Fatalf("safe article content lost: %s", html)
	}
}

// An article link renders the article itself: title above the fold, the full
// body inside it, and the carrying post under it. No export card, no media.
func TestBuildArticleOnlyStructure(t *testing.T) {
	tweet := &model.Tweet{
		ID: "123456", URL: "https://x.com/i/status/123456",
		Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Text:   "post text https://x.com/i/article/9",
		Media:  []model.Media{{Type: "photo", URL: "https://pbs.twimg.com/a.jpg"}},
		Article: &model.Article{
			ID: "9", Title: "标题 <b>&",
			Body: []model.ArticleBlock{
				{Type: "p", Text: "第一段 <script>"},
				{Type: "heading", Text: "小标题"},
				{Type: "list", Text: "one"},
				{Type: "list", Text: "two"},
				{Type: "quote", Text: "引用"},
			},
		},
	}
	html := BuildArticleOnly(tweet, Options{TraceID: "ABCD1234", Comment: "我的评论"})
	for _, want := range []string{
		`<h2>标题 &lt;b&gt;&amp;</h2><a name="via"></a><footer id="via"><a href="https://x.com/alice/status/123456">https://x.com/alice/status/123456</a><br/>#ABCD1234</footer><details><summary>展开阅读文章全文</summary>`,
		`<p>第一段 &lt;script&gt;</p><p>&nbsp;</p><h4>小标题</h4>`,
		`</h4><p>&nbsp;</p><ul><li>one</li><li>two</li></ul>`,
		`</ul><p>&nbsp;</p><blockquote><p>引用</p></blockquote>`,
		`</details><blockquote><p>我的评论</p></blockquote>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	for _, unwanted := range []string{"<figure", "<img", "/api/card", "<video", "文章共", "文章过长", `href="#via"`, "<p>&nbsp;</p></details>", "</h2><p>&nbsp;</p>"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("unexpected %q in %s", unwanted, html)
		}
	}
	if titleAt, foldAt, footerAt := strings.Index(html, "<h2>"), strings.Index(html, "<details>"), strings.Index(html, `<a name="via"></a><footer id="via">`); titleAt < 0 || foldAt < 0 || footerAt < 0 || !(titleAt < footerAt && footerAt < foldAt) {
		t.Fatalf("title, footer and fold order wrong: title=%d footer=%d fold=%d", titleAt, footerAt, foldAt)
	}
}

// The article-only message carries every block, not the 240-rune teaser the
// inline article block uses.
func TestBuildArticleOnlyKeepsFullBody(t *testing.T) {
	blocks := make([]model.ArticleBlock, 0, 25)
	for index := range 25 {
		blocks = append(blocks, model.ArticleBlock{Type: "p", Text: "段落 " + strconv.Itoa(index)})
	}
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{ScreenName: "a"},
		Article: &model.Article{ID: "9", Title: "长文", Body: blocks},
	}
	html := BuildArticleOnly(tweet, Options{})
	if strings.Contains(html, "显示开头") || strings.Contains(html, "已截断") || strings.Contains(html, articleBlockSeparator+"</details>") {
		t.Fatalf("body should not be truncated: %s", html)
	}
	if !strings.Contains(html, "<p>段落 24</p></details>") {
		t.Fatalf("last block missing: %s", html)
	}
}

func inlineArticleTweet(text string) *model.Tweet {
	return &model.Tweet{
		ID: "1", Author: model.Author{ScreenName: "a"},
		Article: &model.Article{ID: "9", Title: "标题", Body: []model.ArticleBlock{{Type: "p", Text: text}}},
	}
}

func articleInlineCost(tweet *model.Tweet, comment string) int {
	plan := articlePlan(tweet, comment, "")
	var body strings.Builder
	writeArticleFull(&body, tweet.Article, articleUnlimited)
	return articleInlineRunes - plan.bodyBudget + len([]rune(body.String()))
}

func TestBuildArticleOnlyTruncates(t *testing.T) {
	tweet := inlineArticleTweet(strings.Repeat("字", articleInlineRunes+2000))
	html := BuildArticleOnly(tweet, Options{})
	wantNotice := `<p>&nbsp;</p><p><i>文章过长，已截断</i> <a href="#via">查看原文 ↑</a></p></details>`
	if !strings.Contains(html, wantNotice) {
		t.Fatalf("truncation notice missing: %s", html)
	}
	if !strings.Contains(html, `href="#via"`) {
		t.Fatalf("truncation notice lost the via jump: %s", html)
	}
	if strings.Count(html, "https://x.com/a/status/1") != 2 {
		t.Fatalf("source URL must appear only in the footer: %s", html)
	}
	if runes := len([]rune(html)); runes > articleInlineRunes {
		t.Fatalf("%d runes exceeds the %d cap", runes, articleInlineRunes)
	}
}

func TestBuildArticleOnlyFooterWithoutTrace(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{ScreenName: "a"},
		Article: &model.Article{ID: "9", Title: "文", Body: []model.ArticleBlock{{Type: "p", Text: "正文"}}},
	}
	html := BuildArticleOnly(tweet, Options{})
	if !strings.Contains(html, `<h2>文</h2><a name="via"></a><footer id="via"><a href="https://x.com/a/status/1">https://x.com/a/status/1</a></footer><details>`) {
		t.Fatalf("footer must sit between the title and the fold: %s", html)
	}
}

// Adjacent article blocks get an explicit blank paragraph; list items stay
// tight inside their one <ul>.
func TestBuildArticleOnlyParagraphSpacing(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Author: model.Author{ScreenName: "a"},
		Article: &model.Article{ID: "9", Title: "标题", Body: []model.ArticleBlock{
			{Type: "p", Text: "第一段"},
			{Type: "p", Text: "第二段"},
			{Type: "list", Text: "one"},
			{Type: "list", Text: "two"},
			{Type: "quote", Text: "引用"},
		}},
	}
	html := BuildArticleOnly(tweet, Options{})
	for _, want := range []string{
		`<p>第一段</p><p>&nbsp;</p><p>第二段</p>`,
		`<p>第二段</p><p>&nbsp;</p><ul><li>one</li><li>two</li></ul>`,
		`</ul><p>&nbsp;</p><blockquote><p>引用</p></blockquote>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	if strings.Contains(html, "<li>one</li><p>&nbsp;</p><li>") {
		t.Fatalf("list items must not be split by a blank paragraph: %s", html)
	}
}

// The inline budget is the whole rendered message: 7,000 runes. The boundary
// and property tests keep ArticleNeedsTelegraph and BuildArticleOnly aligned.
func TestArticleNeedsTelegraphBoundary(t *testing.T) {
	if ArticleNeedsTelegraph(nil, "", "") {
		t.Fatal("nil article must stay inline")
	}
	tweet := inlineArticleTweet("")
	plan := articlePlan(tweet, "", "")
	tweet.Article.Body[0].Text = strings.Repeat("字", plan.bodyBudget-len("<p></p>"))
	if got := articleInlineCost(tweet, ""); got != articleInlineRunes {
		t.Fatalf("boundary cost = %d, want %d", got, articleInlineRunes)
	}
	if ArticleNeedsTelegraph(tweet, "", "") {
		t.Fatal("article at exactly 7,000 runes must stay inline")
	}
	if strings.Contains(BuildArticleOnly(tweet, Options{}), articleOnlyTruncated) {
		t.Fatal("article at exactly 7,000 runes was truncated")
	}
	tweet.Article.Body[0].Text += "字"
	if got := articleInlineCost(tweet, ""); got != articleInlineRunes+1 {
		t.Fatalf("over-boundary cost = %d, want %d", got, articleInlineRunes+1)
	}
	if !ArticleNeedsTelegraph(tweet, "", "") {
		t.Fatal("article over 7,000 runes must go to Telegraph")
	}
	if !strings.Contains(BuildArticleOnly(tweet, Options{}), articleOnlyTruncated) {
		t.Fatal("article over 7,000 runes was not truncated")
	}
}

func TestArticleNeedsTelegraphMatchesTruncation(t *testing.T) {
	many := make([]model.ArticleBlock, 30)
	for index := range many {
		many[index] = model.ArticleBlock{Type: "p", Text: "段落 " + strconv.Itoa(index)}
	}
	manyTweet := &model.Tweet{
		ID: "1", Author: model.Author{ScreenName: "a"},
		Article: &model.Article{ID: "9", Title: "标题", Body: many},
	}
	runes700 := inlineArticleTweet(strings.Repeat("字", 700))
	cases := []struct {
		name    string
		tweet   *model.Tweet
		comment string
	}{
		{"empty", inlineArticleTweet(""), ""},
		{"700 runes", runes700, ""},
		{"30 short blocks", manyTweet, ""},
		{"over budget", inlineArticleTweet(strings.Repeat("字", articleInlineRunes+2000)), ""},
		{"3000-rune comment", runes700, strings.Repeat("评", 3000)},
		{"30000-rune comment", runes700, strings.Repeat("评", 30000)},
	}
	for _, test := range cases {
		needs := ArticleNeedsTelegraph(test.tweet, test.comment, "")
		html := BuildArticleOnly(test.tweet, Options{Comment: test.comment})
		truncated := strings.Contains(html, articleOnlyTruncated)
		if needs != truncated {
			t.Fatalf("%s: needsTelegraph=%v, truncated=%v", test.name, needs, truncated)
		}
		if runes := len([]rune(html)); runes > articleInlineRunes {
			t.Fatalf("%s: %d runes exceeds the %d cap", test.name, runes, articleInlineRunes)
		}
	}
	if html := BuildArticleOnly(runes700, Options{}); strings.Contains(html, articleOnlyTruncated) {
		t.Fatalf("700 runes were truncated: %s", html)
	}
	if html := BuildArticleOnly(manyTweet, Options{}); strings.Contains(html, articleOnlyTruncated) ||
		!strings.Contains(html, "段落 29") {
		t.Fatalf("30 short blocks were not fully inline: %s", html)
	}
}

// The Telegraph teaser keeps the article-only skeleton: title, source line
// above the fold, an opening summary and the full-text link.
func TestBuildArticleTelegraph(t *testing.T) {
	tweet := &model.Tweet{
		ID: "123456", Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Article: &model.Article{ID: "9", Title: "标题", Body: []model.ArticleBlock{
			{Type: "p", Text: strings.Repeat("摘", 450)},
		}},
	}
	html := BuildArticleTelegraph(tweet, "https://telegra.ph/long-1", Options{TraceID: "ABCD1234", Comment: "评论"})
	for _, want := range []string{
		`<h2>标题</h2><a name="via"></a><footer id="via"><a href="https://x.com/alice/status/123456">https://x.com/alice/status/123456</a><br/>#ABCD1234</footer><details><summary>展开阅读文章全文</summary>`,
		`<p>全文：<a href="https://telegra.ph/long-1">telegra.ph</a></p>`,
		`</details><blockquote><p>评论</p></blockquote>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	if strings.Contains(html, `href="#via"`) || strings.Contains(html, "文章过长") {
		t.Fatalf("teaser carries no truncation notice: %s", html)
	}
	if strings.Count(html, "摘") > 401 {
		t.Fatalf("summary must be capped: %d runes", strings.Count(html, "摘"))
	}
	if runes := len([]rune(html)); runes > articleInlineRunes {
		t.Fatalf("teaser is %d runes", runes)
	}
}

// The whole message shares the 7,000-rune budget: title, footer, fold tags,
// body and comment. A huge comment is capped, and a long body is cut with a
// notice instead of pushing the message over the cap.
func TestBuildArticleOnlyReservesBudgetForComment(t *testing.T) {
	tweet := func(body string) *model.Tweet {
		return &model.Tweet{
			ID: "1", Author: model.Author{ScreenName: "a"},
			Article: &model.Article{ID: "9", Title: "标题", Body: []model.ArticleBlock{{Type: "p", Text: body}}},
		}
	}
	for _, test := range []struct {
		name, body, comment       string
		bodyTruncated, commentCut bool
	}{
		{"5000 body + 3000 comment", strings.Repeat("字", 5000), strings.Repeat("评", 3000), true, true},
		{"short body + 3000 comment", "短文", strings.Repeat("评", 3000), false, true},
		{"short body + huge comment", "短文", strings.Repeat("评", 30000), false, true},
		{"5000 body + huge comment", strings.Repeat("字", 5000), strings.Repeat("评", 30000), true, true},
	} {
		html := BuildArticleOnly(tweet(test.body), Options{Comment: test.comment, TraceID: "ABCD1234"})
		if runes := len([]rune(html)); runes > articleInlineRunes {
			t.Fatalf("%s: %d runes exceeds the %d cap", test.name, runes, articleInlineRunes)
		}
		if got := strings.Contains(html, articleOnlyTruncated); got != test.bodyTruncated {
			t.Fatalf("%s: body truncated=%v, want %v: %s", test.name, got, test.bodyTruncated, html)
		}
		if got := strings.Contains(html, articleCommentTruncated); got != test.commentCut {
			t.Fatalf("%s: comment truncated=%v, want %v: %s", test.name, got, test.commentCut, html)
		}
		// The fold must never end up empty when it is truncated: the reader still
		// needs text to read.
		if test.bodyTruncated && !strings.Contains(html, "<details><summary>展开阅读文章全文</summary><p>字") {
			t.Fatalf("%s: truncated body is empty: %s", test.name, html)
		}
	}
}

// A post without an article keeps the plain body unchanged: the fold is the
// last element, with no stats tail.
func TestPlainPostBodyUnchanged(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1", Text: "hello <world>",
		Author: model.Author{Name: "A", ScreenName: "a"},
	}
	want := `<footer><a href="https://x.com/a/status/1">https://x.com/a/status/1</a></footer>` +
		`<details><summary>点我看全文</summary><p><b>A (@a)</b></p><p>&nbsp;</p><p>hello &lt;world&gt;</p></details>`
	if got := BuildWith(tweet, Options{}); got != want {
		t.Fatalf("plain body changed:\n got %s\nwant %s", got, want)
	}
}

// assertNoStats fails when a rendered message carries the counters or the
// timestamp that belong to the export card.
func assertNoStats(t *testing.T, label, html string) {
	t.Helper()
	for _, unwanted := range []string{"♥︎", "⇄", "↩︎", "▤", "⚑", "2026/11/27"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("%s kept stats output %q: %s", label, unwanted, html)
		}
	}
}

// Folding a post must not append a stats line after the fold or the comment.
func TestNoStatsFooter(t *testing.T) {
	views := int64(7_654_321)
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1", Text: "body", CreatedAt: "Tue, 26 Nov 2026 18:01:29 GMT",
		Likes: 12_345, Retweets: 2, Replies: 1, Views: &views, Bookmarks: 1_200_000,
		Author: model.Author{Name: "A", ScreenName: "a"},
	}
	html := BuildWith(tweet, Options{})
	assertNoStats(t, "plain", html)
	if !strings.HasSuffix(html, "</details>") {
		t.Fatalf("plain post has a tail after the fold: %s", html)
	}
	withComment := BuildWith(tweet, Options{Comment: "评论"})
	assertNoStats(t, "comment", withComment)
	if !strings.HasSuffix(withComment, "</blockquote>") {
		t.Fatalf("comment post has a tail after the comment: %s", withComment)
	}
	safe := BuildWith(tweet, Options{Safe: true})
	assertNoStats(t, "safe", safe)
	if strings.Contains(safe, "<blockquote>") {
		t.Fatalf("safe mode kept the blockquote: %s", safe)
	}
}

// Fixture cards end with the fold too, not a stats line.
func TestNoStatsFooterFixtures(t *testing.T) {
	for name, tweet := range map[string]*model.Tweet{
		"F1": fixtureNoteCard(),
		"F2": fixtureYouTubeQuote(),
	} {
		tweet.Likes, tweet.Retweets, tweet.Replies, tweet.Bookmarks = 1234, 56, 7, 890
		tweet.CreatedAt = "Tue, 26 Nov 2026 18:01:29 GMT"
		html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
		assertNoStats(t, name, html)
	}
}

// Article-only messages and Telegraph teasers end with the body or comment;
// nothing is reserved or printed for a stats line.
func TestNoStatsFooterArticle(t *testing.T) {
	views := int64(1200)
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1", CreatedAt: "Tue, 26 Nov 2026 18:01:29 GMT",
		Likes: 10, Retweets: 2, Replies: 1, Views: &views,
		Author: model.Author{Name: "A", ScreenName: "a"},
		Article: &model.Article{ID: "9", Title: "文", Body: []model.ArticleBlock{
			{Type: "p", Text: "正文"},
		}},
	}
	inline := BuildArticleOnly(tweet, Options{})
	assertNoStats(t, "article", inline)
	if !strings.HasSuffix(inline, "</details>") {
		t.Fatalf("article has a tail after the fold: %s", inline)
	}
	commented := BuildArticleOnly(tweet, Options{Comment: "评论"})
	assertNoStats(t, "article comment", commented)
	if !strings.HasSuffix(commented, "</blockquote>") {
		t.Fatalf("article comment has a tail after the comment: %s", commented)
	}
	teaser := BuildArticleTelegraph(tweet, "https://telegra.ph/x", Options{})
	assertNoStats(t, "telegraph", teaser)
	if !strings.HasSuffix(teaser, "</details>") {
		t.Fatalf("telegraph has a tail after the fold: %s", teaser)
	}
	if runes := len([]rune(inline)); runes > articleInlineRunes {
		t.Fatalf("article is %d runes", runes)
	}
}

const linkCardHref = "https://note.com/hibiki/n/nfa0a46d09e0b"

func linkCardTweet() *model.Tweet {
	return &model.Tweet{
		ID: "1", URL: "https://x.com/a/status/1",
		Text:   "考察・注意点 https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw \n\n二日酔い",
		Author: model.Author{Name: "A", ScreenName: "a"},
		LinkCard: &model.LinkCard{
			URL:         "https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw",
			Title:       "外链卡标题",
			Description: strings.Repeat("こちらは記事の要約です。", 30),
			Domain:      "note.com",
			Image:       "https://pbs.twimg.com/card_img/1?format=jpg&name=800x419",
			Kind:        "summary_large_image",
		},
	}
}

func TestRichLinkCardHTML(t *testing.T) {
	tweet := linkCardTweet()
	html := BuildWith(tweet, Options{VideoBase: "https://x.test/", IncludeMedia: true})
	want := `<figure><img src="https://x.test/api/card/1?panel=link"/>` +
		`<figcaption><a href="` + linkCardHref + `">外链卡标题</a></figcaption></figure>`
	if !strings.Contains(html, want) || !strings.Contains(html, `<p>考察・注意点</p>`) {
		t.Fatalf("panel or post text missing: %s", html)
	}
	if strings.Count(html, "<img ") != 1 || strings.Count(html, "<figcaption>") != 1 ||
		strings.Count(html, "外链卡标题") != 1 || strings.Count(html, "note.com") != 1 ||
		strings.Contains(html, "こちらは記事の要約です。") || strings.Contains(html, "card_img") {
		t.Fatalf("panel repeats the destination, thumbnail, title or summary: %s", html)
	}

	tweet.LinkCard.Title = " \t"
	html = BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, `<figcaption><a href="`+linkCardHref+`">开启原链接</a></figcaption>`) {
		t.Fatalf("untitled panel has no accessible link: %s", html)
	}
}

func TestRichLinkCardNestedOwnerAndMediaOrder(t *testing.T) {
	root := &model.Tweet{ID: "10", Text: "root body", Media: photoMedia(1)}
	root.Parent = linkCardTweet()
	root.Parent.ID = "20"
	root.Parent.LinkCard.Title = "parent preview"
	quote2 := linkCardTweet()
	quote2.ID = "40"
	quote2.LinkCard.Title = "deep preview"
	quote2.Media = []model.Media{
		{Type: "photo", URL: "https://pbs.twimg.com/first.jpg"},
		{Type: "photo", URL: "https://pbs.twimg.com/second.jpg"},
		{Type: "photo", URL: "https://pbs.twimg.com/third.jpg"},
	}
	root.Quote = &model.Tweet{ID: "30", Text: "quote one body", Quote: quote2}
	html := BuildWith(root, Options{VideoBase: "https://x.test", IncludeMedia: true})
	order := []string{
		`/api/card/20?panel=link&amp;root=10`,
		`引用 2`,
		`<tg-slideshow>`, `first.jpg`, `second.jpg`, `third.jpg`, `</tg-slideshow>`,
		`/api/card/40?panel=link&amp;root=10`,
		`deep preview</a></figcaption>`,
		`quote one body`, `root body`, `p0.jpg`,
	}
	remaining := html
	for _, want := range order {
		_, after, found := strings.Cut(remaining, want)
		if !found {
			t.Fatalf("missing or out-of-order %q: %s", want, html)
		}
		remaining = after
	}
	if strings.Count(html, "<img ") != 6 || strings.Contains(html, "card_img") {
		t.Fatalf("native photos or panel lost/duplicated: %s", html)
	}
}

func TestRichLinkCardMediaBudget(t *testing.T) {
	for _, count := range []int{49, 50} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			tweet := linkCardTweet()
			tweet.Media = photoMedia(count)
			html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
			if _, media, _ := htmlStats(html); media != 50 || strings.Count(html, "/api/img/") != count {
				t.Fatalf("panel did not share the 50-slot budget with the originals: %s", html)
			}
			if hasPanel := strings.Contains(html, "?panel=link"); hasPanel != (count == 49) {
				t.Fatalf("wrong layout for %d originals: %s", count, html)
			}
			if !strings.Contains(html, `<a href="`+linkCardHref+`">外链卡标题</a>`) {
				t.Fatalf("the card link disappeared: %s", html)
			}
		})
	}
}

// The translation repeats the link verbatim (with its own tracking query); it
// must be replaced too, or the same URL appears twice in one message.
func TestRichReplacesLinkCardURLInTranslation(t *testing.T) {
	tweet := linkCardTweet()
	tweet.Translation = "翻訳 https://note.com/hibiki/n/nfa0a46d09e0b?utm_source=x です"
	html := BuildWith(tweet, Options{})
	if strings.Contains(html, "utm_source") {
		t.Fatalf("translation kept the card URL: %s", html)
	}
	if !strings.Contains(html, "翻訳 です") {
		t.Fatalf("translation kept a URL remnant: %s", html)
	}
	if strings.Count(html, "<p><i>note.com</i></p>") != 1 {
		t.Fatalf("domain must appear once in the text preview: %s", html)
	}
}

// Inline previews and downgraded messages have no media tier: a player card
// is its title linking to the full destination, never a video embed.
func TestRichLinkCardWithoutMedia(t *testing.T) {
	tweet := linkCardTweet()
	tweet.LinkCard.Kind = "player"
	html := BuildWithoutMedia(tweet, "", "https://x.test")
	if strings.Contains(html, "<figure>") || strings.Contains(html, "/api/img") {
		t.Fatalf("image leaked into the no-media build: %s", html)
	}
	if strings.Contains(html, "▶") || strings.Contains(html, "视频") || strings.Contains(html, "<figcaption>") {
		t.Fatalf("player card kept a caption or label: %s", html)
	}
	const href = linkCardHref
	if !strings.Contains(html, `<p><a href="`+href+`">外链卡标题</a></p>`) {
		t.Fatalf("linked player title missing: %s", html)
	}
	if strings.Contains(html, `">`+href+`</a>`) {
		t.Fatalf("separate URL line kept: %s", html)
	}
	if strings.Count(html, "外链卡标题") != 1 {
		t.Fatalf("title appears more than once: %s", html)
	}
	if strings.Contains(html, "<video") {
		t.Fatalf("player card must stay static: %s", html)
	}
}

// The card fields come from a third party and must never inject markup.
func TestRichLinkCardEscapesText(t *testing.T) {
	tweet := linkCardTweet()
	tweet.LinkCard.URL = `https://note.com/a%2fb?foo=A%2bB&foo="quoted"&empty=&sort=off`
	tweet.LinkCard.Title = `<script>alert("x")</script>`
	tweet.LinkCard.Description = `a & b <c>`
	tweet.LinkCard.Domain = `evil<script>`
	const linked = `<a href="https://note.com/a%2fb?foo=A%2bB&amp;foo=&#34;quoted&#34;&amp;empty=&amp;sort=off">` +
		`&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;</a>`
	panel := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(panel, `<figcaption>`+linked+`</figcaption>`) || strings.Contains(panel, "<script>") {
		t.Fatalf("panel caption did not escape the title or preserve the exact destination: %s", panel)
	}
	html := BuildWith(tweet, Options{IncludeMedia: false})
	if strings.Contains(html, "<script>") {
		t.Fatalf("unescaped text: %s", html)
	}
	for _, want := range []string{linked, `evil&lt;script&gt;`, `a &amp; b &lt;c&gt;`} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
}

// The thumbnail uses media slot len(Media): a filter that rejects it degrades
// to the text panel instead of dropping the whole card.
func TestRichLinkCardThumbnailHonorsAllowMedia(t *testing.T) {
	owner := linkCardTweet()
	owner.ID = "22"
	owner.Media = photoMedia(2)
	root := &model.Tweet{ID: "11", Text: "root", Quote: owner}
	for _, allowPanel := range []bool{false, true} {
		html := BuildWith(root, Options{
			VideoBase: "https://x.test", IncludeMedia: true,
			AllowMedia: func(id string, index int) bool {
				return id == owner.ID && (index == 1 || (allowPanel && index == len(owner.Media)))
			},
		})
		if strings.Contains(html, "p0.jpg") || !strings.Contains(html, "p1.jpg") {
			t.Fatalf("panel filtering affected native photos: %s", html)
		}
		if hasPanel := strings.Contains(html, "?panel=link&amp;root=11"); hasPanel != allowPanel {
			t.Fatalf("panel did not use slot len(owner.Media) on the owner: %s", html)
		}
		if !allowPanel && !strings.Contains(html, "<p><i>note.com</i></p>") {
			t.Fatalf("filtered panel lost its text fallback: %s", html)
		}
	}
}

func TestRichLinkCardFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*model.Tweet, *Options)
	}{
		{"no thumbnail", func(t *model.Tweet, _ *Options) { t.Quote.LinkCard.Image = "" }},
		{"invalid thumbnail", func(t *model.Tweet, _ *Options) { t.Quote.LinkCard.Image = "data:image/png;base64,abc" }},
		{"hostless thumbnail", func(t *model.Tweet, _ *Options) { t.Quote.LinkCard.Image = "https://:80" }},
		{"no owner ID", func(t *model.Tweet, _ *Options) { t.Quote.ID = "" }},
		{"invalid owner ID", func(t *model.Tweet, _ *Options) { t.Quote.ID = "22?panel=link" }},
		{"invalid root ID", func(t *model.Tweet, _ *Options) { t.ID = "invalid" }},
		{"no base", func(_ *model.Tweet, o *Options) { o.VideoBase = "" }},
		{"invalid base", func(_ *model.Tweet, o *Options) { o.VideoBase = "//x.test" }},
		{"media off", func(_ *model.Tweet, o *Options) { o.IncludeMedia = false }},
		{"safe", func(_ *model.Tweet, o *Options) { o.Safe = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := linkCardTweet()
			owner.ID = "22"
			root := &model.Tweet{ID: "11", Text: "root", Quote: owner}
			options := Options{VideoBase: "https://x.test", IncludeMedia: true}
			tc.change(root, &options)
			html := BuildWith(root, options)
			if strings.Contains(html, "<img ") || strings.Contains(html, "<figcaption>") {
				t.Fatalf("unavailable panel still rendered: %s", html)
			}
			for _, want := range []string{
				`<p><i>note.com</i></p>`,
				`<p><b><a href="` + linkCardHref + `">外链卡标题</a></b></p>`,
				`こちらは記事の要約です。`,
			} {
				if !strings.Contains(html, want) {
					t.Fatalf("missing fallback %q: %s", want, html)
				}
			}
			if strings.Contains(html, owner.LinkCard.Description) {
				t.Fatalf("text preview did not cap the description: %s", html)
			}
		})
	}

	tweet := linkCardTweet()
	tweet.LinkCard.Title, tweet.LinkCard.Domain, tweet.LinkCard.Image = "", "", ""
	options := Options{VideoBase: "https://x.test", IncludeMedia: true}
	html := BuildWith(tweet, options)
	if !strings.Contains(html, `<a href="`+linkCardHref+`">note.com</a>`) {
		t.Fatalf("untitled text preview did not link the domain: %s", html)
	}

	tweet = linkCardTweet()
	tweet.LinkCard.URL = `javascript:alert("unsafe")`
	html = BuildWith(tweet, options)
	if strings.Contains(html, "javascript:") || strings.Contains(html, "<img ") ||
		!strings.Contains(html, `<p><i>note.com</i></p><p><b>外链卡标题</b></p>`) ||
		!strings.Contains(html, "こちらは記事の要約です。") {
		t.Fatalf("invalid destination did not degrade to readable unlinked text: %s", html)
	}
}

// A17 (user decision): the translation comes first, the original follows its
// bold 原文 label. The old 原文： text label is gone.
func TestRichTranslationOrder(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "ORIGINAL", Translation: "TRANSLATED",
		Author: model.Author{Name: "A", ScreenName: "a"},
	}
	html := BuildWith(tweet, Options{})
	labelAt := strings.Index(html, "<p><b>译文</b></p>")
	translatedAt := strings.Index(html, "TRANSLATED")
	originalLabelAt := strings.Index(html, "<p><b>原文</b></p>")
	originalAt := strings.Index(html, "ORIGINAL")
	if labelAt < 0 || translatedAt < 0 || originalLabelAt < 0 || originalAt < 0 ||
		!(labelAt < translatedAt && translatedAt < originalLabelAt && originalLabelAt < originalAt) {
		t.Fatalf("translation order wrong: label=%d translated=%d originalLabel=%d original=%d",
			labelAt, translatedAt, originalLabelAt, originalAt)
	}
	if strings.Contains(html, "原文：") {
		t.Fatalf("old label survived: %s", html)
	}
	if !strings.Contains(html, "TRANSLATED</p><p>&nbsp;</p><p><b>原文</b></p><p>ORIGINAL") {
		t.Fatalf("translation is not separated from the original: %s", html)
	}
	tweet.Translation = ""
	if html := BuildWith(tweet, Options{}); strings.Contains(html, "译文") || strings.Contains(html, "原文") || strings.Count(html, "<p>&nbsp;</p>") != 1 {
		t.Fatalf("untranslated post grew a label or blank paragraph: %s", html)
	}
}

// A19 (user decision): a normal post and its folded context show in full. The
// rune cap is only a safety limit, not a display budget; a body past 20000
// runes is cut with a notice.
func TestRichLongTextBudget(t *testing.T) {
	main := &model.Tweet{
		ID: "1", Text: strings.Repeat("字", 2000),
		Author: model.Author{Name: "A", ScreenName: "a"},
		Parent: &model.Tweet{ID: "2", Text: strings.Repeat("文", 700), Author: model.Author{Name: "P", ScreenName: "p"}},
	}
	html := BuildWith(main, Options{})
	if !strings.Contains(html, strings.Repeat("字", 2000)) {
		t.Fatalf("main body is not shown in full")
	}
	if !strings.Contains(html, strings.Repeat("文", 700)) {
		t.Fatalf("parent body is not shown in full")
	}
	for _, notice := range []string{"正文共", "此处显示前"} {
		if strings.Contains(html, notice) {
			t.Fatalf("normal post grew a truncation notice %q: %s", notice, html)
		}
	}
	if len(html) > 32*1024 {
		t.Fatalf("message over budget: %d bytes", len(html))
	}

	// 20000 CJK runes already pass Telegram's byte ceiling, so BuildWith would
	// drop the body instead of printing the notice; the boundary itself is
	// asserted on the writer that owns it.
	var oversize strings.Builder
	writeBodyText(&oversize, strings.Repeat("字", 20001), bodyTextRunes)
	html = oversize.String()
	if !strings.Contains(html, "正文共 20001 字，此处显示前 20000 字") {
		t.Fatalf("oversize truncation notice missing")
	}
	if !strings.Contains(html, strings.Repeat("字", 20000)) {
		t.Fatalf("oversize body not cut at 20000 runes")
	}
	if strings.Contains(html, strings.Repeat("字", 20001)) {
		t.Fatalf("oversize body kept more than 20000 runes")
	}
}

// The body no longer repeats a link-card destination: the panel is the only
// place the domain appears, matching the export card's URL deletion.
func TestRichBodyURLsDeleted(t *testing.T) {
	tweet := linkCardTweet()
	tweet.Translation = "翻訳 https://note.com/hibiki/n/nfa0a46d09e0b?utm_source=x です"
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	panelAt := strings.Index(html, "<figure>")
	if panelAt < 0 {
		t.Fatalf("panel missing: %s", html)
	}
	body := html[strings.Index(html, "</summary>")+len("</summary>") : panelAt]
	for _, unwanted := range []string{"note.com", "http", "utm_source"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("body before the panel still holds %q: %s", unwanted, html)
		}
	}
	if !strings.Contains(html, "<p>翻訳 です</p>") {
		t.Fatalf("translation URL only partially removed: %s", html)
	}
}

func photoMedia(count int) []model.Media {
	items := make([]model.Media, 0, count)
	for index := range count {
		items = append(items, model.Media{Type: "photo", URL: "https://pbs.twimg.com/p" + strconv.Itoa(index) + ".jpg"})
	}
	return items
}

// A18: one image is a figure; adjacent photos share one slideshow, never a
// collage, up to the message-wide media budget.
func TestRichMediaTiers(t *testing.T) {
	cases := []struct {
		name   string
		count  int
		notice string
	}{
		{"single", 1, ""},
		{"two", 2, ""},
		{"four", 4, ""},
		{"five", 5, ""},
		{"nine", 9, ""},
		{"ten", 10, ""},
		{"fourteen", 14, ""},
		{"fifty", 50, ""},
		{"fifty-one", 51, "另有 1 张媒体见网页"},
	}
	for _, test := range cases {
		tweet := &model.Tweet{
			ID: "1", Text: "media", Author: model.Author{Name: "A", ScreenName: "a"},
			Media: photoMedia(test.count),
		}
		html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
		if strings.Contains(html, "<tg-collage>") {
			t.Fatalf("%s: collage must be gone: %s", test.name, html)
		}
		if test.count == 1 {
			if !strings.Contains(html, "<figure>") {
				t.Fatalf("%s: single photo must stay a figure: %s", test.name, html)
			}
			continue
		}
		wantImages := min(test.count, maxRichMedia)
		if test.notice != "" && !strings.Contains(html, test.notice) {
			t.Fatalf("%s: missing notice %q in %s", test.name, test.notice, html)
		}
		if test.count <= maxRichMedia && strings.Contains(html, "见网页") {
			t.Fatalf("%s: photo lost inside budget: %s", test.name, html)
		}
		if strings.Contains(html, "<figure>") {
			t.Fatalf("%s: grouped photos must not stay in figures: %s", test.name, html)
		}
		if got := strings.Count(html, "<tg-slideshow>"); got != 1 {
			t.Fatalf("%s: %d slideshows, want 1: %s", test.name, got, html)
		}
		if got := strings.Count(html, "<img "); got != wantImages {
			t.Fatalf("%s: %d images, want %d: %s", test.name, got, wantImages, html)
		}
	}
}

// CAMNTTD9: a post with fourteen original photos must keep all fourteen in
// order in one slideshow, with no artificial cap or "see webpage" fallback.
func TestRichFourteenOriginalPhotosStayInMessage(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "14 photos", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: photoMedia(14),
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if got := strings.Count(html, "<img "); got != 14 {
		t.Fatalf("got %d images, want all 14: %s", got, html)
	}
	if got := strings.Count(html, "<tg-slideshow>"); got != 1 {
		t.Fatalf("got %d slideshows, want 1: %s", got, html)
	}
	if strings.Contains(html, "见网页") || strings.Contains(html, "page=") || strings.Contains(html, "<figure>") {
		t.Fatalf("fourteen-photo post fell back or lost media: %s", html)
	}
	for start := 0; start < 14; {
		blockStart := strings.Index(html[start:], "<tg-slideshow>")
		if blockStart < 0 {
			t.Fatalf("missing slideshow after offset %d: %s", start, html)
		}
		blockStart += start
		blockEnd := strings.Index(html[blockStart:], "</tg-slideshow>")
		if blockEnd < 0 {
			t.Fatalf("unterminated slideshow: %s", html)
		}
		block := html[blockStart : blockStart+blockEnd]
		if n := strings.Count(block, "<img "); n != 14 {
			t.Fatalf("slideshow has %d images, want 14: %s", n, block)
		}
		start = blockStart + blockEnd + len("</tg-slideshow>")
	}
	remaining := html
	for index := range 14 {
		_, after, found := strings.Cut(remaining, "p"+strconv.Itoa(index)+".jpg")
		if !found {
			t.Fatalf("photo %d missing or out of order: %s", index, html)
		}
		remaining = after
	}
	// The safe tier keeps all fourteen as plain images without slideshow tags.
	safe := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true, Safe: true})
	if got := strings.Count(safe, "<img "); got != 14 || strings.Contains(safe, "<tg-slideshow>") || strings.Contains(safe, "见网页") {
		t.Fatalf("safe tier lost photos: %s", safe)
	}
}

// A video between photos must not move to the end of the post.
func TestRichMixedMediaGroupsPhotos(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "mixed", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{
			{Type: "photo", URL: "https://pbs.twimg.com/a.jpg"},
			{Type: "photo", URL: "https://pbs.twimg.com/b.jpg"},
			{Type: "video", VideoURL: "https://video.twimg.com/a.mp4", Duration: 83},
			{Type: "photo", URL: "https://pbs.twimg.com/c.jpg"},
		},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if got := strings.Count(html, "<tg-slideshow>"); got != 1 {
		t.Fatalf("mixed photos need exactly one slideshow, got %d: %s", got, html)
	}
	if got := strings.Count(html, "<img "); got != 3 {
		t.Fatalf("mixed photos kept %d images, want 3: %s", got, html)
	}
	for _, safe := range []bool{false, true} {
		body := html
		if safe {
			body = BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true, Safe: true})
		}
		remaining := body
		for _, name := range []string{"a.jpg", "b.jpg", "a.mp4", "c.jpg"} {
			var found bool
			_, remaining, found = strings.Cut(remaining, name)
			if !found {
				t.Fatalf("missing or out-of-order %s: %s", name, body)
			}
		}
	}
	if !strings.Contains(html, `<p><i>视频 · 1:23</i></p><figure><video`) {
		t.Fatalf("video label missing: %s", html)
	}
	// A video before the photos stays before the slideshow.
	tweet.Media = []model.Media{
		{Type: "video", VideoURL: "https://video.twimg.com/b.mp4"},
		{Type: "photo", URL: "https://pbs.twimg.com/d.jpg"},
		{Type: "photo", URL: "https://pbs.twimg.com/e.jpg"},
	}
	html = BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if videoAt, slideshowAt := strings.Index(html, "<video"), strings.Index(html, "<tg-slideshow>"); slideshowAt < 0 || videoAt < 0 || videoAt > slideshowAt {
		t.Fatalf("video that came first must stay first: %s", html)
	}
	// The safe tier has no slideshow element and falls back to plain images.
	safe := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true, Safe: true})
	if strings.Contains(safe, "<tg-slideshow>") || strings.Contains(safe, "page=") {
		t.Fatalf("safe tier kept a slideshow or page URL: %s", safe)
	}
	if got := strings.Count(safe, "<img "); got != 2 {
		t.Fatalf("safe tier kept %d images, want 2: %s", got, safe)
	}
}

// KTH3NBP2: nine 2048px-high originals previously produced eighteen slices.
func TestRichTallPhotosKeepOriginals(t *testing.T) {
	for _, count := range []int{1, 7, 9} {
		media := tallPhotoMedia(count)
		for i := range media {
			media[i].URL += "?format=jpg&name=orig"
			media[i].Thumb = "https://pbs.twimg.com/preview.jpg"
			media[i].Alt = "长截图"
		}
		tweet := &model.Tweet{ID: "1", Text: "tall", Media: media}
		for _, safe := range []bool{false, true} {
			opts := Options{CardURL: "https://x.test/card", VideoBase: "https://x.test", IncludeMedia: true, Safe: safe}
			doc := BuildWith(tweet, opts)
			_, fold, _ := strings.Cut(doc, "<details>")
			if strings.Count(fold, "<img ") != count || strings.Contains(fold, "page=") || strings.Contains(fold, "见网页") {
				t.Fatalf("want %d whole photos, safe=%v: %s", count, safe, doc)
			}
			groups := 0
			if !safe && count > 1 {
				groups = 1
			}
			if strings.Count(fold, "<tg-slideshow>") != groups || (count == 1 && !strings.Contains(fold, "长截图")) {
				t.Fatalf("unexpected album or missing caption: %s", fold)
			}
			remaining := fold
			for _, photo := range media {
				want := `<img src="https://x.test/api/img/media.jpg?u=` + url.QueryEscape(photo.URL) + `"/>`
				var found bool
				_, remaining, found = strings.Cut(remaining, want)
				if !found {
					t.Fatalf("missing or out-of-order original %s: %s", want, fold)
				}
			}
		}
	}
}

// Sensitive media is announced and masked on the element itself.
func TestRichSensitiveSpoiler(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "sensitive", Author: model.Author{Name: "A", ScreenName: "a"},
		PossiblySensitive: true,
		Media: []model.Media{
			{Type: "photo", URL: "https://pbs.twimg.com/a.jpg"},
			{Type: "video", VideoURL: "https://video.twimg.com/a.mp4"},
		},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, "<p><b>敏感内容</b></p>") {
		t.Fatalf("sensitive label missing: %s", html)
	}
	if !strings.Contains(html, ` tg-spoiler/>`) {
		t.Fatalf("image spoiler missing: %s", html)
	}
	if !strings.Contains(html, ` tg-spoiler></video>`) {
		t.Fatalf("video spoiler missing: %s", html)
	}
}

// GIFs are labelled as GIFs even though they play through a video element.
func TestRichGIF(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "gif", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{{Type: "gif", VideoURL: "https://video.twimg.com/a.mp4"}},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, `<p><i>GIF</i></p><figure><video`) {
		t.Fatalf("gif label missing: %s", html)
	}
}

// KD7VAXHS: four adjacent GIFs share one swipeable slideshow, keep one GIF
// label, stay playable, and keep their source order and rendition choice.
func TestRichGIFSlideshow(t *testing.T) {
	gif := func(name string) model.Media {
		return model.Media{
			Type: "gif", URL: "https://video.twimg.com/" + name + ".mp4",
			VideoURL: "https://video.twimg.com/" + name + ".mp4",
			Thumb:    "https://pbs.twimg.com/" + name + ".jpg",
			Qualities: []model.Quality{
				{URL: "https://video.twimg.com/" + name + "-720.mp4", Width: 1280, Height: 720, Bitrate: 2176000},
				{URL: "https://video.twimg.com/" + name + "-480.mp4", Width: 854, Height: 480, Bitrate: 832000},
			},
		}
	}
	tweet := &model.Tweet{
		ID: "2134124679422193754", Text: "four gifs", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{gif("clip0"), gif("clip1"), gif("clip2"), gif("clip3")},
	}
	direct := BuildWith(tweet, Options{
		VideoBase: "https://x.test", IncludeMedia: true, DirectVideo: true, VideoMaxHeight: 480,
	})
	if got := strings.Count(direct, "<tg-slideshow>"); got != 1 {
		t.Fatalf("GIF slideshows = %d, want 1: %s", got, direct)
	}
	if got := strings.Count(direct, `</tg-slideshow>`); got != 1 {
		t.Fatalf("closing GIF slideshow = %d, want 1: %s", got, direct)
	}
	if got := strings.Count(direct, `<p><i>GIF</i></p>`); got != 1 {
		t.Fatalf("GIF label count = %d, want 1: %s", got, direct)
	}
	if got := strings.Count(direct, "<video src="); got != 4 {
		t.Fatalf("GIF video count = %d, want 4: %s", got, direct)
	}
	if strings.Contains(direct, "<figure>") || strings.Contains(direct, "autoplay") ||
		strings.Contains(direct, "loop") || strings.Contains(direct, "muted") {
		t.Fatalf("GIF slideshow used an unexpected wrapper or attribute: %s", direct)
	}
	remaining := direct
	for index := range 4 {
		want := "https://video.twimg.com/clip" + strconv.Itoa(index) + "-480.mp4"
		_, after, ok := strings.Cut(remaining, want)
		if !ok {
			t.Fatalf("GIF %d missing or out of order: %s", index, direct)
		}
		remaining = after
	}
	if strings.Contains(direct, "720.mp4") || strings.Contains(direct, "/api/video") {
		t.Fatalf("direct 480p GIF slideshow kept another rendition: %s", direct)
	}
	if _, media, _ := htmlStats(direct); media != 4 {
		t.Fatalf("slideshow media count = %d, want 4: %s", media, direct)
	}

	proxy := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	remaining = proxy
	for index := range 4 {
		source := "https://video.twimg.com/clip" + strconv.Itoa(index) + "-720.mp4"
		want := `<video src="https://x.test/api/video/mp4?u=` + url.QueryEscape(source) + `"></video>`
		_, after, ok := strings.Cut(remaining, want)
		if !ok {
			t.Fatalf("GIF %d proxy URL missing or out of order: %s", index, proxy)
		}
		remaining = after
	}
}

// Mixed media keeps its exact order: photos group together, consecutive GIFs
// form one slideshow, ordinary videos stay independent, and Safe never emits a
// slideshow while keeping every media element.
func TestRichMixedGIFSlideshowOrderAndSafe(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "mixed", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{
			{Type: "photo", URL: "https://pbs.twimg.com/a.jpg"},
			{Type: "photo", URL: "https://pbs.twimg.com/b.jpg"},
			{Type: "video", VideoURL: "https://video.twimg.com/v.mp4"},
			{Type: "gif", VideoURL: "https://video.twimg.com/g1.mp4"},
			{Type: "gif", VideoURL: "https://video.twimg.com/g2.mp4"},
			{Type: "photo", URL: "https://pbs.twimg.com/c.jpg"},
			{Type: "gif", VideoURL: "https://video.twimg.com/g3.mp4"},
		},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if got := strings.Count(html, "<tg-slideshow>"); got != 2 {
		t.Fatalf("slideshows = %d, want 2 (photo run + GIF run): %s", got, html)
	}
	if got := strings.Count(html, "<figure><video"); got != 2 {
		t.Fatalf("independent video figures = %d, want 2: %s", got, html)
	}
	if got := strings.Count(html, "<figure><img"); got != 1 {
		t.Fatalf("independent photo figures = %d, want 1: %s", got, html)
	}
	if _, media, _ := htmlStats(html); media != 7 {
		t.Fatalf("media count = %d, want 7: %s", media, html)
	}
	firstStart := strings.Index(html, "<tg-slideshow>")
	firstEnd := strings.Index(html[firstStart:], "</tg-slideshow>")
	if firstStart < 0 || firstEnd < 0 {
		t.Fatalf("missing photo slideshow: %s", html)
	}
	firstBlock := html[firstStart : firstStart+firstEnd]
	if !strings.Contains(firstBlock, "a.jpg") || !strings.Contains(firstBlock, "b.jpg") ||
		strings.Contains(firstBlock, "<video") {
		t.Fatalf("photo slideshow mixed in other media: %s", firstBlock)
	}
	secondStart := strings.Index(html[firstStart+firstEnd:], "<tg-slideshow>")
	if secondStart < 0 {
		t.Fatalf("missing GIF slideshow: %s", html)
	}
	secondStart += firstStart + firstEnd
	secondEnd := strings.Index(html[secondStart:], "</tg-slideshow>")
	if secondEnd < 0 {
		t.Fatalf("unterminated GIF slideshow: %s", html)
	}
	secondBlock := html[secondStart : secondStart+secondEnd]
	if strings.Count(secondBlock, "<video src=") != 2 ||
		!strings.Contains(secondBlock, "g1.mp4") || !strings.Contains(secondBlock, "g2.mp4") ||
		strings.Contains(secondBlock, "g3.mp4") || strings.Contains(secondBlock, "<img") {
		t.Fatalf("GIF slideshow content wrong: %s", secondBlock)
	}
	remaining := html
	for _, name := range []string{"a.jpg", "b.jpg", "v.mp4", "g1.mp4", "g2.mp4", "c.jpg", "g3.mp4"} {
		_, after, ok := strings.Cut(remaining, name)
		if !ok {
			t.Fatalf("media %s missing or out of order: %s", name, html)
		}
		remaining = after
	}

	safe := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true, Safe: true})
	if strings.Contains(safe, "<tg-slideshow>") {
		t.Fatalf("safe tier kept a slideshow: %s", safe)
	}
	if got := strings.Count(safe, "<video src="); got != 4 {
		t.Fatalf("safe tier video count = %d, want 4: %s", got, safe)
	}
	if got := strings.Count(safe, "<img "); got != 3 {
		t.Fatalf("safe tier image count = %d, want 3: %s", got, safe)
	}
	remaining = safe
	for _, name := range []string{"a.jpg", "b.jpg", "v.mp4", "g1.mp4", "g2.mp4", "c.jpg", "g3.mp4"} {
		_, after, ok := strings.Cut(remaining, name)
		if !ok {
			t.Fatalf("safe tier media %s missing or out of order: %s", name, safe)
		}
		remaining = after
	}
}

// Sensitive GIFs keep the spoiler attribute on every slide.
func TestRichSensitiveGIFSlideshowSpoiler(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "sensitive", Author: model.Author{Name: "A", ScreenName: "a"},
		PossiblySensitive: true,
		Media: []model.Media{
			{Type: "gif", VideoURL: "https://video.twimg.com/a.mp4"},
			{Type: "gif", VideoURL: "https://video.twimg.com/b.mp4"},
		},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, `<p><b>敏感内容</b></p>`) ||
		strings.Count(html, "<tg-slideshow>") != 1 ||
		strings.Count(html, ` tg-spoiler></video>`) != 2 ||
		strings.Contains(html, "<video src=\"https://x.test/api/video/mp4?u=https%3A%2F%2Fvideo.twimg.com%2Fa.mp4\"></video>") {
		t.Fatalf("sensitive GIF slideshow spoiler missing: %s", html)
	}
}

// VideoAsCover turns a GIF run into static cover images in the same slideshow;
// a lone remaining cover falls back to a figure and missing covers are skipped
// without producing an empty slideshow.
func TestRichGIFSlideshowVideoAsCover(t *testing.T) {
	gif := func(name, thumb string) model.Media {
		return model.Media{
			Type: "gif", VideoURL: "https://video.twimg.com/" + name + ".mp4", Thumb: thumb,
		}
	}
	tweet := &model.Tweet{
		ID: "1", Text: "covers", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{
			gif("a", "https://pbs.twimg.com/a.jpg"),
			gif("b", "https://pbs.twimg.com/b.jpg"),
		},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true, VideoAsCover: true})
	if strings.Contains(html, "<video") {
		t.Fatalf("video-cover GIF slideshow kept a video: %s", html)
	}
	if strings.Count(html, "<tg-slideshow>") != 1 || strings.Count(html, `<p><i>GIF</i></p>`) != 1 ||
		strings.Count(html, "<img ") != 2 {
		t.Fatalf("video-cover GIF slideshow shape wrong: %s", html)
	}
	remaining := html
	for _, name := range []string{"a.jpg", "b.jpg"} {
		want := "https://x.test/api/img/media.jpg?u=" + url.QueryEscape("https://pbs.twimg.com/"+name)
		_, after, ok := strings.Cut(remaining, want)
		if !ok {
			t.Fatalf("cover %s missing or out of order: %s", name, html)
		}
		remaining = after
	}

	single := &model.Tweet{
		ID: "1", Text: "one", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{gif("only", "https://pbs.twimg.com/only.jpg")},
	}
	singleHTML := BuildWith(single, Options{VideoBase: "https://x.test", IncludeMedia: true, VideoAsCover: true})
	wantSingle := `<p><i>GIF</i></p><figure><img src="https://x.test/api/img/media.jpg?u=` +
		url.QueryEscape("https://pbs.twimg.com/only.jpg") + `"/></figure>`
	if !strings.Contains(singleHTML, wantSingle) || strings.Contains(singleHTML, "<tg-slideshow>") {
		t.Fatalf("single GIF cover fallback changed: %s", singleHTML)
	}

	mixed := &model.Tweet{
		ID: "1", Text: "partial covers", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{
			gif("keep", "https://pbs.twimg.com/keep.jpg"),
			gif("drop", ""),
		},
	}
	mixedHTML := BuildWith(mixed, Options{VideoBase: "https://x.test", IncludeMedia: true, VideoAsCover: true})
	if strings.Contains(mixedHTML, "<tg-slideshow>") || strings.Contains(mixedHTML, "<video") ||
		strings.Count(mixedHTML, "<figure><img") != 1 ||
		!strings.Contains(mixedHTML, url.QueryEscape("https://pbs.twimg.com/keep.jpg")) {
		t.Fatalf("partial GIF covers produced the wrong fallback: %s", mixedHTML)
	}
	allMissing := &model.Tweet{
		ID: "2", Text: "no covers", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{gif("a", ""), gif("b", "")},
	}
	missingHTML := BuildWith(allMissing, Options{VideoBase: "https://x.test", IncludeMedia: true, VideoAsCover: true})
	if strings.Contains(missingHTML, "<tg-slideshow>") || strings.Contains(missingHTML, "<video") ||
		strings.Contains(missingHTML, "<img ") || strings.Contains(missingHTML, "<p><i>GIF</i></p>") {
		t.Fatalf("coverless GIF run left an empty slideshow or label: %s", missingHTML)
	}
}

// A native X video or GIF must be a playable <video> when media is enabled;
// the thumbnail is a poster, never the whole rendering.
func TestRichNativeVideoEmbedded(t *testing.T) {
	for _, kind := range []string{"video", "gif"} {
		tweet := &model.Tweet{
			ID: "1", Text: kind, Author: model.Author{Name: "A", ScreenName: "a"},
			Media: []model.Media{{
				Type: kind, URL: "https://video.twimg.com/a.mp4",
				VideoURL: "https://video.twimg.com/a.mp4",
				Thumb:    "https://pbs.twimg.com/a.jpg", Duration: 83,
			}},
		}
		html := BuildWith(tweet, Options{VideoBase: "https://xpost.prod", IncludeMedia: true})
		if !strings.Contains(html, `<video src="https://xpost.prod/api/video/mp4?u=https%3A%2F%2Fvideo.twimg.com%2Fa.mp4"></video>`) {
			t.Fatalf("%s did not embed a playable video: %s", kind, html)
		}
		if strings.Contains(html, "/api/img") {
			t.Fatalf("%s rendered only a cover: %s", kind, html)
		}
	}
}

// Replies and quoted posts keep the same per-post photo allowance as the main
// post, while sharing the message-wide image budget.
func TestRichSubMediaLimit(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "main", Author: model.Author{Name: "A", ScreenName: "a"},
		Parent: &model.Tweet{
			ID: "2", Text: "parent", Author: model.Author{Name: "P", ScreenName: "p"},
			Media: photoMedia(6),
		},
		Quote: &model.Tweet{
			ID: "3", Text: "quote", Author: model.Author{Name: "Q", ScreenName: "q"},
			Media: photoMedia(6),
		},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if got := strings.Count(html, "<img "); got != 12 {
		t.Fatalf("reply and quote kept %d images, want all 12: %s", got, html)
	}
	if strings.Contains(html, "见网页") {
		t.Fatalf("sub-post media was hidden despite fitting in the message: %s", html)
	}
}

// Any dropped media (photo, video, or GIF) switches the card to the no-fold URL
// so its hint never points at media the fold does not show.
func TestRichPollEndsAtEscapesHTML(t *testing.T) {
	tweet := sampleTweet()
	tweet.Poll = &model.Poll{
		TotalVotes: 3, Status: "open", EndsAt: `tomorrow"><script>alert(1)</script>`,
		Options: []model.PollOption{{Label: "A", Votes: 3, Percentage: 100}},
	}
	html := BuildWith(tweet, Options{CardURL: "https://xpost.test/api/card/123"})
	if strings.Contains(html, `<script>alert(1)`) {
		t.Fatalf("poll endsAt was not escaped: %s", html)
	}
	if !strings.Contains(html, `tomorrow&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;`) &&
		!strings.Contains(html, `tomorrow&#34;&gt;&lt;script&gt;`) {
		t.Fatalf("escaped poll endsAt missing: %s", html)
	}
}

func TestRichUsesNoFoldCardWhenDroppingAnyMedia(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "mixed", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{
			{Type: "photo", URL: "https://pbs.twimg.com/a.jpg"},
			{Type: "gif", VideoURL: "https://video.twimg.com/a.mp4"},
			{Type: "video", VideoURL: "https://video.twimg.com/b.mp4"},
		},
	}
	album := "https://x.test/api/card/1?telegram=album"
	noFold := album + "&noFold=1"
	base := Options{
		CardURL: album, NoFoldCardURL: noFold,
		VideoBase: "https://x.test", IncludeMedia: true,
	}
	html := BuildWith(tweet, base)
	if !strings.Contains(html, `src="`+album+`"`) || strings.Contains(html, "noFold=1") {
		t.Fatalf("complete fold must keep the album card: %s", html)
	}
	filtered := base
	filtered.AllowMedia = func(_ string, index int) bool { return index == 0 }
	html = BuildWith(tweet, filtered)
	if !strings.Contains(html, "noFold=1") || strings.Contains(html, "<video") {
		t.Fatalf("dropped GIF/video did not switch to the no-fold card: %s", html)
	}
	if !strings.Contains(html, "a.jpg") {
		t.Fatalf("kept photo missing from the filtered fold: %s", html)
	}
	missing := &model.Tweet{
		ID: "1", Text: "missing", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{{Type: "gif"}},
	}
	html = BuildWith(missing, base)
	if !strings.Contains(html, "noFold=1") || strings.Contains(html, "<video") {
		t.Fatalf("source-less GIF did not switch to the no-fold card: %s", html)
	}
	noMedia := base
	noMedia.IncludeMedia = false
	html = BuildWith(tweet, noMedia)
	if !strings.Contains(html, "noFold=1") || strings.Contains(html, "<video") {
		t.Fatalf("IncludeMedia=false behavior changed: %s", html)
	}
}

func TestRichUsesNoFoldCardWhenDroppingPhotos(t *testing.T) {
	tweet := &model.Tweet{ID: "1", Text: "caption", Media: photoMedia(14)}
	options := Options{
		CardURL: "https://x.test/api/card/1?telegram=album", NoFoldCardURL: "https://x.test/api/card/1?telegram=album&noFold=1",
		VideoBase: "https://x.test", IncludeMedia: true,
	}
	if html := BuildWith(tweet, options); strings.Count(html, `<img `) != 15 || strings.Contains(html, "noFold=1") {
		t.Fatalf("complete fourteen-photo fold lost its fold card or photos: %s", html)
	}
	// Long source URLs exhaust the byte budget without exhausting the 50
	// media slots. The automatic downgrade must use the no-fold card too.
	for i := range tweet.Media {
		tweet.Media[i].URL += "?name=orig&data=" + strings.Repeat("a", 2400)
	}
	if html := BuildWith(tweet, options); !strings.Contains(html, "noFold=1") || strings.Count(html, `<img `) != 1 {
		t.Fatalf("budget downgrade advertised a missing photo fold: %s", html)
	}
}

// The card and all original photos share a single media budget.
func TestRichThreadMediaBudget(t *testing.T) {
	main := &model.Tweet{ID: "1", Text: "main", Author: model.Author{Name: "A", ScreenName: "a"}, Media: tallPhotoMedia(9)}
	parent := main
	quote := main
	for id := 2; id <= 4; id++ {
		nextParent := &model.Tweet{ID: strconv.Itoa(id), Text: "parent", Author: model.Author{Name: "P", ScreenName: "p"}, Media: tallPhotoMedia(9)}
		parent.Parent = nextParent
		parent = nextParent
		nextQuote := &model.Tweet{ID: strconv.Itoa(id + 3), Text: "quote", Author: model.Author{Name: "Q", ScreenName: "q"}, Media: tallPhotoMedia(9)}
		quote.Quote = nextQuote
		quote = nextQuote
	}
	html := BuildWith(main, Options{
		CardURL: "https://x.test/card", NoFoldCardURL: "https://x.test/card?noFold=1",
		VideoBase: "https://x.test", IncludeMedia: true,
	})
	_, media, _ := htmlStats(html)
	if media != maxRichMedia || strings.Contains(html, "page=") {
		t.Fatalf("thread kept %d media, want %d unsliced items: %s", media, maxRichMedia, html)
	}
	if !strings.Contains(html, "noFold=1") || !strings.Contains(html, "另有 5 张媒体见网页") || !strings.Contains(html, "另有 9 张媒体见网页") {
		t.Fatalf("over-budget media was not counted: %s", html)
	}
}

func tallPhotoMedia(count int) []model.Media {
	items := photoMedia(count)
	for index := range items {
		items[index].Width, items[index].Height = 928, 2048
	}
	return items
}

// One image carries its alt text as the caption, capped at 100 runes.
func TestRichSinglePhotoCaption(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "photo", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{{Type: "photo", URL: "https://pbs.twimg.com/a.jpg", Alt: "  a   b "}},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, `<figcaption>a b</figcaption>`) {
		t.Fatalf("alt caption missing: %s", html)
	}
	tweet.Media[0].Alt = strings.Repeat("字", 120)
	html = BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, `<figcaption>`+strings.Repeat("字", 100)+`</figcaption>`) {
		t.Fatalf("alt caption not capped: %s", html)
	}
}

// fixtureNoteCard is the F1 shape: a note.com summary card whose URL the body
// and the translation both repeat.
func fixtureNoteCard() *model.Tweet {
	return &model.Tweet{
		ID: "1000000000000000001", URL: "https://x.com/xHibiking/status/1000000000000000001",
		Text:        "LLMを利用したクリプトbotに関する考察・注意点｜あいかわ　ひびき @xHibiking https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw \n\n二日酔いでぶっ倒れてましたが、アドカレの記事投稿しました",
		Translation: "刚睡醒时脑子还是晕晕乎乎的，不过还是发了 AdKare 的文章。 https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw",
		Author:      model.Author{Name: "あいかわ　ひびき", ScreenName: "xHibiking"},
		LinkCard: &model.LinkCard{
			URL:         "https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw",
			Title:       "LLMを利用したクリプトbotに関する考察・注意点",
			Description: "こちらは botter／AI投資 Advent Calendar 2026 6日目の記事です。",
			Domain:      "note.com",
			Image:       "https://pbs.twimg.com/card_img/1?format=jpg&name=800x419",
			Kind:        "summary_large_image",
		},
	}
}

// fixtureYouTubeQuote is the F2 shape: a quote whose YouTube card has no media
// element, only a player link card; the quote text repeats the video URL.
func fixtureYouTubeQuote() *model.Tweet {
	return &model.Tweet{
		ID: "1000000000000000002", URL: "https://x.com/zachdavis/status/1000000000000000002",
		Text:   "A lot of respect for Lauren and the ideas she's brought to the agentic engineering discussion.",
		Author: model.Author{Name: "zachdavis", ScreenName: "zachdavis"},
		Quote: &model.Tweet{
			ID: "2130043464859476063", URL: "https://x.com/poteto/status/2130043464859476063",
			Text: "a vague marketing term to sell you a product. it is far more useful to talk about actual concrete techniques. " +
				"https://www.youtube.com/watch?v=abc123DEF45&feature=youtu.be",
			Author: model.Author{Name: "poteto", ScreenName: "poteto"},
			LinkCard: &model.LinkCard{
				URL:         "https://www.youtube.com/watch?v=abc123DEF45&feature=youtu.be",
				Title:       "All Code Is Slop (Except Mine)",
				Description: "11,000 pull requests in one month, with a revert rate around 0.5%.",
				Domain:      "www.youtube.com",
				Image:       "https://pbs.twimg.com/card_img/2?format=jpg&name=800x419",
				Kind:        "player",
				Duration:    "47:12",
			},
		},
	}
}

// The source and translation must not repeat the panel's destination.
func TestRichLinkCardNoDuplicateDomain(t *testing.T) {
	html := BuildWith(fixtureNoteCard(), Options{VideoBase: "https://x.test", IncludeMedia: true})
	if strings.Count(html, "note.com") != 1 || !strings.Contains(html, `<figcaption><a href="https://note.com/`) {
		t.Fatalf("expected the destination only in the clickable caption: %s", html)
	}
}

// A26: a player card is the cover with the linked title as its caption; no
// description, no separate URL line, no embed, no play marker or 视频 label.
func TestRichPlayerCard(t *testing.T) {
	const title = "All Code Is Slop (Except Mine)"
	fullURL := `https://www.youtube.com/watch?v=abc123DEF45&amp;feature=youtu.be`
	linked := `<a href="` + fullURL + `">` + title + `</a>`
	caption := "<figcaption>" + linked + "</figcaption>"
	wantCover := `<figure><img src="https://x.test/api/img/media.jpg?u=https%3A%2F%2Fi.ytimg.com%2Fvi%2Fabc123DEF45%2Fmaxresdefault.jpg"/>`
	html := BuildWith(fixtureYouTubeQuote(), Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, wantCover) || !strings.Contains(html, caption+"</figure>") {
		t.Fatalf("player figure/linked caption missing: %s", html)
	}
	if strings.Contains(html, "hqdefault") || strings.Contains(html, "sddefault") {
		t.Fatalf("player cover is not 16:9 maxres: %s", html)
	}
	if strings.Contains(html, "card_img") {
		t.Fatalf("player cover still uses the pbs card image: %s", html)
	}
	if strings.Contains(html, "<figcaption><b>") {
		t.Fatalf("caption is bold: %s", html)
	}
	if strings.Contains(html, "▶") || strings.Contains(html, "视频") {
		t.Fatalf("player card carries a play label: %s", html)
	}
	if strings.Contains(html, "<video") {
		t.Fatalf("player card embedded a video: %s", html)
	}
	if strings.Contains(html, "11,000 pull requests") {
		t.Fatalf("player card printed the description: %s", html)
	}
	if strings.Contains(html, `">`+fullURL+`</a>`) {
		t.Fatalf("separate URL line kept: %s", html)
	}
	if strings.Count(html, title) != 1 {
		t.Fatalf("title must appear once: %s", html)
	}
	body := html[:strings.Index(html, "<figure>")]
	for _, paragraph := range paragraphTexts(body) {
		if strings.Contains(paragraph, "www.youtube.com") {
			t.Fatalf("bare domain paragraph in the fold: %q in %s", paragraph, html)
		}
	}
	// Production F2 labels the YouTube card summary_large_image; the host still
	// selects the video panel.
	tweet := fixtureYouTubeQuote()
	tweet.Quote.LinkCard.Kind = "summary_large_image"
	html = BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, caption) {
		t.Fatalf("summary_large_image YouTube card lost its linked caption: %s", html)
	}
	// Without YouTube's thumbnail the linked title is a plain paragraph.
	tweet = fixtureYouTubeQuote()
	tweet.Quote.LinkCard.URL = "https://vimeo.com/123456789"
	tweet.Quote.LinkCard.Kind = "player"
	tweet.Quote.LinkCard.Image = ""
	html = BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	vimeo := `<a href="https://vimeo.com/123456789">` + title + `</a>`
	if !strings.Contains(html, "<p>"+vimeo+"</p>") || strings.Count(html, title) != 1 {
		t.Fatalf("linked player title missing without a cover: %s", html)
	}
	// An empty title falls back to the domain, still linked.
	tweet = fixtureYouTubeQuote()
	tweet.Quote.LinkCard.Title = ""
	html = BuildWith(tweet, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if !strings.Contains(html, `<figcaption><a href="`+fullURL+`">www.youtube.com</a></figcaption>`) {
		t.Fatalf("empty title did not fall back to the domain: %s", html)
	}
}

// TestRichPollAndNote: the poll is a bold line plus a real list; the community
// note is an aside signed by cite.
func TestRichPollAndNote(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "vote", Author: model.Author{Name: "A", ScreenName: "a"},
		Poll: &model.Poll{
			TotalVotes: 12480, Status: "active",
			Options: []model.PollOption{
				{Label: "A", Votes: 8432, Percentage: 68},
				{Label: "B", Votes: 2500, Percentage: 20},
				{Label: "C", Votes: 1000, Percentage: 8},
				{Label: "D", Votes: 548, Percentage: 4},
			},
		},
		CommunityNote: &model.CommunityNote{Text: "社区笔记正文"},
	}
	html := BuildWith(tweet, Options{})
	for _, want := range []string{
		`<p><b>投票 · 共 12,480 票 · 进行中</b></p>`,
		`<li>A — 68% · 8,432 票</li>`,
		`<li>D — 4% · 548 票</li>`,
		`<aside><p>社区笔记正文</p><cite>社区笔记</cite></aside>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	if got := strings.Count(html, "<li>"); got != 4 {
		t.Fatalf("want 4 poll options, got %d: %s", got, html)
	}
	if strings.Index(html, "投票 ·") > strings.Index(html, "<aside>") {
		t.Fatalf("note must follow the poll: %s", html)
	}
	tweet.Poll.Status = "ended"
	if html := BuildWith(tweet, Options{}); !strings.Contains(html, "投票 · 共 12,480 票 · 已结束") {
		t.Fatalf("ended poll status wrong: %s", html)
	}
}

// TestRichUnavailable: an empty thread node says so, without an empty bold line
// or a dangling rule.
func TestRichUnavailable(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "main", Author: model.Author{Name: "A", ScreenName: "a"},
		Quote: &model.Tweet{ID: "2"},
	}
	html := BuildWith(tweet, Options{})
	if !strings.Contains(html, `<p><i>原帖不可用</i></p>`) {
		t.Fatalf("unavailable notice missing: %s", html)
	}
	if strings.Contains(html, "<p><b></b></p>") {
		t.Fatalf("empty bold line: %s", html)
	}
	if strings.Contains(html, "</summary><hr/>") || strings.Contains(html, "<hr/></details>") {
		t.Fatalf("dangling rule around the fold: %s", html)
	}
}

// paragraphTexts returns the body of every <p> element.
func paragraphTexts(html string) []string {
	var texts []string
	for rest := html; ; {
		start := strings.Index(rest, "<p>")
		if start < 0 {
			return texts
		}
		rest = rest[start+len("<p>"):]
		end := strings.Index(rest, "</p>")
		if end < 0 {
			return texts
		}
		texts = append(texts, rest[:end])
		rest = rest[end+len("</p>"):]
	}
}

// A13: every element the renderer emits belongs to Telegram's rich HTML set.
func TestRichOnlyAllowedTags(t *testing.T) {
	allowed := map[string]bool{
		"p": true, "br": true, "hr": true, "b": true, "strong": true, "i": true,
		"em": true, "u": true, "s": true, "code": true, "pre": true, "a": true,
		"mark": true, "figure": true, "figcaption": true, "cite": true, "aside": true,
		"blockquote": true, "h3": true, "h4": true, "ul": true, "ol": true,
		"li": true, "details": true, "summary": true, "img": true, "video": true,
		"tg-slideshow": true, "tg-spoiler": true,
		// footer is the pre-existing via line; shipped rich messages carry it.
		"footer": true,
	}
	tagPattern := regexp.MustCompile(`<(/?)([a-z0-9-]+)`)
	poll := &model.Tweet{
		ID: "9", Text: "poll", Author: model.Author{Name: "P", ScreenName: "p"},
		Poll:          &model.Poll{TotalVotes: 1, Options: []model.PollOption{{Label: "A", Votes: 1, Percentage: 100}}},
		CommunityNote: &model.CommunityNote{Text: "note"},
		Media:         photoMedia(5),
	}
	for name, tweet := range map[string]*model.Tweet{
		"note card": fixtureNoteCard(),
		"player":    fixtureYouTubeQuote(),
		"sample":    sampleTweet(),
		"poll":      poll,
	} {
		html := BuildWith(tweet, Options{
			CardURL: "https://x.test/card", VideoBase: "https://x.test", IncludeMedia: true, TraceID: "ABCD2345",
		})
		for _, match := range tagPattern.FindAllStringSubmatch(html, -1) {
			if !allowed[match[2]] {
				t.Fatalf("%s: tag %q is outside the rich whitelist: %s", name, match[2], html)
			}
		}
	}
}

// A14: no colour, font, inline style or span may appear.
func TestRichNoColor(t *testing.T) {
	for name, tweet := range map[string]*model.Tweet{
		"note card": fixtureNoteCard(),
		"player":    fixtureYouTubeQuote(),
		"sample":    sampleTweet(),
	} {
		html := BuildWith(tweet, Options{CardURL: "https://x.test/card", VideoBase: "https://x.test", IncludeMedia: true})
		for _, unwanted := range []string{"<font", " style=", " color=", "<span"} {
			if strings.Contains(html, unwanted) {
				t.Fatalf("%s: contains %q: %s", name, unwanted, html)
			}
		}
	}
}

// A19: the two acceptance fixtures stay inside the byte, block and media caps.
func TestRichByteBudget(t *testing.T) {
	for name, tweet := range map[string]*model.Tweet{
		"F1": fixtureNoteCard(),
		"F2": fixtureYouTubeQuote(),
	} {
		html := BuildWith(tweet, Options{CardURL: "https://x.test/card", VideoBase: "https://x.test", IncludeMedia: true, TraceID: "ABCD2345"})
		if len(html) > maxRichBytes {
			t.Fatalf("%s: %d bytes over the cap", name, len(html))
		}
		if runes := len([]rune(html)); runes > maxRichRunes {
			t.Fatalf("%s: %d runes over the cap", name, runes)
		}
		_, media, _ := htmlStats(html)
		if media > maxRichMedia {
			t.Fatalf("%s: %d media over the cap", name, media)
		}
	}
	maxed := &model.Tweet{
		ID: "1", Text: "max", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: photoMedia(12),
		Quote: &model.Tweet{ID: "2", Text: "q1", Author: model.Author{Name: "Q", ScreenName: "q"}, Media: photoMedia(2),
			Quote: &model.Tweet{ID: "3", Text: "q2", Author: model.Author{Name: "Q", ScreenName: "q"}, Media: photoMedia(2),
				Quote: &model.Tweet{ID: "4", Text: "q3", Author: model.Author{Name: "Q", ScreenName: "q"}, Media: photoMedia(2)}}},
		Parent: &model.Tweet{ID: "5", Text: "p1", Author: model.Author{Name: "P", ScreenName: "p"}, Media: photoMedia(2),
			Parent: &model.Tweet{ID: "6", Text: "p2", Author: model.Author{Name: "P", ScreenName: "p"}, Media: photoMedia(2),
				Parent: &model.Tweet{ID: "7", Text: "p3", Author: model.Author{Name: "P", ScreenName: "p"}, Media: photoMedia(2)}}},
	}
	html := BuildWith(maxed, Options{VideoBase: "https://x.test", IncludeMedia: true})
	if _, media, _ := htmlStats(html); media > maxRichMedia {
		t.Fatalf("maxed thread kept %d media", media)
	}
}

// R5: the safe tier emits only tags Telegram accepts and keeps the links, the
// note text and the trace id.
func TestRichSafeMode(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "original", Translation: "translated",
		Author: model.Author{Name: "A", ScreenName: "a"},
		Media:  photoMedia(3),
		Quote: &model.Tweet{
			ID: "2", Text: "quoted", Author: model.Author{Name: "Q", ScreenName: "q"}, Media: photoMedia(2),
		},
		LinkCard: &model.LinkCard{
			URL: "https://example.com/a", Title: "标题", Domain: "example.com",
			Image: "https://pbs.twimg.com/card.jpg", Kind: "player",
		},
		Article: &model.Article{
			Title: "文章", URL: "https://example.com/article",
			Body: []model.ArticleBlock{{Type: "heading", Text: "小标题"}, {Type: "quote", Text: "引文"}, {Type: "list", Text: "项"}},
		},
		Poll:          &model.Poll{TotalVotes: 10, Options: []model.PollOption{{Label: "A", Votes: 10, Percentage: 100}}},
		CommunityNote: &model.CommunityNote{Text: "笔记正文"},
	}
	html := BuildWith(tweet, Options{
		VideoBase: "https://x.test", IncludeMedia: true, TraceID: "ABCD2345", Safe: true, Comment: "评论",
	})
	for _, unwanted := range []string{
		"<blockquote>", "<aside>", "<cite>", "<tg-collage>", "<tg-slideshow>",
		"<figure>", "<figcaption>", "<h3>", "<h4>",
	} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("safe tier kept %q: %s", unwanted, html)
		}
	}
	for _, want := range []string{
		"#ABCD2345",
		`<p><i><a href="https://example.com/a">标题</a></i></p>`,
		`<b><a href="https://example.com/article">文章</a></b>`,
		"笔记正文",
		"<p><i>社区笔记</i></p>",
		"<li>A — 100% · 10 票</li>",
		"<p>评论</p>",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("safe tier lost %q: %s", want, html)
		}
	}
}

// The block cap is a real gate: a body of thousands of empty paragraphs is cut
// at an element boundary with a notice, and the footer keeps the trace id.
func TestRichBlocksBudget(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "start" + strings.Repeat("\n\n段落", 600) + "\n\nend", Author: model.Author{Name: "A", ScreenName: "a"},
	}
	html := BuildWith(tweet, Options{TraceID: "ABCD2345"})
	if blocks, _, _ := htmlStats(html); blocks > maxRichBlocks {
		t.Fatalf("block budget exceeded: %d", blocks)
	}
	if !strings.Contains(html, "内容过长，已截断") {
		t.Fatalf("truncation notice missing")
	}
	if !strings.Contains(html, "#ABCD2345") {
		t.Fatalf("trace id lost: %s", html)
	}
}

// A21: the trace id stays on the line under via, inside the footer.
func TestRichTraceID(t *testing.T) {
	tweet := &model.Tweet{ID: "1", Text: "hi", Author: model.Author{Name: "A", ScreenName: "a"}}
	html := BuildWith(tweet, Options{TraceID: "ABCD2345"})
	if !strings.Contains(html, `<footer><a href="https://x.com/a/status/1">https://x.com/a/status/1</a><br/>#ABCD2345</footer>`) {
		t.Fatalf("trace id moved or lost: %s", html)
	}
}

// The translation tier strips the whole tree without mutating the caller, so a
// retry cannot leak the dropped text back into a later variant.
func TestRichStripTranslationsCopy(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Translation: "main", Author: model.Author{Name: "A", ScreenName: "a"},
		Parent: &model.Tweet{ID: "2", Translation: "parent"},
		Quote:  &model.Tweet{ID: "3", Translation: "quote"},
	}
	stripped := stripTranslations(tweet)
	if stripped == tweet || stripped.Translation != "" || stripped.Parent.Translation != "" || stripped.Quote.Translation != "" {
		t.Fatalf("translations survived the copy: %#v", stripped)
	}
	if tweet.Translation != "main" || tweet.Parent.Translation != "parent" || tweet.Quote.Translation != "quote" {
		t.Fatal("stripTranslations mutated the caller's tweet")
	}
}

// C5: the fourth quote level is dropped by normalize, but the fold says so and
// still labels the three visible levels from the direct quote.
func TestRichQuoteOverLimitHint(t *testing.T) {
	raw := map[string]any{"id": "1", "text": "L1", "author": map[string]any{"name": "Main", "screen_name": "main"}}
	cursor := raw
	for level := 2; level <= 5; level++ {
		quote := map[string]any{
			"id": strconv.Itoa(level), "text": "L" + strconv.Itoa(level),
			"author": map[string]any{"name": "Q" + strconv.Itoa(level), "screen_name": "q" + strconv.Itoa(level)},
		}
		cursor["quote"] = quote
		cursor = quote
	}
	html := BuildWith(model.Normalize(raw), Options{IncludeMedia: true})
	const hint = `<p><i>引用超过 3 层，仅显示最深 3 层</i></p>`
	if strings.Count(html, hint) != 1 {
		t.Fatalf("quote over-limit hint = %d: %s", strings.Count(html, hint), html)
	}
	for _, want := range []string{
		`⤷⤷⤷ 引用 3 · Q4 (@q4)`, `⤷⤷ 引用 2 · Q3 (@q3)`, `⤷ 引用 1 · Q2 (@q2)`,
		`<summary>点我看全文 · 3 层引用</summary>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	if strings.Contains(html, "L5") {
		t.Fatalf("fourth quote level leaked: %s", html)
	}
}

// C5: a tombstone quote renders a placeholder instead of an empty block.
func TestRichTombstonePlaceholder(t *testing.T) {
	tweet := model.Normalize(map[string]any{
		"id": "1", "text": "MAIN", "author": map[string]any{"name": "Main", "screen_name": "main"},
		"quote": map[string]any{"type": "tombstone", "reason": "deleted"},
	})
	html := BuildWith(tweet, Options{})
	if !strings.Contains(html, `<p><i>原帖不可用（已删除/受限）</i></p>`) {
		t.Fatalf("tombstone notice missing: %s", html)
	}
	if strings.Contains(html, "<blockquote></blockquote>") || strings.Contains(html, "<p><b></b></p>") {
		t.Fatalf("empty quote block left behind: %s", html)
	}
}

// `-s` prunes the quote chain; a stale QuoteOmitted must not print a hint when
// there is no quote group to describe.
func TestRichNoSonDropsQuoteHint(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "MAIN", Author: model.Author{Name: "Main", ScreenName: "main"},
		QuoteOmitted: 1,
		Quote:        &model.Tweet{ID: "2", Text: "QUOTE", Author: model.Author{Name: "Q", ScreenName: "q"}},
	}
	html := BuildWith(tweet.Prune(model.View{NoSon: true}), Options{})
	if strings.Contains(html, "引用超过 3 层") || strings.Contains(html, "QUOTE") {
		t.Fatalf("NoSon kept the quote hint or quote: %s", html)
	}
}

func TestBuildArticleOnlyListClosesWithinBudget(t *testing.T) {
	tweet := inlineArticleTweet("")
	tweet.Article.Body = []model.ArticleBlock{{Type: "list", Text: "项"}}
	plan := articlePlan(tweet, "", "")
	tweet.Article.Body[0].Text = strings.Repeat("字", plan.bodyBudget-len("<ul><li></li></ul>"))
	if got := articleInlineCost(tweet, ""); got != articleInlineRunes {
		t.Fatalf("list boundary cost = %d, want %d", got, articleInlineRunes)
	}
	if ArticleNeedsTelegraph(tweet, "", "") {
		t.Fatal("list at the boundary must stay inline")
	}
	html := BuildArticleOnly(tweet, Options{})
	if strings.Contains(html, articleOnlyTruncated) {
		t.Fatalf("list at the boundary was truncated: %s", html)
	}
	want := articleInlineRunes - len([]rune(articleTruncationHTML))
	if got := len([]rune(html)); got != want {
		t.Fatalf("list output = %d runes, want %d", got, want)
	}
	if !strings.HasSuffix(html, "</ul></details>") {
		t.Fatalf("list closing tag missing: %s", html)
	}
}

func TestBuildArticleTelegraphUsesFullXURL(t *testing.T) {
	tweet := inlineArticleTweet(strings.Repeat("字", articleInlineRunes+500))
	const link = "https://x.com/i/article/2129742444761862144"
	html := BuildArticleTelegraph(tweet, link, Options{})
	if !strings.Contains(html, `全文：<a href="`+link+`">`+link+`</a>`) {
		t.Fatalf("teaser did not use the full x.com URL: %s", html)
	}
	if runes := len([]rune(html)); runes >= 1000 {
		t.Fatalf("teaser is %d runes, want < 1000", runes)
	}
}

func TestBuildArticleTelegraphKeepsBlockLayout(t *testing.T) {
	tweet := inlineArticleTweet("")
	tweet.Article.Body = []model.ArticleBlock{
		{Type: "p", Text: "第一段"},
		{Type: "heading", Text: "小标题"},
		{Type: "list", Text: "one"},
		{Type: "list", Text: "two"},
		{Type: "quote", Text: "引用"},
		{Type: "p", Text: strings.Repeat("长", 1000)},
	}
	html := BuildArticleTelegraph(tweet, "https://x.com/i/article/2129742444761862144", Options{})
	want := `<p>第一段</p><p>&nbsp;</p><h4>小标题</h4><p>&nbsp;</p><ul><li>one</li><li>two</li></ul><p>&nbsp;</p><blockquote><p>引用</p></blockquote>`
	if !strings.Contains(html, want) {
		t.Fatalf("teaser lost the source block layout: %s", html)
	}
	if strings.Contains(html, "长长长") || strings.Contains(html, "…") {
		t.Fatalf("teaser cut a block mid-way: %s", html)
	}
	if !strings.Contains(html, `全文：<a href="https://x.com/i/article/2129742444761862144">`) {
		t.Fatalf("teaser lost the article link: %s", html)
	}
}

func TestBuildArticleOnlyListTruncationReservesClose(t *testing.T) {
	tweet := inlineArticleTweet("")
	tweet.Article.Body = make([]model.ArticleBlock, 200)
	for index := range tweet.Article.Body {
		tweet.Article.Body[index] = model.ArticleBlock{Type: "list", Text: strings.Repeat("项", 50)}
	}
	if !ArticleNeedsTelegraph(tweet, "", "") {
		t.Fatal("200×50 list must need the teaser")
	}
	html := BuildArticleOnly(tweet, Options{})
	if !strings.Contains(html, articleOnlyTruncated) {
		t.Fatalf("list article was not truncated: %s", html)
	}
	if got := len([]rune(html)); got != articleInlineRunes {
		t.Fatalf("truncated list output = %d runes, want %d", got, articleInlineRunes)
	}
	closeAt := strings.Index(html, "</ul>")
	noticeAt := strings.Index(html, articleOnlyTruncated)
	if closeAt < 0 || noticeAt < 0 || closeAt > noticeAt {
		t.Fatalf("list close must precede the notice: close=%d notice=%d", closeAt, noticeAt)
	}
}

func TestArticleFooterUsesArticleURL(t *testing.T) {
	const articleURL = "https://x.com/i/article/2129742444761862144"
	tweet := &model.Tweet{
		ID: "2129747980282737127", URL: "https://x.com/alice/status/2129747980282737127",
		Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Article: &model.Article{
			ID: "2129742444761862144", URL: articleURL, Title: "年末总结",
			Body: []model.ArticleBlock{{Type: "p", Text: "正文"}},
		},
	}
	want := `<a name="via"></a><footer id="via"><a href="` + articleURL + `">` + articleURL + `</a>`
	for name, html := range map[string]string{
		"inline": BuildArticleOnly(tweet, Options{}),
		"teaser": BuildArticleTelegraph(tweet, articleURL, Options{}),
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("%s footer does not use the article URL: %s", name, html)
		}
		if strings.Contains(html, "/alice/status/2129747980282737127") {
			t.Fatalf("%s footer still uses the carrying post: %s", name, html)
		}
	}

	tweet.Article.URL = ""
	fallback := BuildArticleOnly(tweet, Options{})
	if !strings.Contains(fallback, `<a href="https://x.com/alice/status/2129747980282737127">https://x.com/alice/status/2129747980282737127</a>`) {
		t.Fatalf("empty article URL did not fall back to the post: %s", fallback)
	}
}

func TestVideoSourcePrefers720p(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "video", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{{
			Type: "video", Duration: 60, VideoURL: "https://video.twimg.com/full.mp4",
			Qualities: []model.Quality{
				{URL: "https://video.twimg.com/480.mp4", Bitrate: 256000, Width: 480, Height: 270},
				{URL: "https://video.twimg.com/640.mp4", Bitrate: 832000, Width: 640, Height: 360},
				{URL: "https://video.twimg.com/720.mp4", Bitrate: 2176000, Width: 1280, Height: 720},
				{URL: "https://video.twimg.com/1080.mp4", Bitrate: 3000000, Width: 1920, Height: 1080},
			},
		}},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://xpost.test", IncludeMedia: true})
	if !strings.Contains(html, "720.mp4") || strings.Contains(html, "1080.mp4") {
		t.Fatalf("did not prefer 720p: %s", html)
	}

	tweet.Media[0].Qualities = tweet.Media[0].Qualities[:2]
	html = BuildWith(tweet, Options{VideoBase: "https://xpost.test", IncludeMedia: true})
	if !strings.Contains(html, "640.mp4") {
		t.Fatalf("did not fall back downward: %s", html)
	}
}

func TestVideoAsCoverKeepsThumbnailWithoutVideoTag(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "video", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{{Type: "video", VideoURL: "https://video.twimg.com/a.mp4", Thumb: "https://pbs.twimg.com/a.jpg"}},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://xpost.test", IncludeMedia: true, VideoAsCover: true})
	if strings.Contains(html, "<video") || !strings.Contains(html, "api/img/media.jpg") {
		t.Fatalf("cover fallback did not render correctly: %s", html)
	}
}

func TestDirectVideoUsesXCDNURL(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "video", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{{Type: "video", VideoURL: "https://video.twimg.com/a.mp4"}},
	}
	html := BuildWith(tweet, Options{VideoBase: "https://xpost.test", IncludeMedia: true, DirectVideo: true})
	if !strings.Contains(html, `<p><i>视频</i></p><figure><video src="https://video.twimg.com/a.mp4"></video></figure>`) || strings.Contains(html, "/api/video") {
		t.Fatalf("direct video not rendered in a block: %s", html)
	}
}

func TestVideoQualityFallbackStaysEmbeddedInDetails(t *testing.T) {
	tweet := &model.Tweet{
		ID: "1", Text: "video", Author: model.Author{Name: "A", ScreenName: "a"},
		Media: []model.Media{{
			Type: "video", VideoURL: "https://video.twimg.com/fallback.mp4",
			Qualities: []model.Quality{
				{URL: "https://video.twimg.com/720.mp4", Width: 1280, Height: 720, Bitrate: 2176000},
				{URL: "https://video.twimg.com/480.mp4", Width: 854, Height: 480, Bitrate: 832000},
			},
		}},
	}
	for _, tc := range []struct {
		name string
		max  int
		url  string
	}{
		{name: "default 720p", url: "https://video.twimg.com/720.mp4"},
		{name: "fallback 480p", max: 480, url: "https://video.twimg.com/480.mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			html := BuildWith(tweet, Options{IncludeMedia: true, DirectVideo: true, VideoMaxHeight: tc.max})
			video := `<p><i>视频</i></p><figure><video src="` + tc.url + `"></video></figure>`
			if !strings.Contains(html, `<details><summary>`) || !strings.Contains(html, video) ||
				strings.Index(html, video) < strings.Index(html, `<details><summary>`) ||
				strings.Index(html, video) > strings.Index(html, `</details>`) {
				t.Fatalf("video must remain an embedded block inside the folded reply: %s", html)
			}
		})
	}
}
