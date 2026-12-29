package service

import (
	"strings"
	"testing"

	"xpost/internal/model"
	"xpost/internal/rich"
)

func translatedTweet() *model.Tweet {
	return &model.Tweet{
		ID: "1", Text: "hello world", Translation: "你好世界", Lang: "en",
		Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Parent: &model.Tweet{ID: "2", Text: "parent post", Translation: "父帖译文", Lang: "en"},
		Quote: &model.Tweet{
			ID: "3", Text: "quoted post", Translation: "引用译文", Lang: "en",
			Quote: &model.Tweet{ID: "4", Text: "nested quote", Translation: "深层引用译文", Lang: "en"},
		},
	}
}

func TestPresentTranslationOnlyDropsOriginalAndLabels(t *testing.T) {
	svc := New(Config{})
	source := translatedTweet()
	view := model.View{TranslationOnly: true}
	projected := svc.Present(source, view)

	if projected.Text != "你好世界" || projected.Translation != "" {
		t.Fatalf("main = %q / %q", projected.Text, projected.Translation)
	}
	if projected.Parent.Text != "父帖译文" || projected.Quote.Text != "引用译文" ||
		projected.Quote.Quote.Text != "深层引用译文" {
		t.Fatalf("nested projection = %#v", projected)
	}
	// The cached tweet keeps every field for the next reader.
	if source.Text != "hello world" || source.Translation != "你好世界" ||
		source.Parent.Text != "parent post" || source.Parent.Translation != "父帖译文" {
		t.Fatalf("source mutated: %#v", source)
	}
	if projected == source || projected.Parent == source.Parent || projected.Quote == source.Quote {
		t.Fatal("projection must not share nodes with the cached tweet")
	}

	html := rich.BuildWith(projected, rich.Options{})
	if !strings.Contains(html, "你好世界") {
		t.Fatalf("rich projection lost the translation: %s", html)
	}
	for _, unwanted := range []string{"原文", "hello world", "quoted post", "parent post"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("rich projection kept %q: %s", unwanted, html)
		}
	}
}

func TestPresentTranslationOnlyKeepsEqualTranslation(t *testing.T) {
	svc := New(Config{})
	source := &model.Tweet{
		ID: "1", Text: "OpenAI", Translation: "OpenAI", Lang: "en",
		Author: model.Author{Name: "Sam", ScreenName: "sama"},
		Quote:  &model.Tweet{ID: "2", Text: "Claude Opus", Translation: "Claude Opus", Lang: "en"},
	}
	projected := svc.Present(source, model.View{TranslationOnly: true})
	if projected.Text != "OpenAI" {
		t.Fatalf("equal translation projection = %q, want original", projected.Text)
	}
	if projected.Quote.Text != "Claude Opus" {
		t.Fatalf("equal quote translation projection = %q, want original", projected.Quote.Text)
	}
	if projected.Translation != "" || source.Text != "OpenAI" || source.Translation != "OpenAI" {
		t.Fatalf("projection mutated fields: projected=%#v source=%#v", projected, source)
	}
	// An empty translation for a foreign post still shows the explicit notice.
	missing := &model.Tweet{
		ID: "3", Text: "OpenAI", Lang: "en",
		Author: model.Author{Name: "Sam", ScreenName: "sama"},
	}
	if got := svc.Present(missing, model.View{TranslationOnly: true}); got.Text != model.TranslationUnavailable {
		t.Fatalf("missing translation projection = %q, want unavailable", got.Text)
	}
}

func TestPresentTranslationOnlyFallsBackExplicitly(t *testing.T) {
	svc := New(Config{})
	tweet := &model.Tweet{
		ID: "1", Text: "no translation yet", Lang: "en",
		Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Quote:  &model.Tweet{ID: "2", Text: "this quote is in English", Lang: "en"},
		Parent: &model.Tweet{ID: "3", Text: "这是中文内容", Lang: "zh"},
	}
	projected := svc.Present(tweet, model.View{TranslationOnly: true})
	if projected.Text != model.TranslationUnavailable {
		t.Fatalf("foreign body = %q", projected.Text)
	}
	if projected.Quote.Text != model.TranslationUnavailable {
		t.Fatalf("foreign quote = %q", projected.Quote.Text)
	}
	if projected.Parent.Text != "这是中文内容" {
		t.Fatalf("Chinese source changed: %q", projected.Parent.Text)
	}
	html := rich.BuildWith(projected, rich.Options{})
	if !strings.Contains(html, model.TranslationUnavailable) {
		t.Fatalf("rich projection hides the unavailable notice: %s", html)
	}
	for _, unwanted := range []string{"no translation yet", "原文"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("rich projection kept %q: %s", unwanted, html)
		}
	}
}

func TestPresentTranslationOnlyAppliesThreadView(t *testing.T) {
	svc := New(Config{})
	projected := svc.Present(translatedTweet(), model.View{NoFather: true, NoSon: true, TranslationOnly: true})
	if projected.Parent != nil || projected.Quote != nil || projected.QuoteOmitted != 0 {
		t.Fatalf("thread not pruned: %#v", projected)
	}
}

func TestPresentStandaloneProjection(t *testing.T) {
	svc := New(Config{})
	source := &model.Tweet{
		ID: "1", Text: " \n", Lang: "en", Replies: 22, Translation: model.TranslationUnavailable,
		Media: []model.Media{{Type: "photo", URL: "https://pbs.twimg.com/photo.jpg"}},
	}
	projected := svc.Present(source, model.View{TranslationOnly: true})
	if !projected.Standalone || projected.Text != "" || projected.Translation != "" {
		t.Fatalf("photo-only view = standalone %v, text %q, translation %q", projected.Standalone, projected.Text, projected.Translation)
	}
	plain := svc.Present(source, model.View{})
	if !plain.Standalone || source.Standalone || source.Translation != model.TranslationUnavailable {
		t.Fatal("projecting the source changed the cached tweet")
	}
	captioned := *source
	captioned.Text, captioned.Translation = "A real caption", ""
	if got := svc.Present(&captioned, model.View{TranslationOnly: true}); got.Text != model.TranslationUnavailable {
		t.Fatalf("missing translation for a real caption = %q", got.Text)
	}
	captioned.Quote = &model.Tweet{ID: "2"}
	captioned.QuoteOmitted = 1
	for _, translationOnly := range []bool{false, true} {
		view := model.View{NoSon: true, TranslationOnly: translationOnly}
		if got := svc.Present(&captioned, view); got.Standalone || got.Quote != nil || got.QuoteOmitted != 0 {
			t.Fatalf("hidden quote recategorized source: %#v", got)
		}
	}
	if captioned.Quote == nil || captioned.QuoteOmitted != 1 {
		t.Fatal("projection removed source context")
	}
}

func TestPresentArticleTranslationProjection(t *testing.T) {
	svc := New(Config{})
	tweet := &model.Tweet{
		ID: "1", Text: "long read", Lang: "en",
		Article: &model.Article{
			Title: "English title", PreviewText: "english preview",
			Body: []model.ArticleBlock{
				{Type: "p", Text: "hello"},
				{Type: "p", Text: "中文段落"},
				{Type: "heading", Text: "Heading"},
			},
			Translation: []model.ArticleBlock{
				{Type: "p", Text: "你好"},
				{Type: "p", Text: "中文段落"},
				{Type: "heading", Text: "标题"},
			},
			TranslatedTitle: "中文标题",
		},
	}
	projected := svc.Present(tweet, model.View{TranslationOnly: true})
	article := projected.Article
	if article.Title != "中文标题" || article.TranslatedTitle != "" {
		t.Fatalf("title = %q / %q", article.Title, article.TranslatedTitle)
	}
	if len(article.Body) != 3 || article.Body[0].Text != "你好" ||
		article.Body[1].Text != "中文段落" || article.Body[2].Text != "标题" {
		t.Fatalf("body = %#v", article.Body)
	}
	if len(article.Translation) != 0 || article.PreviewText != "" {
		t.Fatalf("translation fields survived: %#v", article)
	}
	if tweet.Article.Title != "English title" || len(tweet.Article.Translation) != 3 {
		t.Fatalf("cache mutated: %#v", tweet.Article)
	}

	html := rich.BuildArticleOnly(projected, rich.Options{})
	for _, want := range []string{"中文标题", "你好", "中文段落", "标题"} {
		if !strings.Contains(html, want) {
			t.Fatalf("article projection lost %q: %s", want, html)
		}
	}
	for _, unwanted := range []string{"English title", "hello"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("article projection kept %q: %s", unwanted, html)
		}
	}
}

func TestPresentArticleWithoutTranslationIsExplicit(t *testing.T) {
	svc := New(Config{})
	tweet := &model.Tweet{
		ID: "1", Text: "", Lang: "en",
		Article: &model.Article{
			Title: "English title",
			Body: []model.ArticleBlock{
				{Type: "p", Text: "hello"},
				{Type: "p", Text: "中文段落"},
			},
			TranslationState: model.ArticleTranslationPartial,
			Translation: []model.ArticleBlock{
				{Type: "p", Text: model.TranslationUnavailable},
				{Type: "p", Text: "中文段落"},
			},
		},
	}
	projected := svc.Present(tweet, model.View{TranslationOnly: true})
	if projected.Article.Title != model.TranslationUnavailable {
		t.Fatalf("title = %q", projected.Article.Title)
	}
	if projected.Article.Body[0].Text != model.TranslationUnavailable {
		t.Fatalf("foreign block = %q", projected.Article.Body[0].Text)
	}
	if projected.Article.Body[1].Text != "中文段落" {
		t.Fatalf("Chinese block = %q", projected.Article.Body[1].Text)
	}

	preview := &model.Tweet{Article: &model.Article{Title: "Title", PreviewText: "preview only"}}
	projected = svc.Present(preview, model.View{TranslationOnly: true})
	if projected.Article.Title != model.TranslationUnavailable || projected.Article.PreviewText != model.TranslationUnavailable {
		t.Fatalf("preview projection = %#v", projected.Article)
	}
}
