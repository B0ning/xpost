package service

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/translate"
)

func TestMain(m *testing.M) {
	_ = os.Setenv("ALLOW_PRIVATE_AI_BASE", "1")
	os.Exit(m.Run())
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	return New(Config{Translator: translate.New(translate.Config{
		Base: "http://127.0.0.1:1/v1", Key: "k", Model: "m",
		Timeout: 50 * time.Millisecond,
	})})
}

// A failed translator must leave the article rendered once, not duplicated and
// not half-filled.
func TestTranslateArticleMarksUnavailableWithoutChangingSource(t *testing.T) {
	svc := newTestService(t)
	article := &model.Article{
		Title: "Title",
		Body:  []model.ArticleBlock{{Type: "p", Text: "body"}, {Type: "p", Text: "more"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	svc.TranslateArticle(ctx, article)
	if len(article.Translation) != len(article.Body) {
		t.Fatalf("translation length = %d", len(article.Translation))
	}
	if article.Body[0].Text != "body" || article.Translation[0].Text != model.TranslationUnavailable ||
		article.TranslationState != model.ArticleTranslationUnavailable {
		t.Fatalf("failed translation = %#v", article)
	}
	if article.TranslatedTitle != "" {
		t.Fatalf("failed translation produced a title: %q", article.TranslatedTitle)
	}
}

// Concurrent callers must not race on the article struct (run under -race).
func TestTranslateArticleConcurrent(t *testing.T) {
	svc := newTestService(t)
	article := &model.Article{
		Title: "Title",
		Body:  []model.ArticleBlock{{Type: "p", Text: "a"}, {Type: "p", Text: "b"}},
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			svc.TranslateArticle(ctx, article)
		}()
	}
	wg.Wait()
	if len(article.Translation) != 2 {
		t.Fatalf("translation length = %d", len(article.Translation))
	}
}

func TestTranslateArticleNilAndEmpty(t *testing.T) {
	svc := newTestService(t)
	svc.TranslateArticle(context.Background(), nil)
	svc.TranslateArticle(context.Background(), &model.Article{})
}

// The budget must stop the work and keep the partial result instead of returning
// nothing after the update deadline expires.
func TestTranslateArticleWithinBudget(t *testing.T) {
	svc := newTestService(t)
	article := &model.Article{
		Title: "Title",
		Body:  []model.ArticleBlock{{Type: "p", Text: "a"}, {Type: "p", Text: "b"}},
	}
	start := time.Now()
	svc.TranslateArticleWithin(context.Background(), article, 80*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("budget not applied: %v", elapsed)
	}
	if len(article.Translation) != len(article.Body) {
		t.Fatalf("partial article not published: %d blocks", len(article.Translation))
	}
}
