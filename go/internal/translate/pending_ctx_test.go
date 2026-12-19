package translate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newBlockingTranslator(t *testing.T) (*Translator, <-chan struct{}, func(), *atomic.Int32) {
	t.Helper()
	started := make(chan struct{}, 8)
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
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"这是翻译挂起测试的中文译文"}}]}`))
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	return New(Config{
		Base: server.URL, Key: "k", Model: "m",
		Timeout: 2 * time.Second, Client: server.Client(),
	}), started, unblock, &calls
}

func waitTranslateStart(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not start", label)
	}
}

func TestTranslatePendingLeaderCancelStillServesWaiters(t *testing.T) {
	translator, started, unblock, calls := newBlockingTranslator(t)
	const source = "Pending translation source sentence for singleflight."
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := translator.Translate(leaderCtx, source)
		leaderDone <- err
	}()
	waitTranslateStart(t, started, "translate leader")
	cancelLeader()
	select {
	case err := <-leaderDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled translate leader err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled translate leader did not return")
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelShort()
	if _, err := translator.Translate(shortCtx, source); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short translate waiter err = %v, want context.DeadlineExceeded", err)
	}

	type result struct {
		text string
		err  error
	}
	waiterDone := make(chan result, 1)
	go func() {
		text, err := translator.Translate(context.Background(), source)
		waiterDone <- result{text: text, err: err}
	}()
	unblock()
	select {
	case got := <-waiterDone:
		if got.err != nil || got.text != "这是翻译挂起测试的中文译文" {
			t.Fatalf("translate waiter = %q, err=%v", got.text, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("translate waiter did not finish")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("translation HTTP calls = %d, want 1", got)
	}
	translator.mu.Lock()
	pending := len(translator.pending)
	translator.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending translate calls left behind: %d", pending)
	}
	if text, err := translator.Translate(context.Background(), source); err != nil || text != "这是翻译挂起测试的中文译文" {
		t.Fatalf("cached translate = %q, err=%v", text, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("cache hit made extra HTTP call: %d", got)
	}
}

func TestTranslatePendingWaiterCancelDoesNotCancelLeader(t *testing.T) {
	translator, started, unblock, calls := newBlockingTranslator(t)
	const source = "Second pending translation source."
	type result struct {
		text string
		err  error
	}
	leaderDone := make(chan result, 1)
	go func() {
		text, err := translator.Translate(context.Background(), source)
		leaderDone <- result{text: text, err: err}
	}()
	waitTranslateStart(t, started, "translate leader")

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := translator.Translate(waiterCtx, source)
		waiterDone <- err
	}()
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled translate waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled translate waiter did not return")
	}
	unblock()
	select {
	case got := <-leaderDone:
		if got.err != nil || got.text != "这是翻译挂起测试的中文译文" {
			t.Fatalf("translate leader = %q, err=%v", got.text, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("translate leader did not finish after waiter cancel")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("translation HTTP calls = %d, want 1", got)
	}
}

func TestTranslatePendingOperationIsBounded(t *testing.T) {
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	translator := New(Config{
		Base: server.URL, Key: "k", Model: "m",
		Timeout: 40 * time.Millisecond, Client: server.Client(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := translator.Translate(ctx, "Bounded translation operation.")
		done <- err
	}()
	waitTranslateStart(t, started, "bounded translate")
	select {
	case err := <-done:
		if err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("bounded translation err = %v, want timeout", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("translation operation was not bounded by config timeout")
	}
	translator.mu.Lock()
	pending := len(translator.pending)
	translator.mu.Unlock()
	if pending != 0 {
		t.Fatalf("bounded translation left pending state: %d", pending)
	}
}
