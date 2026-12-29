package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/trace"
)

func TestArticleWorkersBoundLargeShortBlockFanout(t *testing.T) {
	const total = 4096
	blocks := make([]any, total)
	for i := range blocks {
		blocks[i] = map[string]any{"text": fmt.Sprintf("Block %04d", i)}
	}
	article := model.Normalize(map[string]any{"article": map[string]any{
		"id": "12345", "content": map[string]any{"blocks": blocks},
	}}).Article
	started := make(chan struct{}, total)
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
	})
	before := runtime.NumGoroutine()
	done := make(chan struct{})
	go func() {
		svc.TranslateArticleWithin(t.Context(), article, 200*time.Millisecond)
		close(done)
	}()
	for range articleWorkers {
		waitSingleflight(t, started, "article worker starts")
	}
	if diff := runtime.NumGoroutine() - before; diff > 100 {
		t.Errorf("%d goroutines for a bounded article; expected only workers and HTTP goroutines", diff)
	}
	waitSingleflight(t, done, "budgeted article finishes")
	if n := len(article.Translation); n != model.MaxArticleBlocks || article.TranslationState != model.ArticleTranslationPartial || len(started) != 0 {
		t.Fatalf("limited article rendered as state=%s blocks=%d extra attempts=%d", article.TranslationState, n, len(started))
	}
	if text := article.Translation[0].Text; text != model.TranslationUnavailable {
		t.Fatalf("unfinished article slot = %q", text)
	}
}

func TestArticleTranslationTitleAndSummaryAndAcceptedEcho(t *testing.T) {
	var requests atomic.Int32
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Claude Code") {
			writeTranslationResponse(w, "Claude Code")
		} else {
			writeTranslationResponse(w, "这是摘要译文")
		}
	})
	article := &model.Article{ID: "10001", Title: "Claude Code", PreviewText: "A useful article summary."}
	svc.TranslateArticle(t.Context(), article)
	if !ArticleTranslationComplete(article) || requests.Load() != 2 {
		t.Fatalf("title/summary-only article = %+v, requests=%d", article, requests.Load())
	}
	projected := svc.Present(&model.Tweet{Article: article}, model.View{TranslationOnly: true}).Article
	if projected.Title != "Claude Code" || projected.PreviewText != "这是摘要译文" || len(projected.Body) != 0 {
		t.Fatalf("projected summary = %+v", projected)
	}
	block := &model.Article{ID: "10002", Body: []model.ArticleBlock{{Type: "p", Text: "Claude Code"}}}
	svc.TranslateArticle(t.Context(), block)
	if !ArticleTranslationComplete(block) || block.Translation[0].Text != "Claude Code" {
		t.Fatalf("accepted equal block was mistaken for fallback: %+v", block)
	}
}

func TestArticleWithoutProviderReturnsExplicitUnavailable(t *testing.T) {
	svc := New(Config{})
	article := &model.Article{Title: "English title", PreviewText: "English preview"}
	svc.TranslateArticle(t.Context(), article)
	if article.TranslationState != model.ArticleTranslationUnavailable {
		t.Fatalf("article without translator = %+v", article)
	}
	preview := svc.Present(&model.Tweet{Article: article}, model.View{TranslationOnly: true}).Article
	if preview.Title != model.TranslationUnavailable || preview.PreviewText != model.TranslationUnavailable {
		t.Fatalf("translation-only summary retained source: %+v", preview)
	}
	chinese := &model.Article{Title: "中文标题", PreviewText: "中文摘要"}
	svc.TranslateArticle(t.Context(), chinese)
	if !ArticleTranslationComplete(chinese) {
		t.Fatalf("an unchanged valid Chinese summary is not complete: %+v", chinese)
	}
}

func TestArticleWaiterDeadlineKeepsFinishedBlocks(t *testing.T) {
	var allowSlow atomic.Bool
	slowStopped := make(chan struct{}, 1)
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Slow block") && !allowSlow.Load() {
			<-r.Context().Done()
			slowStopped <- struct{}{}
			return
		}
		writeTranslationResponse(w, "这是已完成段落")
	})
	source := []model.ArticleBlock{{Type: "heading", Text: "Fast block"}, {Type: "p", Text: "Slow block"}}
	article := &model.Article{ID: "23456", Body: source}
	svc.TranslateArticleWithin(t.Context(), article, 130*time.Millisecond)
	if article.TranslationState != model.ArticleTranslationPartial || len(article.Translation) != 2 ||
		article.Translation[0].Type != "heading" || article.Translation[0].Text != "这是已完成段落" ||
		article.Translation[1].Text != model.TranslationUnavailable {
		t.Fatalf("did not preserve ordered completed work: %+v", article)
	}
	key := articleTranslateKeyFor(article)
	svc.translateMu.Lock()
	call := svc.translateCalls[key]
	svc.translateMu.Unlock()
	if call != nil {
		waitSingleflight(t, call.done, "old budgeted job stops")
	}
	if _, _, stats := svc.CacheStats(); stats.Items != 0 {
		t.Fatalf("partial result entered the article result cache: %+v", stats)
	}
	waitSingleflight(t, slowStopped, "expired provider request stops")
	allowSlow.Store(true)
	// A text singleflight can still be unwinding even after HTTP observes
	// cancellation. Use a fresh source to exercise a new article attempt.
	updated := append([]model.ArticleBlock(nil), source...)
	updated[1].Text += " updated"
	clone := &model.Article{ID: article.ID, Body: updated}
	svc.TranslateArticleWithin(t.Context(), clone, 200*time.Millisecond)
	if !ArticleTranslationComplete(clone) || clone.Translation[1].Text != "这是已完成段落" {
		t.Fatalf("incomplete work prevented fresh translation: %+v", clone)
	}
}

func TestArticleRevisionCancelsWorkersBeforeDispatchingMore(t *testing.T) {
	oldStarted := make(chan struct{}, 32)
	oldCanceled := make(chan struct{}, 32)
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		oldStarted <- struct{}{}
		<-r.Context().Done()
		oldCanceled <- struct{}{}
	}))
	t.Cleanup(old.Close)
	fresh, _ := serviceProviderServer(t)
	store := serviceProviderStore(t)
	saveServiceProvider(t, store, old.URL, "v1")
	svc := New(Config{Providers: store, FullBudget: 3 * time.Second})
	source := make([]model.ArticleBlock, 9)
	for i := range source {
		source[i] = model.ArticleBlock{Type: "p", Text: fmt.Sprintf("Old revision test paragraph %d.", i)}
	}
	first := &model.Article{ID: "34567", Body: source}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { svc.TranslateArticle(ctx, first); close(done) }()
	for range articleWorkers {
		waitSingleflight(t, oldStarted, "old-revision request")
	}
	saveServiceProvider(t, store, fresh.URL, "v2")
	second := &model.Article{ID: first.ID, Body: source}
	svc.TranslateArticle(ctx, second)
	waitSingleflight(t, done, "old waiter retries")
	for range articleWorkers {
		waitSingleflight(t, oldCanceled, "old request canceled")
	}
	if len(oldStarted) != 0 {
		t.Fatalf("old revision dispatched %d extra requests", len(oldStarted))
	}
	for _, article := range []*model.Article{first, second} {
		if !ArticleTranslationComplete(article) {
			t.Fatalf("v2 did not complete: %+v", article)
		}
		for _, block := range article.Translation {
			if block.Text != "第二版服务中文译文。" {
				t.Fatalf("unexpected old-revision result: %q", block.Text)
			}
		}
	}
}

func TestArticleFullTraceDistinguishesContentLimit(t *testing.T) {
	svc := withStatuses(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":{"id":"1","article":{"id":"10003","content":{"blocks":[{"text":%q}]}}}}`,
			strings.Repeat("界", model.MaxArticleBlockRunes+1))
	})
	store := trace.NewStore(1, 64)
	id := store.Start()
	tweet, partial, err := svc.FullWithPartial(store.ToContext(t.Context(), id), "1")
	if err != nil || !partial || !tweet.Article.ContentLimited {
		t.Fatalf("limited content did not mark Full partial: %+v, %t, %v", tweet, partial, err)
	}
	events, _ := store.Lookup(id)
	if !strings.Contains(string(events), "outcome=partial reason=content_limit") || strings.Contains(string(events), "界") {
		t.Fatalf("unexpected article diagnosis: %s", events)
	}
}
