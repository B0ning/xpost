package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/trace"
)

type observedWait struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (ctx *observedWait) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Done()
}

func TestResolveArticleSingleflightCancelAndCache(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(fmt.Sprint("absent=", absent), func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/2/status/10001" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"status":{"id":"10001","article":{"id":%q}}}`, cacheTestArticleID)
					return
				}
				if r.URL.Path != "/" {
					http.NotFound(w, r)
					return
				}
				if hits.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				if absent {
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprint(w, `<a href="https://x.com/i/status/10001">carrier</a>`)
			}))
			t.Cleanup(server.Close)
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			svc := newArticleTestService(t, server)
			store := trace.NewStore(4, 100)
			first, second := store.Start(), store.Start()
			leader, cancel := context.WithCancel(store.ToContext(t.Context(), first))
			defer cancel()
			waiter := &observedWait{Context: store.ToContext(t.Context(), second), entered: make(chan struct{})}
			raw := "https://x.com/i/article/" + cacheTestArticleID
			type result struct {
				id  string
				err error
			}
			do := func(ctx context.Context, ch chan<- result) {
				id, err := svc.Resolve(ctx, raw)
				ch <- result{id, err}
			}
			firstDone, secondDone := make(chan result, 1), make(chan result, 1)
			go do(leader, firstDone)
			waitSingleflight(t, started, "article mirror leader")
			go do(waiter, secondDone)
			waitSingleflight(t, waiter.entered, "article waiter joins")
			cancel()
			select {
			case got := <-firstDone:
				if !errors.Is(got.err, context.Canceled) {
					t.Fatalf("canceled leader returned %v", got.err)
				}
			case <-time.After(time.Second):
				t.Fatal("leader did not stop waiting")
			}
			unblock()
			want, wantErr := "10001", error(nil)
			if absent {
				want, wantErr = "", ErrNotFound
			}
			select {
			case got := <-secondDone:
				if got.id != want || !errors.Is(got.err, wantErr) {
					t.Fatalf("shared result = %+v, want %q %v", got, want, wantErr)
				}
			case <-time.After(time.Second):
				t.Fatal("waiting caller did not complete")
			}
			svc.articleMu.Lock()
			left := len(svc.articleFlight)
			svc.articleMu.Unlock()
			if id, err := svc.Resolve(t.Context(), raw); id != want || !errors.Is(err, wantErr) || left != 0 || hits.Load() != 1 {
				t.Fatalf("cache after flight=%q %v mirror requests=%d pending=%d", id, err, hits.Load(), left)
			}
			a, _ := store.Snapshot(first)
			b, _ := store.Snapshot(second)
			var joined string
			for _, event := range b {
				if strings.Contains(event.Detail, "outcome=join") {
					_, rest, _ := strings.Cut(event.Detail, "operation_id=")
					joined, _, _ = strings.Cut(rest, " ")
				}
				if strings.Contains(event.Detail, first) || strings.Contains(event.Detail, raw) {
					t.Fatal("join trace leaked another report number or a URL")
				}
			}
			if joined == "" {
				t.Fatal("no join operation reference")
			}
			for _, event := range a {
				if event.Stage == "upstream-attempt" && strings.HasSuffix(event.Detail, "service_operation_id="+joined) {
					return
				}
			}
			t.Fatalf("join operation %s did not identify actual work", joined)
		})
	}
}
