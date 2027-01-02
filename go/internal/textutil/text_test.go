package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSpaceCJK(t *testing.T) {
	cases := map[string]string{
		"中文English":     "中文 English",
		"AI 根本没有发明":     "AI 根本没有发明",
		"垃圾Pre-AI Slop": "垃圾 Pre-AI Slop",
		"用A+B+C":        "用 A+B+C",
		"AI根本没有":        "AI 根本没有",
		"2026年11月":      "2026 年 11 月",
		"":              "",

		"有99%的人":                     "有 99% 的人",
		"气温25℃以上或77℉以下":              "气温 25℃ 以上或 77℉ 以下",
		"约3‰左右，转90°时":                "约 3‰ 左右，转 90° 时",
		"涨幅1.5％或2‱左右":                "涨幅 1.5％ 或 2‱ 左右",
		"面积20m²以上，体积3m³以内":           "面积 20m² 以上，体积 3m³ 以内",
		"中文²注和品牌™版、商标®权":             "中文² 注和品牌™ 版、商标® 权",
		"版本Ⅳ和½杯café咖啡":               "版本 Ⅳ 和 ½ 杯 café 咖啡",
		"编号№3和±5°C误差":                "编号 №3 和 ±5°C 误差",
		"長さ5µm以上、온도25℃이상":            "長さ 5µm 以上、온도 25℃ 이상",
		"普通e\u0301中文1️⃣个人":           "普通 e\u0301 中文 1️⃣ 个人",
		"已有  99%\t的人\r\n25℃\u00a0以上": "已有  99%\t的人\r\n25℃\u00a0以上",
		"中文·标点（99%），90°。":            "中文·标点（99%），90°。",
	}
	for input, want := range cases {
		if got := SpaceCJK(input); got != want {
			t.Fatalf("SpaceCJK(%q) = %q, want %q", input, got, want)
		}
	}
	// Idempotent: running twice must not add a second space.
	for input := range cases {
		once := SpaceCJK(input)
		if twice := SpaceCJK(once); twice != once {
			t.Fatalf("SpaceCJK is not idempotent for %q: %q -> %q", input, once, twice)
		}
	}
}

// Latin words are unbreakable units: a word must never be cut in half when a
// break opportunity exists earlier in the line.
func TestSpaceCJKPreservesURLs(t *testing.T) {
	cases := map[string]string{
		"https://example.com/上海2024?q=中文1":          "https://example.com/上海2024?q=中文1",
		"看https://example.com/上海2024?q=中文1。继续React": "看 https://example.com/上海2024?q=中文1。继续 React",
		"(https://example.com/上海2024),":             "(https://example.com/上海2024),",
		"路径 https://example.com/上海2024?q=中文1 结束":    "路径 https://example.com/上海2024?q=中文1 结束",

		"看https://x.test/中%25文?q=99%25的人&n=25℃以上。占3‰左右": "看 https://x.test/中%25文?q=99%25的人&n=25℃以上。占 3‰ 左右",
		"看HTTPS://x.test/中%25文\u00a0有99%的人":             "看 HTTPS://x.test/中%25文\u00a0有 99% 的人",
		"(https://x.test/a_(中%25文))有99%的人":              "(https://x.test/a_(中%25文))有 99% 的人",
		"看「https://x.test/中%25文」温度25℃以上":                "看「https://x.test/中%25文」温度 25℃ 以上",
	}
	for input, want := range cases {
		if got := SpaceCJK(input); got != want {
			t.Fatalf("SpaceCJK(%q) = %q, want %q", input, got, want)
		}
		once := SpaceCJK(input)
		if twice := SpaceCJK(once); twice != once {
			t.Fatalf("SpaceCJK is not idempotent for %q: %q -> %q", input, once, twice)
		}
	}
}

func TestWrapKeepsLatinWordsWhole(t *testing.T) {
	measure := func(s string) float64 { return float64(utf8.RuneCountInString(s)) * 10 }
	lines := Wrap("hello world mathematics packaging", 120, measure)
	for _, line := range lines {
		for _, word := range strings.Fields(line) {
			if !strings.Contains("hello world mathematics packaging", word) {
				t.Fatalf("word split across lines: %q in %#v", word, lines)
			}
		}
	}
	joined := strings.Join(lines, " ")
	if joined != "hello world mathematics packaging" {
		t.Fatalf("text changed: %q", joined)
	}
}

// CJK may break between characters, and a full-width line must be filled: the
// old greediness stopped at the previous space, leaving a short line.
func TestWrapFillsCJKLine(t *testing.T) {
	measure := func(s string) float64 { return float64(utf8.RuneCountInString(s)) * 10 }
	text := "现在全网学术圈都在痛骂 AI slop 毁了顶会、毁了 arXiv，但如果我们诚实一点就会发现一个极其讽刺的事实"
	lines := Wrap(text, 300, measure)
	if len(lines) < 2 {
		t.Fatalf("expected several lines, got %#v", lines)
	}
	// Every line except the last must fit, and must be filled up to the point
	// where the next unbreakable chunk (at most "arXiv，" = 60px) no longer fits.
	for i, line := range lines[:len(lines)-1] {
		width := measure(line)
		if width > 300 {
			t.Fatalf("line %d overflows: %v (%q)", i, width, line)
		}
		if width < 300-60 {
			t.Fatalf("line %d is underfilled (%v): %q in %#v", i, width, line, lines)
		}
	}
	if got := strings.ReplaceAll(strings.Join(lines, ""), " ", ""); got != strings.ReplaceAll(text, " ", "") {
		t.Fatalf("content changed:\n got %q\nwant %q", got, strings.ReplaceAll(text, " ", ""))
	}
}

// No opening punctuation at a line start and no closing punctuation at a line
// end, which is what UAX #14 guarantees and the old rune-greedy code did not.
func TestWrapRespectsKinsoku(t *testing.T) {
	measure := func(s string) float64 { return float64(utf8.RuneCountInString(s)) * 10 }
	text := "他说：“这是最关键的一点。”然后继续解释为什么这个结论成立，并且给出三个理由。"
	for _, line := range Wrap(text, 200, measure) {
		runes := []rune(line)
		if len(runes) == 0 {
			continue
		}
		switch runes[0] {
		case '，', '。', '、', '）', '”', '：', '？', '！':
			t.Fatalf("line starts with closing punctuation: %q", line)
		}
		switch runes[len(runes)-1] {
		case '“', '（', '‘':
			t.Fatalf("line ends with opening punctuation: %q", line)
		}
	}
}

func TestWrapOverflowKeepsWholeGraphemesAndTail(t *testing.T) {
	for _, input := range []string{"abcdef", "a\u0301b\u0301c\u0301", "👩🏽‍💻👩🏽‍💻"} {
		lines := Wrap(input, 1, func(s string) float64 { return float64(utf8.RuneCountInString(s)) })
		if strings.Join(lines, "") != input || len(lines) != map[string]int{"abcdef": 6, "a\u0301b\u0301c\u0301": 3, "👩🏽‍💻👩🏽‍💻": 2}[input] {
			t.Fatalf("%q split or lost a cluster: %q", input, lines)
		}
	}
}

func TestWrapEmpty(t *testing.T) {
	if got := Wrap("   \n\n ", 100, func(string) float64 { return 0 }); len(got) != 0 {
		t.Fatalf("blank text = %#v", got)
	}
}

// Only the first matching URL becomes the domain: a second link to the same
// article elsewhere in the post keeps its own text.
func TestReplaceLinkCardURLOnlyFirstMatch(t *testing.T) {
	text := "see https://note.com/x?utm_source=x and https://note.com/x again, https://other.test/y"
	got, ok := ReplaceLinkCardURL(text, "https://note.com/x", "note.com")
	if !ok {
		t.Fatal("no replacement")
	}
	want := "see note.com and https://note.com/x again, https://other.test/y"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if _, ok := ReplaceLinkCardURL("no link", "https://note.com/x", "note.com"); ok {
		t.Fatal("reported a replacement without a match")
	}
}

// Japanese posts put a full stop right after a link with no space; the
// punctuation belongs to the sentence, not to the URL key.
func TestReplaceLinkCardURLCJKPunctuation(t *testing.T) {
	cases := []struct{ text, want string }{
		{"見 https://note.com/x。次の文", "見 note.com。次の文"},
		{"（https://note.com/x）", "（note.com）"},
		{"https://note.com/x、次", "note.com、次"},
		{"https://note.com/x！", "note.com！"},
	}
	for _, tc := range cases {
		got, ok := ReplaceLinkCardURL(tc.text, "https://note.com/x", "note.com")
		if !ok || got != tc.want {
			t.Fatalf("ReplaceLinkCardURL(%q) = %q, %v; want %q", tc.text, got, ok, tc.want)
		}
	}
}

func TestCleanURL(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"https://x.com/a/status/1?s=20&t=abc#media", "https://x.com/a/status/1"},
		{"https://x.com/a/status/1?ref_src=twsrc%5Etfw&foo=bar#frag", "https://x.com/a/status/1"},
		{"https://x.com/i/article/1?utm_source=x&t=abc", "https://x.com/i/article/1"},
		{"https://note.com/a?utm_source=x&v=1#part", "https://note.com/a?v=1#part"},
		{"https://note.com/a?sub_rt=share_pw#part", "https://note.com/a#part"},
		{"https://note.com/a?v=2&sub_rt=share_pw", "https://note.com/a?v=2"},
		{"https://youtube.com/watch?v=a%2Bb&utm_campaign=x&v=2#chapter", "https://youtube.com/watch?v=a%2Bb&v=2#chapter"},
		{"https://example.com/a?foo=bar", "https://example.com/a?foo=bar"},
		{"javascript:alert(1)", "javascript:alert(1)"},
		{"not a url", "not a url"},
	} {
		if got := CleanURL(tc.raw); got != tc.want {
			t.Errorf("CleanURL(%q) = %q; want %q", tc.raw, got, tc.want)
		}
	}
}

func TestCanonicalXURL(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"https://mobile.twitter.com/a/status/123?s=20&t=abc#media", "https://x.com/a/status/123"},
		{"https://x.com/i/article/123?foo=bar#frag", "https://x.com/i/article/123"},
		{"https://www.x.com/a/status/123/", "https://x.com/a/status/123/"},
		{"https://example.com/a/status/123", ""},
		{"https://x.com", ""},
	} {
		if got := CanonicalXURL(tc.raw); got != tc.want {
			t.Errorf("CanonicalXURL(%q) = %q; want %q", tc.raw, got, tc.want)
		}
	}
}

func TestLinkKeyIdentity(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"https://NOTE.com/x/?sub_rt=share_pw&utm_source=x", "https://note.com/x"},
		{"HTTPS://www.x.com/i/article/12345?s=20&t=abc", "https://www.x.com/i/article/12345"},
		{"https://x.com/search?s=20", "https://x.com/search?s=20"},
		{"https://note.com/x?sub_rt=identity", "https://note.com/x?sub_rt=identity"},
		{"https://example.com/x?sub_rt=share_pw", "https://example.com/x?sub_rt=share_pw"},
		{"https://youtube.com/watch?v=a%2Bb&utm_campaign=x&v=2#chapter", "https://youtube.com/watch?v=a%2Bb&v=2#chapter"},
		{"https://example.com/A%2Fb?x=%26&y=a+b", "https://example.com/A%2Fb?x=%26&y=a+b"},
		{"https://example.com/A/b?x=&x=2", "https://example.com/A/b?x=&x=2"},
		{"http://example.com/Path?gclid=z#route", "http://example.com/Path#route"},
		{"https://example.com/q?x=1&x=2", "https://example.com/q?x=1&x=2"},
		{"javascript:alert(1)", ""},
		{"https://user@example.com/x", ""},
		{"https://example.com/bad%2", ""},
	} {
		if got := LinkKey(tc.raw); got != tc.want {
			t.Errorf("LinkKey(%q) = %q; want %q", tc.raw, got, tc.want)
		}
	}
}

func TestLinkCardPreservesDifferentResources(t *testing.T) {
	const other = "https://example.com/a/b?v=one%2Btwo#chapter"
	const otherQuery = "https://example.com/a%2Fb?v=one+two#chapter"
	const original = "https://example.com/a%2Fb?v=one%2Btwo#chapter"
	const tracking = "https://example.com/a%2Fb?utm_source=x&v=one%2Btwo#chapter"
	text := other + "\n" + otherQuery + "\n" + tracking
	if got, ok := StripURL(text, original); !ok || got != other+"\n"+otherQuery {
		t.Fatalf("StripURL = %q, %v", got, ok)
	}
	if got, ok := ReplaceLinkCardURL(text, original, "example.com"); !ok || got != other+"\n"+otherQuery+"\nexample.com" {
		t.Fatalf("ReplaceLinkCardURL = %q, %v", got, ok)
	}
}

// StripURL deletes the whole token, drops a line that held only the link, and
// does not leave a double space where the link sat mid-sentence.
func TestStripURL(t *testing.T) {
	target := "https://note.com/hibiki/n/nfa0a46d09e0b?sub_rt=share_pw"
	cases := []struct {
		name, input, want string
		found             bool
	}{
		{"standalone line", "a\n\n" + target + "\n\nb", "a\n\n\nb", true},
		{"inline", "看这个 " + target + " 谢谢", "看这个 谢谢", true},
		{"tracking difference", "a https://note.com/hibiki/n/nfa0a46d09e0b b", "a b", true},
		{"identity difference", "a https://note.com/hibiki/n/nfa0a46d09e0b?article=another b", "a https://note.com/hibiki/n/nfa0a46d09e0b?article=another b", false},
		{"trailing slash", "a https://note.com/hibiki/n/nfa0a46d09e0b/ b", "a b", true},
		{"punctuation only line", "a\nhttps://note.com/hibiki/n/nfa0a46d09e0b。\nb", "a\nb", true},
		{"different path", "a https://note.com/other b", "a https://note.com/other b", false},
		{"non-http untouched", "a javascript:alert(1) b", "a javascript:alert(1) b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := StripURL(tc.input, target)
			if ok != tc.found || got != tc.want {
				t.Fatalf("StripURL(%q) = %q, %v; want %q, %v", tc.input, got, ok, tc.want, tc.found)
			}
		})
	}
	if got, ok := StripURL("no link", target); ok || got != "no link" {
		t.Fatalf("StripURL without a match = %q, %v", got, ok)
	}
	if got, ok := StripURL("x "+target, ""); ok || got != "x "+target {
		t.Fatalf("StripURL with an empty target removed something: %q, %v", got, ok)
	}
}

// SplitURLs must not change the text; it only marks which runs are links, so
// the card can keep them out of the normal line breaker.
func TestSplitURLs(t *testing.T) {
	value := "看这个 https://example.com/a?b=1 谢谢"
	segments := SplitURLs(value)
	var rebuilt strings.Builder
	urls := 0
	for _, segment := range segments {
		rebuilt.WriteString(segment.Text)
		if segment.URL {
			urls++
		}
	}
	if rebuilt.String() != value {
		t.Fatalf("SplitURLs changed the text: %q", rebuilt.String())
	}
	if urls != 1 {
		t.Fatalf("url segments = %d", urls)
	}
	if plain := SplitURLs("no links"); len(plain) != 1 || plain[0].URL {
		t.Fatalf("plain text segments = %#v", plain)
	}
}

// URLs are often wrapped in sentence punctuation or Markdown syntax and
// followed by CJK prose without a space. Spacing must never move bytes inside
// the URL or leave its trailing delimiter protected with the link.
func TestSpaceCJKURLBoundaries(t *testing.T) {
	cases := []struct{ input, want string }{
		{"看https://example.com/a。后续", "看 https://example.com/a。后续"},
		{"看https://example.com/a，后续", "看 https://example.com/a，后续"},
		{"看https://example.com/a！后续", "看 https://example.com/a！后续"},
		{"看（https://example.com/a）后续", "看（https://example.com/a）后续"},
		{"看(https://example.com/a)后续", "看(https://example.com/a)后续"},
		{"他说“https://example.com/a”后续", "他说“https://example.com/a”后续"},
		{"他说'https://example.com/a'后续", "他说'https://example.com/a'后续"},
		{"见「https://example.com/a」后续", "见「https://example.com/a」后续"},
		{"見『https://example.com/a』次", "見『https://example.com/a』次"},
		{"看［https://example.com/a］后续", "看［https://example.com/a］后续"},
		{"看https://example.com/a…后续", "看 https://example.com/a…后续"},
		{"看`https://example.com/a`后续", "看`https://example.com/a`后续"},
		{"[文字](https://example.com/a)后续", "[文字](https://example.com/a)后续"},
		{"看https://example.com/路径?q=中文1#片段", "看 https://example.com/路径?q=中文1#片段"},
		{"中文2026用React和https://example.com/路径?q=中文1#片", "中文 2026 用 React 和 https://example.com/路径?q=中文1#片"},
		{"看https://a.test/一，https://a.test/一，再看https://b.test/二", "看 https://a.test/一，https://a.test/一，再看 https://b.test/二"},
		{"看https://en.wikipedia.org/wiki/Foo_(bar)。后续", "看 https://en.wikipedia.org/wiki/Foo_(bar)。后续"},
		{"看http://[::1]:8080/a中文", "看 http://[::1]:8080/a中文"},
	}
	for _, tc := range cases {
		got := SpaceCJK(tc.input)
		if got != tc.want {
			t.Fatalf("SpaceCJK(%q) = %q, want %q", tc.input, got, tc.want)
		}
		if twice := SpaceCJK(got); twice != got {
			t.Fatalf("SpaceCJK not idempotent for %q: %q -> %q", tc.input, got, twice)
		}
	}
}

func TestSplitURLsURLBoundaries(t *testing.T) {
	cases := []struct {
		input string
		urls  []string
	}{
		{"看https://example.com/a。后续", []string{"https://example.com/a"}},
		{"看(https://example.com/a)后续", []string{"https://example.com/a"}},
		{"看(https://example.com/a).", []string{"https://example.com/a"}},
		{"他说“https://example.com/a”后续", []string{"https://example.com/a"}},
		{"见「https://example.com/a」后续", []string{"https://example.com/a"}},
		{"看［https://example.com/a］后续", []string{"https://example.com/a"}},
		{"看https://example.com/a…后续", []string{"https://example.com/a"}},
		{"看`https://example.com/a`后续", []string{"https://example.com/a"}},
		{"[文字](https://example.com/a)后续", []string{"https://example.com/a"}},
		{"看https://en.wikipedia.org/wiki/Foo_(bar)。后续", []string{"https://en.wikipedia.org/wiki/Foo_(bar)"}},
		{"看http://[::1]:8080/a 后续", []string{"http://[::1]:8080/a"}},
		{"https://example.com/路径?q=中文1#片段", []string{"https://example.com/路径?q=中文1#片段"}},
		{
			"看https://a.test/一，https://a.test/一，再看https://b.test/二",
			[]string{"https://a.test/一", "https://a.test/一", "https://b.test/二"},
		},
	}
	for _, tc := range cases {
		segments := SplitURLs(tc.input)
		var rebuilt strings.Builder
		var urls []string
		for _, segment := range segments {
			rebuilt.WriteString(segment.Text)
			if segment.URL {
				urls = append(urls, segment.Text)
			}
		}
		if rebuilt.String() != tc.input {
			t.Fatalf("SplitURLs(%q) changed text to %q", tc.input, rebuilt.String())
		}
		if strings.Join(urls, "\n") != strings.Join(tc.urls, "\n") {
			t.Fatalf("SplitURLs(%q) urls = %#v, want %#v", tc.input, urls, tc.urls)
		}
	}
}

func TestURLRewriteWithTrailingDelimiters(t *testing.T) {
	const cardURL = "https://note.com/x"
	replacements := []struct{ input, want string }{
		{"看(https://note.com/x)后续", "看(note.com)后续"},
		{"他说“https://note.com/x”后续", "他说“note.com”后续"},
		{"见「https://note.com/x」后续", "见「note.com」后续"},
		{"看https://note.com/x…后续", "看note.com…后续"},
		{"看`https://note.com/x`后续", "看`note.com`后续"},
		{"[文](https://note.com/x)后续", "[文](note.com)后续"},
	}
	for _, tc := range replacements {
		got, ok := ReplaceLinkCardURL(tc.input, cardURL, "note.com")
		if !ok || got != tc.want {
			t.Fatalf("ReplaceLinkCardURL(%q) = %q, %v; want %q", tc.input, got, ok, tc.want)
		}
	}
	for _, tc := range []struct{ input, want string }{
		{"a\nhttps://note.com/x」\nb", "a\nb"},
		{"a\n“https://note.com/x”\nb", "a\nb"},
		{"看(https://note.com/x)。后续", "看()。后续"},
	} {
		got, ok := StripURL(tc.input, cardURL)
		if !ok || got != tc.want {
			t.Fatalf("StripURL(%q) = %q, %v; want %q", tc.input, got, ok, tc.want)
		}
	}
}

// A URL with balanced parentheses stays whole even when it ends a sentence.
func TestURLBalancedParenthesesStayWhole(t *testing.T) {
	const url = "https://en.wikipedia.org/wiki/Foo_(bar)"
	for _, input := range []string{url, "看" + url + "。后续", "看 " + url + "."} {
		links := SplitURLs(input)
		found := false
		for _, segment := range links {
			if segment.URL {
				if segment.Text != url {
					t.Fatalf("SplitURLs(%q) url = %q, want %q", input, segment.Text, url)
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("SplitURLs(%q) found no url", input)
		}
	}
	if got, ok := StripURL("a "+url+". b", url); !ok || got != "a . b" {
		t.Fatalf("StripURL balanced = %q, %v", got, ok)
	}
}
