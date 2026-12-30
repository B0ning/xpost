package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/card"
	"xpost/internal/model"
	"xpost/internal/service"
	"xpost/internal/upstream"
)

// observingContext reports when ensureCard enters the shared-flight wait.
type observingContext struct {
	context.Context
	once     sync.Once
	observed chan struct{}
}

func (c *observingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.Context.Done()
}

func TestFinishCardReleasesFairnessBeforeWakingWaiters(t *testing.T) {
	s := &server{
		flights:  map[string]*cardCall{},
		cards:    map[string]*cardEntry{},
		cardFair: newIPConcurrency(cardPerIPLimit),
	}
	release, ok := s.cardFair.acquire("client-a")
	if !ok {
		t.Fatal("initial card fairness slot rejected")
	}
	call := &cardCall{done: make(chan struct{}), releaseFair: release}
	s.flights["123"] = call
	s.finishCard("123", call, s.cards, 4, 1<<20, &cardEntry{image: []byte{1}}, nil, false)
	select {
	case <-call.done:
	case <-time.After(time.Second):
		t.Fatal("card flight did not finish")
	}
	next, ok := s.cardFair.acquire("client-a")
	if !ok {
		t.Fatal("cover waiter saw predecessor fairness token after flight completion")
	}
	next()
}

func TestEnsureCardFlightSurvivesLeaderCancelAndServesWaiters(t *testing.T) {
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var hits atomic.Int32
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/status/200" {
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
		_, _ = io.WriteString(w, `{"status":{"id":"200","text":"主帖正文","lang":"zh","author":{"name":"Alice","screen_name":"alice"}}}`)
	}))
	t.Cleanup(upstreamServer.Close)
	t.Cleanup(unblock)

	fonts := filepath.Join("..", "..", "..", "assets", "fonts")
	renderer := card.New(card.Config{
		FontFile:     filepath.Join(fonts, "PingFangSC-Medium.ttf"),
		SemiboldFile: filepath.Join(fonts, "PingFangSC-Semibold.ttf"),
	})
	tweets := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		FullBudget: 5 * time.Second,
	})
	s := &server{
		cfg:        Config{Cards: renderer, Tweets: tweets, PublicBase: "https://xpost.test"},
		cards:      map[string]*cardEntry{},
		linkPanels: map[string]*cardEntry{},
		flights:    map[string]*cardCall{},
		fails:      map[string]failureEntry{},
		metrics:    &serverMetrics{},
		cardSlots:  make(chan struct{}, cardSlots),
	}
	type cardResult struct {
		entry *cardEntry
		err   error
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan cardResult, 1)
	go func() {
		entry, err := s.ensureCard(leaderCtx, "200", model.View{}, webCard, "")
		leaderDone <- cardResult{entry: entry, err: err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream status fetch did not start")
	}

	waiterCtx := &observingContext{Context: context.Background(), observed: make(chan struct{})}
	waiterDone := make(chan cardResult, 1)
	go func() {
		entry, err := s.ensureCard(waiterCtx, "200", model.View{}, webCard, "")
		waiterDone <- cardResult{entry: entry, err: err}
	}()
	select {
	case <-waiterCtx.observed:
	case <-time.After(3 * time.Second):
		t.Fatal("card waiter did not join the shared flight")
	}

	type tweetResult struct {
		tweet *model.Tweet
		err   error
	}
	fullDone := make(chan tweetResult, 1)
	go func() {
		tweet, err := tweets.Full(context.Background(), "200")
		fullDone <- tweetResult{tweet: tweet, err: err}
	}()

	cancelLeader()
	select {
	case got := <-leaderDone:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("cancelled card leader err = %v, want context.Canceled", got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled card leader did not return")
	}

	unblock()
	select {
	case got := <-waiterDone:
		if got.err != nil || got.entry == nil || len(got.entry.image) == 0 {
			t.Fatalf("card waiter = %#v, err=%v", got.entry, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("card waiter did not receive the card after leader cancel")
	}
	select {
	case got := <-fullDone:
		if got.err != nil || got.tweet == nil || got.tweet.ID != "200" {
			t.Fatalf("full waiter = %#v, err=%v", got.tweet, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("full waiter did not finish")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("status fetches = %d, want 1", got)
	}
	s.cardMu.Lock()
	_, cached := s.cards[cardKey("200", model.View{}, webCard)]
	flights := len(s.flights)
	s.cardMu.Unlock()
	if !cached || flights != 0 {
		t.Fatalf("card cache=%v flights=%d, want cached with no open flights", cached, flights)
	}
}

func TestEnsureCardWaiterCancelDoesNotCancelLeader(t *testing.T) {
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var hits atomic.Int32
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/status/201" {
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
		_, _ = fmt.Fprint(w, `{"status":{"id":"201","text":"主帖正文","lang":"zh","author":{"name":"Alice","screen_name":"alice"}}}`)
	}))
	t.Cleanup(upstreamServer.Close)
	t.Cleanup(unblock)

	fonts := filepath.Join("..", "..", "..", "assets", "fonts")
	renderer := card.New(card.Config{
		FontFile:     filepath.Join(fonts, "PingFangSC-Medium.ttf"),
		SemiboldFile: filepath.Join(fonts, "PingFangSC-Semibold.ttf"),
	})
	tweets := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		FullBudget: 5 * time.Second,
	})
	s := &server{
		cfg:        Config{Cards: renderer, Tweets: tweets, PublicBase: "https://xpost.test"},
		cards:      map[string]*cardEntry{},
		linkPanels: map[string]*cardEntry{},
		flights:    map[string]*cardCall{},
		fails:      map[string]failureEntry{},
		metrics:    &serverMetrics{},
		cardSlots:  make(chan struct{}, cardSlots),
	}
	type cardResult struct {
		entry *cardEntry
		err   error
	}
	leaderDone := make(chan cardResult, 1)
	go func() {
		entry, err := s.ensureCard(context.Background(), "201", model.View{}, webCard, "")
		leaderDone <- cardResult{entry: entry, err: err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream status fetch did not start")
	}

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := s.ensureCard(waiterCtx, "201", model.View{}, webCard, "")
		waiterDone <- err
	}()
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled card waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled card waiter did not return")
	}
	unblock()
	select {
	case got := <-leaderDone:
		if got.err != nil || got.entry == nil || len(got.entry.image) == 0 {
			t.Fatalf("card leader = %#v, err=%v", got.entry, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("card leader did not finish after waiter cancel")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("status fetches = %d, want 1", got)
	}
}
