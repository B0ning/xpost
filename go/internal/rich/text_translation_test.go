package rich

import (
	"strings"
	"testing"

	"xpost/internal/model"
)

func repeatLines(line string, count int) string {
	return strings.TrimSpace(strings.Repeat(line+"\n", count))
}

func TestBuildTextTranslationShortStyleExpandedAndEscaping(t *testing.T) {
	html := BuildTextTranslation("<b>Hello & bye</b>", "你好 & 再见\n第二行")
	if !strings.Contains(html, "<p><b>译文</b></p>") {
		t.Fatalf("short source must use the 译文 label: %q", html)
	}
	if !strings.Contains(html, "<p>你好 &amp; 再见</p>") || !strings.Contains(html, "<p>第二行</p>") {
		t.Fatalf("translation not rendered safely: %q", html)
	}
	if !strings.Contains(html, "<hr/><p><b>原文</b></p>") {
		t.Fatalf("short source must show the 原文 section after a rule: %q", html)
	}
	labelAt := strings.Index(html, "<p><b>译文</b></p>")
	translatedAt := strings.Index(html, "你好")
	hrAt := strings.Index(html, "<hr/>")
	originalAt := strings.Index(html, "<p><b>原文</b></p>")
	sourceAt := strings.Index(html, "&lt;b&gt;Hello &amp; bye&lt;/b&gt;")
	if labelAt < 0 || translatedAt < labelAt || hrAt < translatedAt || originalAt < hrAt || sourceAt < originalAt {
		t.Fatalf("short translation/source order invalid: %q", html)
	}
	if strings.Contains(html, "<details") {
		t.Fatalf("short source must not fold: %q", html)
	}
	for _, forbidden := range []string{"via:", "<footer", "#", "/api/card", "<img"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("plain translation leaked %q: %q", forbidden, html)
		}
	}
}

func TestBuildTextTranslationLongStyleFoldsWithSourceLanguage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		line  string
		label string
	}{
		{"English", "This is an English source text.", "English"},
		{"Japanese", "これは日本語の原文です。", "日本語"},
		{"Korean", "이것은 한국어 원문입니다.", "한국어"},
		{"French", "Ceci est un texte source en français.", "Français"},
		{"German", "Dies ist ein deutscher Ausgangstext.", "Deutsch"},
		{"Spanish", "Este es un texto original en español.", "Español"},
		{"Russian", "Это исходный текст на русском языке.", "Русский"},
		{"Chinese", "这是用于检测语言的中文原文。", "中文"},
		{"Unknown symbols", "12345 !!! 🚀🚀", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := repeatLines(tc.line, 6)
			html := BuildTextTranslation(source, "译文内容")
			if strings.Contains(html, "<p><b>译文</b></p>") {
				t.Fatalf("long source must not show a 译文 label: %q", html)
			}
			summary := "<details><summary>原文</summary>"
			if tc.label != "" {
				summary = "<details><summary>原文（" + tc.label + "）</summary>"
			}
			if !strings.Contains(html, summary) {
				t.Fatalf("summary = %q, want %q", html, summary)
			}
			if strings.Contains(html, "点击查看原文") {
				t.Fatalf("old fold summary leaked: %q", html)
			}
			if tc.label == "" && (strings.Contains(html, "（") || strings.Contains(html, "English")) {
				t.Fatalf("undetermined language must stay bare 原文: %q", html)
			}
			translatedAt := strings.Index(html, "<p>译文内容</p>")
			foldAt := strings.Index(html, summary)
			sourceAt := strings.Index(html, "<p>"+strings.TrimSpace(tc.line)+"</p>")
			if translatedAt < 0 || foldAt < translatedAt || sourceAt < foldAt || !strings.HasSuffix(html, "</details>") {
				t.Fatalf("long translation/source order invalid: %q", html)
			}
		})
	}
}

func TestSourceLanguageLabel(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   string
	}{
		{"Hello world", "English"},
		{"This is a longer English sentence for detection.", "English"},
		{"こんにちは世界", "日本語"},
		{"안녕하세요", "한국어"},
		{"Ceci est un texte en français.", "Français"},
		{"Dies ist ein deutscher Text.", "Deutsch"},
		{"Esta es una frase en español.", "Español"},
		{"Это русский текст.", "Русский"},
		{"Это исходный текст на русском языке.", "Русский"},
		{"Мы жывем у Беларусі.", "Беларуская"},
		{"Гэта тэкст на беларускай мове.", "Беларуская"},
		{"Беларуская мова з'яўляецца старажытнапісьменнай.", "Беларуская"},
		{"В украинском языке есть буква і, а в русском её нет.", "Русский"},
		{"Це український текст.", "Українська"},
		{"Ово је српски текст.", "Српски"},
		{"Биз түркменлериң бири. Түркменистанда яшайарыс.", "Türkmençe"},
		{"Бизиң дилимиз түркмен дилидир.", "Türkmençe"},
		{"This is an English sentence with a Russian word Привет and Ы.", "English"},
		{"Hello world Привет.", "English"},
		{"这是中文", "中文"},
		{"مرحبا بالعالم", "العربية"},
		{"Olá, este é um texto em português.", "Português"},
		{"", ""},
		{"123456 !!! 🚀", ""},
		{"https://example.com/path?q=1", ""},
	} {
		if got := sourceLanguageLabel(tc.source); got != tc.want {
			t.Errorf("sourceLanguageLabel(%q) = %q, want %q", tc.source, got, tc.want)
		}
	}
}

func TestCyrillicLanguageOnlyUniqueLetters(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   string
		ok     bool
	}{
		{"Слава Україні", "Українська", true},
		{"з'яўляецца", "Беларуская", true},
		{"љубав", "Српски", true},
		{"Гэта тэкст на беларускай мове.", "", false},
		{"В украинском языке есть буква і, а в русском её нет.", "", false},
		{"Мы жывем у Беларусі.", "", false},
		{"This is an English sentence with Україна", "", false},
	} {
		if got, ok := cyrillicLanguage(tc.source); got != tc.want || ok != tc.ok {
			t.Errorf("cyrillicLanguage(%q) = (%q, %v), want (%q, %v)", tc.source, got, ok, tc.want, tc.ok)
		}
	}
}

func TestEstimatedDisplayLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want int
	}{
		{"empty", "", 0},
		{"short latin", "hello", 1},
		{"44 half-width", strings.Repeat("a", 44), 1},
		{"45 half-width", strings.Repeat("a", 45), 2},
		{"22 wide", strings.Repeat("中", 22), 1},
		{"23 wide", strings.Repeat("中", 23), 2},
		{"hard line breaks with blank line", "ab\n\ncd", 3},
		{"mixed width", strings.Repeat("中a", 15), 2},
		{"emoji width", strings.Repeat("😀", 22), 1},
		{"emoji overflow", strings.Repeat("😀", 23), 2},
		{"five hard lines", "a\nb\nc\nd\ne", 5},
		{"six hard lines", "a\nb\nc\nd\ne\nf", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := estimatedDisplayLines(tc.text); got != tc.want {
				t.Fatalf("estimatedDisplayLines(%q) = %d, want %d", tc.text, got, tc.want)
			}
		})
	}
}

func TestBuildTextTranslationStyleThreshold(t *testing.T) {
	fiveLines := repeatLines("hello world", 5)
	html := BuildTextTranslation(fiveLines, "译文")
	if !strings.Contains(html, "<p><b>译文</b></p>") || !strings.Contains(html, "<p><b>原文</b></p>") ||
		strings.Contains(html, "<details") {
		t.Fatalf("five source lines must use the expanded style: %q", html)
	}

	sixLines := repeatLines("hello world", 6)
	html = BuildTextTranslation(sixLines, "译文")
	if !strings.Contains(html, "<details><summary>原文（English）</summary>") ||
		strings.Contains(html, "<p><b>译文</b></p>") {
		t.Fatalf("six source lines must fold with the source language: %q", html)
	}

	// Soft wrapping uses the same threshold: 44 columns per line.
	softFive := strings.Repeat("a", 44*5)
	if got := estimatedDisplayLines(softFive); got != 5 {
		t.Fatalf("soft five lines estimated as %d", got)
	}
	if html := BuildTextTranslation(softFive, "译文"); strings.Contains(html, "<details") {
		t.Fatalf("soft five lines must stay expanded: %q", html)
	}
	softSix := strings.Repeat("this is an english source ", 10)
	if got := estimatedDisplayLines(softSix); got <= 5 {
		t.Fatalf("soft six lines estimated as %d", got)
	}
	if html := BuildTextTranslation(softSix, "译文"); !strings.Contains(html, "<details><summary>原文（English）</summary>") {
		t.Fatalf("soft six lines must fold with English: %q", html)
	}
}

func TestBuildTextTranslationEqualShowsSingleCopy(t *testing.T) {
	for _, tc := range []struct {
		source      string
		translation string
		marker      string
		want        int
	}{
		{"你好", "你好", "你好", 1},
		{" 你好\n世界 ", "你好\n世界", "你好", 1},
		{"用React开发", "用 React 开发", "用 React 开发", 1},
		{repeatLines("这是很长的中文原文。", 8), repeatLines("这是很长的中文原文。", 8), "这是很长的中文原文。", 8},
	} {
		html := BuildTextTranslation(tc.source, tc.translation)
		if strings.Contains(html, "<details") || strings.Contains(html, "<p><b>") ||
			strings.Contains(html, "<summary>") {
			t.Fatalf("identical text must not label or fold a duplicate: %q", html)
		}
		if got := strings.Count(html, tc.marker); got != tc.want {
			t.Fatalf("identical text repeated %d times, want %d: %q", got, tc.want, html)
		}
	}
}

func TestBuildTextTranslationTruncatesWithinRichBudget(t *testing.T) {
	html := BuildTextTranslation("short source", strings.Repeat("长", 20000))
	if got := len([]rune(html)); got > maxRichRunes {
		t.Fatalf("rune length = %d, want <= %d", got, maxRichRunes)
	}
	if got := len(html); got > maxRichBytes {
		t.Fatalf("byte length = %d, want <= %d", got, maxRichBytes)
	}
	if !strings.Contains(html, "内容过长，已截断") || !strings.Contains(html, "short source") {
		t.Fatalf("truncated rich output lost notice/source: %q", html[:min(len(html), 200)])
	}
	if !strings.Contains(html, "…") {
		t.Fatalf("truncated rich output has no ellipsis")
	}

	hugeSource := BuildTextTranslation(strings.Repeat("源", 20000), "保留译文")
	if got := len([]rune(hugeSource)); got > maxRichRunes || len(hugeSource) > maxRichBytes {
		t.Fatalf("huge source output over budget: runes=%d bytes=%d", got, len(hugeSource))
	}
	if !strings.Contains(hugeSource, "<p>保留译文</p>") || !strings.Contains(hugeSource, "内容过长，已截断") {
		t.Fatalf("huge source truncated the visible translation: %q", hugeSource[:min(len(hugeSource), 200)])
	}
	if !strings.Contains(hugeSource, "<details><summary>原文（中文）</summary>") {
		t.Fatalf("huge Chinese source lost its folded language summary: %q", hugeSource[:min(len(hugeSource), 200)])
	}
}

// A long note tweet with a translated body must still render the 译文 block
// with every translated paragraph ahead of the original, rather than dropping
// the translation or showing only the English source.
func TestBuildWithLongTweetShowsTranslatedBlock(t *testing.T) {
	var translated []string
	for _, marker := range []string{"甲段中文译文", "乙段中文译文", "丙段中文译文", "丁段中文译文", "戊段中文译文"} {
		translated = append(translated, marker+strings.Repeat("内容", 120))
	}
	translation := strings.Join(translated, "\n\n")
	tweet := &model.Tweet{
		ID: "2134579887985905840", Text: strings.Repeat("Long English note source. ", 130),
		Translation: translation, Lang: "en",
		Author: model.Author{Name: "Alice", ScreenName: "alice"},
	}
	html := BuildWith(tweet, Options{})
	labelAt := strings.Index(html, "<p><b>译文</b></p>")
	originalLabelAt := strings.Index(html, "<p><b>原文</b></p>")
	if labelAt < 0 || originalLabelAt < 0 || labelAt > originalLabelAt {
		t.Fatalf("translated block missing or after original: label=%d original=%d", labelAt, originalLabelAt)
	}
	if strings.Contains(html, "译文 · 可能不完整") {
		t.Fatalf("unexpected pending label: %s", html[:min(len(html), 200)])
	}
	last := labelAt
	for i, paragraph := range translated {
		at := strings.Index(html, paragraph)
		if at < 0 {
			t.Fatalf("paragraph %d missing from translated block", i+1)
		}
		if at < last || at > originalLabelAt {
			t.Fatalf("paragraph %d out of order: at=%d last=%d original=%d", i+1, at, last, originalLabelAt)
		}
		last = at
	}
}

func TestBuildTextTranslationPlain(t *testing.T) {
	plain := BuildTextTranslationPlain("Hello world", "你好，世界")
	if plain != "译文：你好，世界\n\n原文：Hello world" {
		t.Fatalf("short plain output = %q", plain)
	}
	longSource := repeatLines("This is an English sentence.", 6)
	longPlain := BuildTextTranslationPlain(longSource, "这是译文")
	if !strings.HasPrefix(longPlain, "这是译文\n\n原文（English）：") || !strings.HasSuffix(longPlain, longSource) {
		t.Fatalf("long plain output = %q", longPlain)
	}
	unknownPlain := BuildTextTranslationPlain(repeatLines("123 !!! 🚀", 6), "这是译文")
	if !strings.HasPrefix(unknownPlain, "这是译文\n\n原文：") || strings.Contains(unknownPlain, "（") {
		t.Fatalf("unknown long plain output = %q", unknownPlain)
	}
	same := BuildTextTranslationPlain("你好", "你好")
	if same != "你好" {
		t.Fatalf("identical plain output = %q", same)
	}
	spaced := BuildTextTranslationPlain("用React开发", "译文用Node.js开发")
	if spaced != "译文：译文用 Node.js 开发\n\n原文：用 React 开发" {
		t.Fatalf("spaced plain output = %q", spaced)
	}
	huge := BuildTextTranslationPlain("source", strings.Repeat("长", 6000))
	if got := len([]rune(huge)); got > textTranslationPlainMaxRunes {
		t.Fatalf("plain rune length = %d, want <= %d", got, textTranslationPlainMaxRunes)
	}
	if !strings.Contains(huge, "内容过长，已截断") {
		t.Fatalf("plain truncation missing notice")
	}
}
