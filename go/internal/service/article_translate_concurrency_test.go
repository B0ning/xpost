package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/translate"
)

func newHTTPTranslatorService(t *testing.T, handler http.HandlerFunc) *Service {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return New(Config{Translator: translate.New(translate.Config{
		Base: server.URL, Key: "k", Model: "m",
		Timeout: 10 * time.Second, Client: server.Client(),
	})})
}

func writeTranslationResponse(w http.ResponseWriter, text string) {
	w.Header().Set("content-type", "application/json")
	body, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"content": text}}},
	})
	_, _ = w.Write(body)
}

func waitSignal(t *testing.T, ch <-chan string, label string) string {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not start", label)
		return ""
	}
}

func TestTranslateArticleDifferentArticlesProceedInParallel(t *testing.T) {
	started := make(chan string, 8)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		text := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				text = message.Content
			}
		}
		started <- text
		<-release
		writeTranslationResponse(w, "这是并行完成的中文译文")
	})
	t.Cleanup(unblock)

	articleA := &model.Article{
		ID:   "parallel-a",
		Body: []model.ArticleBlock{{Type: "p", Text: "Alpha source paragraph for parallel translation."}},
	}
	articleB := &model.Article{
		ID:   "parallel-b",
		Body: []model.ArticleBlock{{Type: "p", Text: "Beta source paragraph for parallel translation."}},
	}
	doneA := make(chan struct{})
	go func() {
		svc.TranslateArticle(context.Background(), articleA)
		close(doneA)
	}()
	first := waitSignal(t, started, "first article translation")

	doneB := make(chan struct{})
	go func() {
		svc.TranslateArticle(context.Background(), articleB)
		close(doneB)
	}()
	second := waitSignal(t, started, "second article translation while first is blocked")
	if first == second {
		t.Fatalf("both articles sent the same source text %q", first)
	}

	unblock()
	for name, done := range map[string]chan struct{}{"first": doneA, "second": doneB} {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s article translation did not finish", name)
		}
	}
	for name, article := range map[string]*model.Article{"first": articleA, "second": articleB} {
		if len(article.Translation) != 1 || article.Translation[0].Text != "这是并行完成的中文译文" {
			t.Fatalf("%s article translation = %#v", name, article.Translation)
		}
	}
}

func TestTranslateArticleConcurrentSameArticleUsesOneTranslation(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 8)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		writeTranslationResponse(w, "这是单飞完成的中文译文")
	})
	t.Cleanup(unblock)

	article := &model.Article{
		ID:   "same-concurrent",
		Body: []model.ArticleBlock{{Type: "p", Text: "Concurrent callers share one translation."}},
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			svc.TranslateArticle(context.Background(), article)
		}()
	}
	close(start)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("same-article translation did not start")
	}
	unblock()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent same-article callers did not finish")
	}
	if calls.Load() != 1 {
		t.Fatalf("translation requests = %d, want 1", calls.Load())
	}
	if len(article.Translation) != 1 || article.Translation[0].Text != "这是单飞完成的中文译文" {
		t.Fatalf("article translation = %#v", article.Translation)
	}
}

func TestTranslateArticleWaiterHonorsContextCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		writeTranslationResponse(w, "这是取消等待测试的中文译文")
	})
	t.Cleanup(unblock)

	article := &model.Article{
		ID:   "cancel-waiter",
		Body: []model.ArticleBlock{{Type: "p", Text: "A blocked translation should not trap waiting callers."}},
	}
	leaderDone := make(chan struct{})
	go func() {
		svc.TranslateArticle(context.Background(), article)
		close(leaderDone)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("leader translation did not start")
	}

	waiterCtx, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan struct{})
	go func() {
		svc.TranslateArticle(waiterCtx, article)
		close(waiterDone)
	}()
	cancel()
	select {
	case <-waiterDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled waiter stayed blocked on the same article")
	}

	unblock()
	select {
	case <-leaderDone:
	case <-time.After(3 * time.Second):
		t.Fatal("leader translation did not finish")
	}
	if len(article.Translation) != 1 || article.Translation[0].Text != "这是取消等待测试的中文译文" {
		t.Fatalf("article translation = %#v", article.Translation)
	}
}

func TestTranslateArticleCompletedWithoutTranslatedTitleStopsRetrying(t *testing.T) {
	for _, tc := range []struct {
		name   string
		title  string
		source string
	}{
		{"no title", "", "English body without a title needs one translation."},
		{"Chinese title", "中文标题", "English body behind a Chinese title needs one translation."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writeTranslationResponse(w, "这是完整的中文译文结果")
			})
			article := &model.Article{
				Title: tc.title,
				Body:  []model.ArticleBlock{{Type: "p", Text: tc.source}},
			}
			ctx := context.Background()
			svc.TranslateArticle(ctx, article)
			if calls.Load() != 1 {
				t.Fatalf("first call translation requests = %d, want 1", calls.Load())
			}
			if len(article.Translation) != 1 || article.Translation[0].Text != "这是完整的中文译文结果" {
				t.Fatalf("translation = %#v", article.Translation)
			}
			if article.TranslatedTitle != "" {
				t.Fatalf("unexpected translated title %q", article.TranslatedTitle)
			}
			first := article.Translation
			firstItem := &first[0]
			svc.TranslateArticle(ctx, article)
			if calls.Load() != 1 {
				t.Fatalf("second call translation requests = %d, want 1", calls.Load())
			}
			if len(article.Translation) != 1 || &article.Translation[0] != firstItem {
				t.Fatal("second call re-ran translation for a completed article")
			}
		})
	}
}

func TestTranslateArticleWithinBudgetAppliesFallbackAndStopsBackground(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 8)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		writeTranslationResponse(w, "这是预算测试的中文译文")
	})
	t.Cleanup(unblock)

	article := &model.Article{
		ID: "budget-fallback",
		Body: []model.ArticleBlock{
			{Type: "p", Text: "Budget block one."},
			{Type: "p", Text: "Budget block two."},
			{Type: "p", Text: "Budget block three."},
			{Type: "p", Text: "Budget block four."},
		},
	}
	const budget = 80 * time.Millisecond
	startedAt := time.Now()
	svc.TranslateArticleWithin(context.Background(), article, budget)
	if elapsed := time.Since(startedAt); elapsed > 2*time.Second {
		t.Fatalf("budgeted article translation took %v, want near %v", elapsed, budget)
	}
	if len(article.Translation) != len(article.Body) {
		t.Fatalf("budget fallback translation length = %d, want %d", len(article.Translation), len(article.Body))
	}
	for index, block := range article.Translation {
		if block.Text != article.Body[index].Text {
			t.Fatalf("budget fallback block %d = %q, want source %q", index, block.Text, article.Body[index].Text)
		}
	}
	for range 3 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("initial article translation request did not start")
		}
	}
	deadline := time.Now().Add(time.Second)
	for {
		svc.translateMu.Lock()
		left := len(svc.translateCalls)
		svc.translateMu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("article translation flight stayed open after budget: %d", left)
		}
		time.Sleep(5 * time.Millisecond)
	}

	unblock()
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got != 3 {
		t.Fatalf("translation requests after budget = %d, want only the 3 in-flight slots (no new block)", got)
	}
}

func TestTranslateArticleWithinBudgetWaitingOnSharedFlightAppliesFallback(t *testing.T) {
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		writeTranslationResponse(w, "这是共享翻译的中文译文")
	})
	t.Cleanup(unblock)

	leader := &model.Article{ID: "budget-wait", Body: []model.ArticleBlock{{Type: "p", Text: "Shared translation source."}}}
	leaderDone := make(chan struct{})
	go func() {
		svc.TranslateArticle(context.Background(), leader)
		close(leaderDone)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("shared article translation did not start")
	}

	waiter := &model.Article{ID: leader.ID, Body: append([]model.ArticleBlock(nil), leader.Body...)}
	svc.TranslateArticleWithin(context.Background(), waiter, 50*time.Millisecond)
	if len(waiter.Translation) != len(waiter.Body) || waiter.Translation[0].Text != leader.Body[0].Text {
		t.Fatalf("waiter budget fallback = %#v, want source blocks", waiter.Translation)
	}

	unblock()
	select {
	case <-leaderDone:
	case <-time.After(3 * time.Second):
		t.Fatal("leader did not finish after waiter budget")
	}
	if len(leader.Translation) != 1 || leader.Translation[0].Text != "这是共享翻译的中文译文" {
		t.Fatalf("leader translation = %#v", leader.Translation)
	}
}

func TestTranslateArticleCloneReusesCompletedTranslation(t *testing.T) {
	var calls atomic.Int32
	svc := newHTTPTranslatorService(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeTranslationResponse(w, "这是克隆复用的中文译文")
	})
	source := []model.ArticleBlock{{Type: "p", Text: "A cloned Full response should reuse the completed article translation."}}
	article := &model.Article{ID: "clone-article", Body: source}
	svc.TranslateArticle(context.Background(), article)
	if calls.Load() != 1 {
		t.Fatalf("first call translation requests = %d, want 1", calls.Load())
	}
	key := articleTranslateKeyFor(article)
	svc.translateMu.Lock()
	_, stored := svc.translateResults[key]
	svc.translateMu.Unlock()
	if !stored {
		t.Fatal("completed article translation was not stored for cloned Full responses")
	}

	clone := &model.Article{
		ID:    article.ID,
		Title: article.Title,
		Body:  append([]model.ArticleBlock(nil), source...),
	}
	svc.TranslateArticle(context.Background(), clone)
	if calls.Load() != 1 {
		t.Fatalf("clone translation requests = %d, want cached result", calls.Load())
	}
	if len(clone.Translation) != 1 || clone.Translation[0].Text != "这是克隆复用的中文译文" {
		t.Fatalf("clone translation = %#v", clone.Translation)
	}
}
