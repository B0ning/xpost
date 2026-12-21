package rich

import (
	"strings"
	"testing"

	"xpost/internal/model"
)

func TestBuildTextTranslationStructureAndEscaping(t *testing.T) {
	html := BuildTextTranslation("<b>Hello & bye</b>", "你好 & 再见\n第二行")
	if !strings.Contains(html, "<p>你好 &amp; 再见</p>") || !strings.Contains(html, "<p>第二行</p>") {
		t.Fatalf("translation not rendered safely: %q", html)
	}
	fold := `<details><summary>点击查看原文</summary>`
	visibleAt := strings.Index(html, "你好")
	foldAt := strings.Index(html, fold)
	sourceAt := strings.Index(html, "&lt;b&gt;Hello &amp; bye&lt;/b&gt;")
	if visibleAt < 0 || foldAt < visibleAt || sourceAt < foldAt || !strings.HasSuffix(html, "</details>") {
		t.Fatalf("translation/source order invalid: %q", html)
	}
	for _, forbidden := range []string{"via:", "<footer", "#", "/api/card", "<img"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("plain translation leaked %q: %q", forbidden, html)
		}
	}
}

func TestBuildTextTranslationEqualShowsSingleCopy(t *testing.T) {
	for _, tc := range []struct {
		source      string
		translation string
	}{
		{"你好", "你好"},
		{" 你好\n世界 ", "你好\n世界"},
	} {
		html := BuildTextTranslation(tc.source, tc.translation)
		if strings.Contains(html, "<details") || strings.Contains(html, TextTranslationFoldSummary) {
			t.Fatalf("identical text must not fold a duplicate: %q", html)
		}
		if strings.Count(html, "你好") != 1 {
			t.Fatalf("identical text repeated: %q", html)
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
	if !strings.Contains(plain, "你好，世界") || !strings.Contains(plain, "原文：") || !strings.Contains(plain, "Hello world") {
		t.Fatalf("plain output = %q", plain)
	}
	same := BuildTextTranslationPlain("你好", "你好")
	if same != "你好" {
		t.Fatalf("identical plain output = %q", same)
	}
	huge := BuildTextTranslationPlain("source", strings.Repeat("长", 6000))
	if got := len([]rune(huge)); got > textTranslationPlainMaxRunes {
		t.Fatalf("plain rune length = %d, want <= %d", got, textTranslationPlainMaxRunes)
	}
	if !strings.Contains(huge, "内容过长，已截断") {
		t.Fatalf("plain truncation missing notice")
	}
}
