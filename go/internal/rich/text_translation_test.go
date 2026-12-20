package rich

import (
	"strings"
	"testing"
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
