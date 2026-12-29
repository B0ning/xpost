package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/upstream"
)

const cacheTestArticleID = "2129742444761862144"

func newArticleTestService(t *testing.T, server *httptest.Server) *Service {
	t.Helper()
	return New(Config{Upstream: upstream.New(upstream.Config{
		FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
		ArticleMirror: server.URL + "/", Timeout: time.Second,
		HTTPClient: server.Client(),
	})})
}

// A mirror failure is transient: it must not write a negative article cache
// entry, so the next request retries and succeeds. A resolved mapping is then
// cached normally.
func TestResolveArticleTransientMirrorErrorRetries(t *testing.T) {
	var phase atomic.Int32
	var searchHits, mirrorHits, statusHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2/search":
			searchHits.Add(1)
			http.NotFound(w, r)
		case "/":
			mirrorHits.Add(1)
			if phase.Load() == 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `<a href="https://x.com/bob/status/33333">the post</a>`)
		case "/2/status/33333":
			statusHits.Add(1)
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":{"id":"33333","article":{"id":%q}}}`, cacheTestArticleID)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	svc := newArticleTestService(t, server)
	ctx := context.Background()
	raw := "https://x.com/i/article/" + cacheTestArticleID

	if _, err := svc.Resolve(ctx, raw); !errors.Is(err, upstream.ErrFetch) || errors.Is(err, ErrNotFound) {
		t.Fatalf("first resolve err = %v, want upstream.ErrFetch", err)
	}
	svc.articleMu.Lock()
	_, cached := svc.article[cacheTestArticleID]
	svc.articleMu.Unlock()
	if cached {
		t.Fatal("transient mirror error wrote an article cache entry")
	}
	firstMirrorHits := mirrorHits.Load()
	if firstMirrorHits != 1 || statusHits.Load() != 0 {
		t.Fatalf("first attempt mirror=%d status=%d, want 1/0", firstMirrorHits, statusHits.Load())
	}

	phase.Store(1)
	id, err := svc.Resolve(ctx, raw)
	if err != nil || id != "33333" {
		t.Fatalf("retry resolve = %q, err=%v", id, err)
	}
	if mirrorHits.Load() != firstMirrorHits+1 || statusHits.Load() != 1 {
		t.Fatalf("retry hits mirror=%d status=%d, want %d/1", mirrorHits.Load(), statusHits.Load(), firstMirrorHits+1)
	}

	searchBefore, mirrorBefore, statusBefore := searchHits.Load(), mirrorHits.Load(), statusHits.Load()
	id, err = svc.Resolve(ctx, raw)
	if err != nil || id != "33333" {
		t.Fatalf("cached resolve = %q, err=%v", id, err)
	}
	if searchHits.Load() != searchBefore || mirrorHits.Load() != mirrorBefore || statusHits.Load() != statusBefore {
		t.Fatal("successful article mapping missed the 10 minute cache")
	}
}

// A search endpoint fetch failure is also transient and must be retried.
func TestResolveArticleTransientSearchErrorRetries(t *testing.T) {
	var phase atomic.Int32
	var searchHits, mirrorHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2/search":
			searchHits.Add(1)
			if phase.Load() == 0 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"results":[{"id":"777","article":{"id":%q}}]}`, cacheTestArticleID)
		case "/2/status/777":
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":{"id":"777","article":{"id":%q}}}`, cacheTestArticleID)
		case "/":
			mirrorHits.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	svc := newArticleTestService(t, server)
	ctx := context.Background()
	raw := "https://x.com/i/article/" + cacheTestArticleID

	if _, err := svc.Resolve(ctx, raw); !errors.Is(err, upstream.ErrFetch) || errors.Is(err, ErrNotFound) {
		t.Fatalf("first resolve err = %v, want upstream.ErrFetch", err)
	}
	svc.articleMu.Lock()
	_, cached := svc.article[cacheTestArticleID]
	svc.articleMu.Unlock()
	if cached {
		t.Fatal("transient search error wrote an article cache entry")
	}
	firstSearchHits := searchHits.Load()
	if firstSearchHits < 2 || mirrorHits.Load() != 1 {
		t.Fatalf("first attempt search=%d mirror=%d, want 2/1", firstSearchHits, mirrorHits.Load())
	}

	phase.Store(1)
	id, err := svc.Resolve(ctx, raw)
	if err != nil || id != "777" {
		t.Fatalf("retry resolve = %q, err=%v", id, err)
	}
	if searchHits.Load() <= firstSearchHits {
		t.Fatal("retry did not hit the search endpoint again")
	}
}

// A real 404 from both search and mirror is a true not-found and keeps the
// negative cache so repeated requests do not keep hammering upstream.
func TestResolveArticleNotFoundCachesNegative(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2/search", "/":
			hits.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	svc := newArticleTestService(t, server)
	ctx := context.Background()
	raw := "https://x.com/i/article/" + cacheTestArticleID

	if _, err := svc.Resolve(ctx, raw); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first resolve err = %v, want ErrNotFound", err)
	}
	svc.articleMu.Lock()
	entry, cached := svc.article[cacheTestArticleID]
	svc.articleMu.Unlock()
	if !cached || entry.id != "" {
		t.Fatalf("real 404 did not cache a negative entry: %#v cached=%v", entry, cached)
	}
	before := hits.Load()
	if before == 0 {
		t.Fatal("first resolve never hit upstream")
	}
	if _, err := svc.Resolve(ctx, raw); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cached resolve err = %v, want ErrNotFound", err)
	}
	if hits.Load() != before {
		t.Fatalf("negative cache miss: upstream hits %d -> %d", before, hits.Load())
	}
}
