package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeArticleBlockAndCharacterLimits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		count   int
		text    string
		want    int
		last    int
		limited bool
	}{
		{"exact block count", MaxArticleBlocks, "短文", MaxArticleBlocks, 2, false},
		{"many short blocks", 8192, "短文", MaxArticleBlocks, 2, true},
		{"overlong UTF-8 block", 1, strings.Repeat("界", MaxArticleBlockRunes+1), 1, MaxArticleBlockRunes, true},
		{"total budget", 16, strings.Repeat("界", MaxArticleBlockRunes), 8, MaxArticleBlockRunes, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := make([]any, tc.count)
			for i := range blocks {
				blocks[i] = map[string]any{"type": "p", "text": tc.text}
			}
			article := Normalize(map[string]any{"article": map[string]any{
				"content": map[string]any{"blocks": blocks},
			}}).Article
			if len(article.Body) != tc.want || article.ContentLimited != tc.limited {
				t.Fatalf("body length=%d limited=%t, want %d/%t", len(article.Body), article.ContentLimited, tc.want, tc.limited)
			}
			last := article.Body[len(article.Body)-1].Text
			if !utf8.ValidString(last) || utf8.RuneCountInString(last) != tc.last {
				t.Fatalf("last block has invalid UTF-8 or character boundary: %d runes", utf8.RuneCountInString(last))
			}
		})
	}
}
