package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

func waitSingleflight(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not start", label)
	}
}

type blockingBaseCase struct {
	svc     *Service
	started chan struct{}
	unblock func()
	hits    *atomic.Int32
}

func newBlockingBaseCase(t *testing.T, id string) *blockingBaseCase {
	t.Helper()
	started := make(chan struct{}, 4)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/status/"+id {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"text":"base body","author":{"name":"Base","screen_name":"base"}}}`, id)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	return &blockingBaseCase{
		svc: New(Config{
			Upstream: upstream.New(upstream.Config{
				FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
				Timeout: time.Second, HTTPClient: server.Client(),
			}),
			FullBudget: 5 * time.Second,
		}),
		started: started,
		unblock: unblock,
		hits:    &hits,
	}
}

func TestBaseLeaderCancelDoesNotCancelWaiters(t *testing.T) {
	bc := newBlockingBaseCase(t, "42")
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := bc.svc.Base(leaderCtx, "42")
		leaderDone <- err
	}()
	waitSingleflight(t, bc.started, "base upstream")
	cancelLeader()
	select {
	case err := <-leaderDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled leader err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled leader did not return")
	}

	// The shared operation keeps running: a short waiter times out independently.
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelShort()
	if _, err := bc.svc.Base(shortCtx, "42"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short waiter err = %v, want context.DeadlineExceeded", err)
	}

	type result struct {
		tweet *model.Tweet
		err   error
	}
	waiterDone := make(chan result, 1)
	go func() {
		tweet, err := bc.svc.Base(context.Background(), "42")
		waiterDone <- result{tweet: tweet, err: err}
	}()
	bc.unblock()
	select {
	case got := <-waiterDone:
		if got.err != nil || got.tweet == nil || got.tweet.ID != "42" {
			t.Fatalf("waiter = %#v, err=%v", got.tweet, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiter did not receive shared base result")
	}
	if _, err := bc.svc.Base(context.Background(), "42"); err != nil {
		t.Fatalf("cached base read: %v", err)
	}
	if got := bc.hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	bc.svc.baseMu.Lock()
	left := len(bc.svc.baseFlight)
	bc.svc.baseMu.Unlock()
	if left != 0 {
		t.Fatalf("base flights left open: %d", left)
	}
}

func TestBaseWaiterCancelDoesNotCancelLeader(t *testing.T) {
	bc := newBlockingBaseCase(t, "43")
	type result struct {
		tweet *model.Tweet
		err   error
	}
	leaderDone := make(chan result, 1)
	go func() {
		tweet, err := bc.svc.Base(context.Background(), "43")
		leaderDone <- result{tweet: tweet, err: err}
	}()
	waitSingleflight(t, bc.started, "base leader")

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := bc.svc.Base(waiterCtx, "43")
		waiterDone <- err
	}()
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	bc.unblock()
	select {
	case got := <-leaderDone:
		if got.err != nil || got.tweet == nil || got.tweet.ID != "43" {
			t.Fatalf("leader = %#v, err=%v", got.tweet, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("leader did not complete after waiter cancellation")
	}
	if got := bc.hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
}

func TestInvalidateProtectsReplacementBaseFlight(t *testing.T) {
	svc := New(Config{})
	id := "invalidate-base"
	oldDone := make(chan struct{})
	oldCtx, cancelOld := context.WithCancel(context.Background())
	oldCanceled := make(chan struct{})
	old := &baseCall{operation: operation{done: oldDone, cancel: func() {
		cancelOld()
		close(oldCanceled)
	}}}
	svc.baseMu.Lock()
	svc.baseFlight[id] = old
	svc.baseMu.Unlock()

	svc.Invalidate(id)
	select {
	case <-oldCanceled:
	case <-time.After(time.Second):
		t.Fatal("Invalidate did not cancel the base flight")
	}
	if oldCtx.Err() == nil {
		t.Fatal("Invalidate did not cancel the base operation context")
	}

	new := &baseCall{operation: operation{done: make(chan struct{})}}
	svc.baseMu.Lock()
	svc.baseFlight[id] = new
	svc.baseMu.Unlock()
	oldTweet := &model.Tweet{ID: id, Text: "old"}
	svc.finishBase(id, old, oldTweet, nil)
	select {
	case <-old.done:
	case <-time.After(time.Second):
		t.Fatal("removed base flight did not finish")
	}
	svc.baseMu.Lock()
	_, cached := svc.base.entries[id]
	current := svc.baseFlight[id]
	svc.baseMu.Unlock()
	if cached || current != new {
		t.Fatalf("old base completion changed replacement state: cached=%t current=%p want=%p", cached, current, new)
	}

	newTweet := &model.Tweet{ID: id, Text: "new"}
	svc.finishBase(id, new, newTweet, nil)
	got, err := svc.Base(context.Background(), id)
	if err != nil || got == nil || got.Text != "new" {
		t.Fatalf("replacement base result = %#v, err=%v", got, err)
	}
}

func TestInvalidateProtectsReplacementFullFlight(t *testing.T) {
	svc := New(Config{})
	id := "invalidate-full"
	key := fullKey{id: id}
	oldDone := make(chan struct{})
	oldCtx, cancelOld := context.WithCancel(context.Background())
	oldCanceled := make(chan struct{})
	old := &fullCall{operation: operation{done: oldDone, cancel: func() {
		cancelOld()
		close(oldCanceled)
	}}}
	svc.fullMu.Lock()
	svc.fullFlight[key] = old
	svc.fullMu.Unlock()

	svc.Invalidate(id)
	select {
	case <-oldCanceled:
	case <-time.After(time.Second):
		t.Fatal("Invalidate did not cancel the full flight")
	}
	if oldCtx.Err() == nil {
		t.Fatal("Invalidate did not cancel the full operation context")
	}

	new := &fullCall{operation: operation{done: make(chan struct{})}}
	svc.fullMu.Lock()
	svc.fullFlight[key] = new
	svc.fullMu.Unlock()
	oldTweet := &model.Tweet{ID: id, Text: "old"}
	svc.finishFull(key, old, oldTweet, false, nil)
	select {
	case <-old.done:
	case <-time.After(time.Second):
		t.Fatal("removed full flight did not finish")
	}
	svc.fullMu.Lock()
	_, cached := svc.fullEntries.entries[key]
	current := svc.fullFlight[key]
	svc.fullMu.Unlock()
	if cached || current != new {
		t.Fatalf("old full completion changed replacement state: cached=%t current=%p want=%p", cached, current, new)
	}

	newTweet := &model.Tweet{ID: id, Text: "new"}
	svc.finishFull(key, new, newTweet, false, nil)
	got := svc.CachedFull(id)
	if got == nil || got.Text != "new" {
		t.Fatalf("replacement full cache = %#v", got)
	}
}

type blockingFullCase struct {
	svc                *Service
	translationStarted chan struct{}
	unblock            func()
	translationCalls   *atomic.Int32
}

func newBlockingFullCase(t *testing.T, id string) *blockingFullCase {
	t.Helper()
	translationStarted := make(chan struct{}, 4)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var translationCalls atomic.Int32
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/status/"+id {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"text":"Slow translation text for singleflight.","lang":"en","author":{"name":"Slow","screen_name":"slow"}}}`, id)
	}))
	t.Cleanup(upstreamServer.Close)
	translationServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		translationCalls.Add(1)
		select {
		case translationStarted <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"这是完整的中文译文"}}]}`)
	}))
	t.Cleanup(translationServer.Close)
	t.Cleanup(unblock)
	return &blockingFullCase{
		svc: New(Config{
			Upstream: upstream.New(upstream.Config{
				FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
				Timeout: time.Second, HTTPClient: upstreamServer.Client(),
			}),
			Translator: translate.New(translate.Config{
				Base: translationServer.URL, Key: "k", Model: "m",
				Timeout: 2 * time.Second, Client: translationServer.Client(),
			}),
			FullBudget: 5 * time.Second,
		}),
		translationStarted: translationStarted,
		unblock:            unblock,
		translationCalls:   &translationCalls,
	}
}

func TestFullCardLeaderCancelDoesNotPolluteLongWaiter(t *testing.T) {
	fc := newBlockingFullCase(t, "100")
	cardCtx, cancelCard := context.WithCancel(context.Background())
	cardDone := make(chan error, 1)
	go func() {
		_, err := fc.svc.Full(cardCtx, "100")
		cardDone <- err
	}()
	waitSingleflight(t, fc.translationStarted, "full translation")
	cancelCard()
	select {
	case err := <-cardDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("card leader err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("card leader did not return after cancellation")
	}

	type result struct {
		tweet *model.Tweet
		err   error
	}
	waiterDone := make(chan result, 1)
	go func() {
		tweet, err := fc.svc.Full(context.Background(), "100")
		waiterDone <- result{tweet: tweet, err: err}
	}()
	fc.unblock()
	select {
	case got := <-waiterDone:
		if got.err != nil || got.tweet == nil || got.tweet.Translation != "这是完整的中文译文" {
			t.Fatalf("long waiter = %#v, err=%v", got.tweet, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("long waiter did not receive full result")
	}
	cached := fc.svc.CachedFull("100")
	if cached == nil || cached.Translation != "这是完整的中文译文" {
		t.Fatalf("full cache = %#v", cached)
	}
	if got := fc.translationCalls.Load(); got != 1 {
		t.Fatalf("translation calls = %d, want 1", got)
	}
	fc.svc.fullMu.Lock()
	left := len(fc.svc.fullFlight)
	fc.svc.fullMu.Unlock()
	if left != 0 {
		t.Fatalf("full flights left open: %d", left)
	}
}

func TestFullWaiterCancelDoesNotCancelLeader(t *testing.T) {
	fc := newBlockingFullCase(t, "101")
	type result struct {
		tweet *model.Tweet
		err   error
	}
	leaderDone := make(chan result, 1)
	go func() {
		tweet, err := fc.svc.Full(context.Background(), "101")
		leaderDone <- result{tweet: tweet, err: err}
	}()
	waitSingleflight(t, fc.translationStarted, "full leader translation")

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := fc.svc.Full(waiterCtx, "101")
		waiterDone <- err
	}()
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled full waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled full waiter did not return")
	}
	fc.unblock()
	select {
	case got := <-leaderDone:
		if got.err != nil || got.tweet == nil || got.tweet.Translation != "这是完整的中文译文" {
			t.Fatalf("full leader = %#v, err=%v", got.tweet, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("full leader did not complete after waiter cancel")
	}
	if got := fc.translationCalls.Load(); got != 1 {
		t.Fatalf("translation calls = %d, want 1", got)
	}
}

func TestArticleTranslationLeaderCancelDoesNotCancelWaiter(t *testing.T) {
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"这是文章翻译等待测试的中文译文"}}]}`)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	svc := New(Config{
		Translator: translate.New(translate.Config{
			Base: server.URL, Key: "k", Model: "m",
			Timeout: 2 * time.Second, Client: server.Client(),
		}),
		FullBudget: 5 * time.Second,
	})
	article := &model.Article{
		ID:   "article-cancel",
		Body: []model.ArticleBlock{{Type: "p", Text: "Article translation should survive leader cancellation."}},
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		svc.TranslateArticle(leaderCtx, article)
		close(leaderDone)
	}()
	waitSingleflight(t, started, "article translation")
	cancelLeader()
	select {
	case <-leaderDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled article translation leader did not return")
	}

	clone := &model.Article{
		ID:   article.ID,
		Body: append([]model.ArticleBlock(nil), article.Body...),
	}
	waiterDone := make(chan struct{})
	go func() {
		svc.TranslateArticle(context.Background(), clone)
		close(waiterDone)
	}()
	unblock()
	select {
	case <-waiterDone:
	case <-time.After(3 * time.Second):
		t.Fatal("article translation waiter did not finish")
	}
	if len(clone.Translation) != 1 || clone.Translation[0].Text != "这是文章翻译等待测试的中文译文" {
		t.Fatalf("clone translation = %#v", clone.Translation)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("translation calls = %d, want 1", got)
	}
	svc.translateMu.Lock()
	left := len(svc.translateCalls)
	svc.translateMu.Unlock()
	if left != 0 {
		t.Fatalf("article translation flights left open: %d", left)
	}
}
