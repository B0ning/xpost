package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/trace"
	"xpost/internal/upstream"
)

func withStatuses(t *testing.T, cfg Config, handle http.HandlerFunc) *Service {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		handle(w, r)
	}))
	t.Cleanup(server.Close)
	cfg.Upstream = upstream.New(upstream.Config{FXBase: server.URL, FXFallback: server.URL, VXBase: server.URL,
		HTTPClient: server.Client(), VXFallback: time.Hour})
	return New(cfg)
}

func replyJSON(w http.ResponseWriter, id, parent string) {
	_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"text":"正文","replying_to":{"status":%q}}}`, id, parent)
}

func parentIDs(tweet *model.Tweet) string {
	var ids []string
	for ; tweet != nil; tweet = tweet.Parent {
		ids = append(ids, tweet.ID)
	}
	return strings.Join(ids, ",")
}

func TestFullParentDepthIndependentOfPreviouslyOpenedRoot(t *testing.T) {
	for _, order := range [][]string{{"1", "2"}, {"2", "1"}} {
		t.Run(order[0], func(t *testing.T) {
			var hits sync.Map
			svc := withStatuses(t, Config{ParentDepth: 1}, func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.URL.Path, "/2/status/")
				hits.Store(id, true)
				replyJSON(w, id, map[string]string{"1": "2", "2": "3"}[id])
			})
			for _, id := range order {
				tweet, partial, err := svc.FullWithPartial(t.Context(), id)
				want := map[string]string{"1": "1,2", "2": "2,3"}[id]
				if got := parentIDs(tweet); got != want || partial || err != nil {
					t.Fatalf("root %s = %s partial=%t err=%v; want %s", id, got, partial, err, want)
				}
				if id == "1" && order[0] == "1" {
					if _, called := hits.Load("3"); called || svc.CachedFull("2") != nil {
						t.Fatal("traversal exceeded its budget or cached a partial path as root")
					}
				}
			}
		})
	}
}

func TestFullConcurrentParentCycleDoesNotWaitOnAnotherRoot(t *testing.T) {
	var barrier sync.WaitGroup
	barrier.Add(2)
	svc := withStatuses(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/2/status/")
		barrier.Done()
		barrier.Wait()
		replyJSON(w, id, map[string]string{"1": "2", "2": "1"}[id])
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var roots sync.WaitGroup
	for _, id := range []string{"1", "2"} {
		roots.Go(func() {
			tweet, partial, err := svc.FullWithPartial(ctx, id)
			want := map[string]string{"1": "1,2", "2": "2,1"}[id]
			if got := parentIDs(tweet); got != want || partial || err != nil {
				t.Errorf("root %s = %s partial=%t err=%v; want %s", id, got, partial, err, want)
			}
		})
	}
	roots.Wait()
}

func TestFullMixedParentQuoteCycleIsPathSpecific(t *testing.T) {
	svc := withStatuses(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/1") {
			replyJSON(w, "1", "2")
		} else {
			_, _ = io.WriteString(w, `{"status":{"id":"2","text":"父文","quote":{"id":"1","text":"引用"}}}`)
		}
	})
	root, partial, err := svc.FullWithPartial(t.Context(), "1")
	if err != nil || partial || root.Parent == nil || root.Parent.Quote != nil || root.Parent.QuoteOmitted != 1 {
		t.Fatalf("parent linked back to its ancestor: root=%+v partial=%t err=%v", root, partial, err)
	}
	parent, partial, err := svc.FullWithPartial(t.Context(), "2")
	if err != nil || partial || parent.Quote == nil || parent.Quote.ID != "1" {
		t.Fatalf("root view inherited another path's cycle: root=%+v partial=%t err=%v", parent, partial, err)
	}
}

func TestFullNoSonSkipsMissingQuoteIDFallback(t *testing.T) {
	var vxHits atomic.Int32
	svc := withStatuses(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2/status/1":
			_, _ = io.WriteString(w, `{"status":{"id":"1","text":"正文","quote":{"text":"嵌入的引用"}}}`)
		case "/i/status/1":
			vxHits.Add(1)
			_, _ = io.WriteString(w, `{"tweetID":"1","text":"正文","qrt":{"tweetID":"2","text":"引用译名"}}`)
		case "/2/status/2":
			_, _ = io.WriteString(w, `{"status":{"id":"2","text":"完整引用"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	view := model.View{NoSon: true}
	hidden, partial, err := svc.FullWithView(t.Context(), "1", view)
	if err != nil || partial || hidden.Quote != nil || vxHits.Load() != 0 || svc.Present(hidden, view).Standalone {
		t.Fatalf("hidden unknown-ID quote was fetched or changed source context: partial=%t err=%v vx=%d", partial, err, vxHits.Load())
	}
	full, partial, err := svc.FullWithPartial(t.Context(), "1")
	if err != nil || partial || full.Quote == nil || full.Quote.Text != "完整引用" || vxHits.Load() != 1 {
		t.Fatalf("visible quote was not recovered: partial=%t err=%v vx=%d", partial, err, vxHits.Load())
	}
}

func TestQuoteCompletionSharesBaseAndBoundsFreshTails(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	statuses := map[string]string{
		"1": `{"id":"1","text":"正文","quote":{"id":"2","text":"引用"}}`,
		"2": `{"id":"2","text":"引用","quote":{"id":"3","text":"引用","quote":{"id":"4","text":"引用"}}}`,
		"3": `{"id":"3","text":"引用","quote":{"id":"4","text":"引用","quote":{"id":"5","text":"引用"}}}`,
		"6": `{"id":"6","text":"正文","quote":{"id":"6","text":"引用"}}`,
		"7": `{"id":"7","text":"正文","quote":{"id":"8","text":"引用"}}`,
		"8": `{"id":"8","text":"引用","quote":{"id":"7","text":"正文"}}`,
		"9": `{"id":"9","text":"正文","quote":{"id":"2","text":"引用"}}`,
	}
	svc := withStatuses(t, Config{QuoteDepth: 2}, func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/2/status/")
		mu.Lock()
		hits[id]++
		mu.Unlock()
		if status := statuses[id]; status != "" {
			_, _ = io.WriteString(w, `{"status":`+status+`}`)
		} else {
			http.NotFound(w, r)
		}
	})
	store := trace.NewStore(8, 64)
	var group sync.WaitGroup
	for id, want := range map[string]string{"1": "2,3", "6": "", "7": "8", "9": "2,3"} {
		group.Go(func() {
			traceID := store.Start()
			tweet, partial, err := svc.FullWithPartial(store.ToContext(t.Context(), traceID), id)
			if err != nil || partial || tweet.QuoteOmitted == 0 {
				t.Errorf("root %s: partial=%t err=%v tweet=%+v", id, partial, err, tweet)
				return
			}
			var ids []string
			for q := tweet.Quote; q != nil; q = q.Quote {
				ids = append(ids, q.ID)
			}
			if got := strings.Join(ids, ","); got != want {
				t.Errorf("quotes %s = %q, want %q", id, got, want)
			}
			events, _ := store.Lookup(traceID)
			reason := "cycle"
			if id == "1" || id == "9" {
				reason = "depth_limit"
			}
			if !strings.Contains(string(events), "reason="+reason) {
				t.Errorf("root %s trace missing %s: %s", id, reason, events)
			}
		})
	}
	group.Wait()
	mu.Lock()
	defer mu.Unlock()
	if hits["2"] != 1 || hits["3"] != 1 || hits["4"] != 0 || hits["6"] != 1 {
		t.Fatalf("quote lookups did not share Base or exceeded depth: %v", hits)
	}
	base, err := svc.Base(t.Context(), "2")
	if err != nil || base.Quote.Quote.ID != "4" {
		t.Fatalf("original inline continuation was altered: %v %v", base, err)
	}
}

func TestBaseAndFullNestedOwnership(t *testing.T) {
	svc := withStatuses(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/2") {
			_, _ = io.WriteString(w, `{"status":{"id":"2","text":"原引用"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":{"id":"1","text":"正文","quote":{"id":"2","text":"原引用"},
			"media":{"all":[{"type":"video","url":"https://example.invalid/v","formats":[{"container":"mp4","url":"https://example.invalid/a.mp4"}]}]},
			"article":{"id":"10000","content":{"blocks":[{"type":"p","text":"原文"}]}}}}`)
	})
	for _, read := range []func(context.Context, string) (*model.Tweet, error){svc.Base, svc.Full} {
		first, err := read(t.Context(), "1")
		if err != nil {
			t.Fatal(err)
		}
		first.Media[0].Qualities[0].URL = "changed"
		first.Quote.Text = "changed"
		first.Article.Body[0].Text = "changed"
		second, err := read(t.Context(), "1")
		if err != nil || second.Media[0].Qualities[0].URL != "https://example.invalid/a.mp4" ||
			second.Quote.Text != "原引用" || second.Article.Body[0].Text != "原文" {
			t.Fatalf("caller mutation crossed cache boundary: %v err=%v", second, err)
		}
	}
}
