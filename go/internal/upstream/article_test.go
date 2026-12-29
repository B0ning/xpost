package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// articleMirrorFake serves a search page and a FxTwitter status per post id.
// articleIDs maps a post id to the article id it carries; a post missing from
// the map has no article at all.
type articleMirrorFake struct {
	page       string
	searchBody string
	searchCode int
	articleIDs map[string]string
	statusHits atomic.Int32
	mirrorHits atomic.Int32
}

func (f *articleMirrorFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			f.mirrorHits.Add(1)
			_, _ = w.Write([]byte(f.page))
		case r.URL.Path == "/2/search":
			if f.searchCode != 0 {
				w.WriteHeader(f.searchCode)
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(f.searchBody))
		case strings.HasPrefix(r.URL.Path, "/2/status/"):
			f.statusHits.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/2/status/")
			articleID, ok := f.articleIDs[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"article":{"id":%q}}}`, id, articleID)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (f *articleMirrorFake) client(server *httptest.Server) *Client {
	return New(Config{
		FXBase: server.URL, FXFallback: server.URL, VXBase: server.URL,
		ArticleMirror: server.URL + "/", Timeout: time.Second,
		HTTPClient: server.Client(),
	})
}

const testArticleID = "2129742444761862144"

func TestResolveArticleIDFallsBackToMirror(t *testing.T) {
	fake := &articleMirrorFake{
		searchCode: http.StatusServiceUnavailable,
		page: `<a href="https://x.com/i/status/11111">same post twice</a>
			<a href="https://x.com/i/status/11111">again</a>
			<a href="https://twitter.com/alice/status/22222">mentions it</a>
			<a href="https://x.com/bob/status/33333">the post</a>`,
		articleIDs: map[string]string{"11111": "999", "22222": "999", "33333": testArticleID},
	}
	server := fake.server(t)
	id, err := fake.client(server).ResolveArticleID(context.Background(), testArticleID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if id != "33333" {
		t.Fatalf("resolved %q, want the post carrying the article", id)
	}
	if hits := fake.statusHits.Load(); hits != 3 {
		t.Fatalf("status lookups = %d, want one per unique candidate (3)", hits)
	}
}

func TestResolveArticleIDMirrorMismatch(t *testing.T) {
	fake := &articleMirrorFake{
		searchCode: http.StatusServiceUnavailable,
		page:       `<a href="https://x.com/i/status/11111">mentions it</a><a href="https://x.com/i/status/22222">also</a>`,
		articleIDs: map[string]string{"11111": "999", "22222": "888"},
	}
	server := fake.server(t)
	if _, err := fake.client(server).ResolveArticleID(context.Background(), testArticleID); err == nil {
		t.Fatal("mismatched article ids must not resolve")
	}
}

func TestResolveArticleIDMirrorWithoutCandidates(t *testing.T) {
	fake := &articleMirrorFake{
		searchCode: http.StatusServiceUnavailable,
		page:       `<p>no results for this search</p>`,
	}
	server := fake.server(t)
	if _, err := fake.client(server).ResolveArticleID(context.Background(), testArticleID); err == nil {
		t.Fatal("a page without status links must not resolve")
	}
}

func TestResolveArticleIDSearchWinsOverMirror(t *testing.T) {
	fake := &articleMirrorFake{
		searchBody: `{"results":[{"id":"999","text":"mention ` + testArticleID + `"},
			{"id":"888","article":{"id":"` + testArticleID + `"}},
			{"id":"777","article":{"id":"` + testArticleID + `"}}]}`,
		page:       `<a href="https://x.com/i/status/33333">unused</a>`,
		articleIDs: map[string]string{"999": "11111", "888": "11111", "777": testArticleID, "33333": testArticleID},
	}
	server := fake.server(t)
	id, err := fake.client(server).ResolveArticleID(context.Background(), testArticleID)
	if err != nil || id != "777" {
		t.Fatalf("search result not preferred: id=%q err=%v", id, err)
	}
	if hits := fake.mirrorHits.Load(); hits != 0 {
		t.Fatalf("mirror fetched %d times after a search hit", hits)
	}
	if hits := fake.statusHits.Load(); hits != 3 {
		t.Fatalf("verified %d candidates, want mention, stale metadata, and valid carrier", hits)
	}
}

func TestResolveArticleIDRejectsOversizedMirror(t *testing.T) {
	fake := &articleMirrorFake{
		searchCode: http.StatusServiceUnavailable,
		page:       strings.Repeat("a", articleMirrorBytes+1),
	}
	server := fake.server(t)
	if _, err := fake.client(server).ResolveArticleID(context.Background(), testArticleID); err == nil {
		t.Fatal("a response over the byte cap must not resolve")
	}
}

func TestResolveArticleIDSearchFetchFailureIsFetch(t *testing.T) {
	fake := &articleMirrorFake{
		searchCode: http.StatusForbidden,
		page:       `<p>no results for this search</p>`,
	}
	server := fake.server(t)
	_, err := fake.client(server).ResolveArticleID(context.Background(), testArticleID)
	if !errors.Is(err, ErrFetch) || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrFetch when search fails transiently", err)
	}
}

func TestResolveArticleIDRealNotFoundStaysNotFound(t *testing.T) {
	fake := &articleMirrorFake{
		searchCode: http.StatusNotFound,
		page:       `<p>no results for this search</p>`,
	}
	server := fake.server(t)
	_, err := fake.client(server).ResolveArticleID(context.Background(), testArticleID)
	if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrFetch) {
		t.Fatalf("err = %v, want ErrNotFound for a real 404", err)
	}
}

func TestArticlePostIDs(t *testing.T) {
	page := `
		https://x.com/i/status/12345
		https://twitter.com/i/status/12345
		https://x.com/alice/status/67890
		https://x.com/i/article/2129742444761862144
		https://x.com/alice/status/1234`
	got := articlePostIDs(page)
	want := []string{"12345", "67890"}
	if len(got) != len(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
	}
}

// A mirror redirect may not move the fetch to another host: that would turn the
// trusted domain into an SSRF hop. The refused 302 itself is the last response.
func TestResolveArticleIDRejectsCrossHostRedirect(t *testing.T) {
	var foreignHits atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		_, _ = w.Write([]byte(`<a href="https://x.com/i/status/33333">x</a>`))
	}))
	t.Cleanup(foreign.Close)
	fx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(fx.Close)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreign.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(mirror.Close)
	client := New(Config{
		FXBase: fx.URL, FXFallback: fx.URL, VXBase: fx.URL,
		ArticleMirror: mirror.URL + "/", Timeout: time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	if _, err := client.ResolveArticleID(context.Background(), testArticleID); err == nil {
		t.Fatal("cross-host redirect must not resolve")
	}
	if hits := foreignHits.Load(); hits != 0 {
		t.Fatalf("foreign host was fetched %d times", hits)
	}
}

// Same-host redirects stay inside the configured origin and are followed.
func TestResolveArticleIDFollowsSameHostRedirect(t *testing.T) {
	fx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/2/search":
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/2/status/33333":
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":{"id":"33333","article":{"id":%q}}}`, testArticleID)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fx.Close)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/results?"+r.URL.RawQuery, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`<a href="https://x.com/bob/status/33333">the post</a>`))
	}))
	t.Cleanup(mirror.Close)
	client := New(Config{
		FXBase: fx.URL, FXFallback: fx.URL, VXBase: fx.URL,
		ArticleMirror: mirror.URL + "/", Timeout: time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	id, err := client.ResolveArticleID(context.Background(), testArticleID)
	if err != nil || id != "33333" {
		t.Fatalf("same-host redirect not followed: id=%q err=%v", id, err)
	}
}
