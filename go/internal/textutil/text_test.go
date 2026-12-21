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
	text := "see https://note.com/x?a=1 and https://note.com/x again, https://other.test/y"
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

// Link identity ignores query strings and scheme/host case: X appends tracking
// parameters to the same article link.
func TestLinkKeyIgnoresQueryAndHostCase(t *testing.T) {
	for _, raw := range []string{
		"https://note.com/x?a=1",
		"https://NOTE.com/x",
		"https://note.com/x#frag",
	} {
		if got := LinkKey(raw); got != "https://note.com/x" {
			t.Fatalf("LinkKey(%q) = %q", raw, got)
		}
	}
	if LinkKey("javascript:alert(1)") != "" {
		t.Fatal("non-http url accepted")
	}
	if LinkKey("https://note.com/x/y") == LinkKey("https://note.com/x/z") {
		t.Fatal("different paths collapsed into one key")
	}
}

// Scheme and path case distinguish destinations; the web linkKey mirrors this.
func TestLinkKeyKeepsSchemeAndPathCase(t *testing.T) {
	if LinkKey("http://note.com/X") == LinkKey("https://note.com/x") {
		t.Fatal("scheme and path case collapsed into one key")
	}
	if got := LinkKey("https://NOTE.com/x/?q=1#frag"); got != "https://note.com/x" {
		t.Fatalf("LinkKey = %q", got)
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
		{"query difference", "a https://note.com/hibiki/n/nfa0a46d09e0b b", "a b", true},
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
