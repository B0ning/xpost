package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fxSuccess(text string) string {
	return fmt.Sprintf(`{"status":{"id":"42","text":%q,"author":{"screen_name":"fx"}}}`, text)
}

func vxSuccess(text string) string {
	return fmt.Sprintf(`{"tweetID":"42","text":%q,"user_name":"VX","user_screen_name":"vx"}`, text)
}

func TestFetchStatusHedgesSlowPrimaryToVX(t *testing.T) {
	primaryCanceled := make(chan struct{})
	var cancelOnce sync.Once
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		cancelOnce.Do(func() { close(primaryCanceled) })
	}))
	defer primary.Close()
	var vxHits, fallbackHits atomic.Int32
	vx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vxHits.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, vxSuccess("from vx"))
	}))
	defer vx.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, fxSuccess("from fallback"))
	}))
	defer fallback.Close()

	const hedgeDelay = 40 * time.Millisecond
	client := New(Config{
		FXBase: primary.URL, VXBase: vx.URL, FXFallback: fallback.URL,
		Timeout: time.Second, VXFallback: hedgeDelay, Budget: 2 * time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	started := time.Now()
	raw, err := client.FetchStatus(context.Background(), "42")
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("hedged fetch failed: %v", err)
	}
	if got := asText(raw["text"]); got != "from vx" {
		t.Fatalf("text = %q, want from vx", got)
	}
	if elapsed < hedgeDelay-5*time.Millisecond || elapsed > time.Second {
		t.Fatalf("hedge elapsed %v, want bounded near %v", elapsed, hedgeDelay)
	}
	if vxHits.Load() != 1 || fallbackHits.Load() != 0 {
		t.Fatalf("hits vx=%d fallback=%d, want 1/0", vxHits.Load(), fallbackHits.Load())
	}
	select {
	case <-primaryCanceled:
	case <-time.After(time.Second):
		t.Fatal("losing primary request was not canceled")
	}
}

func TestFetchStatusNotFoundDoesNotHedge(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer primary.Close()
	var vxHits, fallbackHits atomic.Int32
	vx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vxHits.Add(1)
		_, _ = io.WriteString(w, vxSuccess("from vx"))
	}))
	defer vx.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		_, _ = io.WriteString(w, fxSuccess("from fallback"))
	}))
	defer fallback.Close()
	client := New(Config{
		FXBase: primary.URL, VXBase: vx.URL, FXFallback: fallback.URL,
		Timeout: time.Second, VXFallback: 10 * time.Millisecond, Budget: time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	raw, err := client.FetchStatus(context.Background(), "42")
	if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrFetch) {
		t.Fatalf("err = %v (raw=%v), want ErrNotFound", err, raw)
	}
	if vxHits.Load() != 0 || fallbackHits.Load() != 0 {
		t.Fatalf("404 triggered hedge: vx=%d fallback=%d", vxHits.Load(), fallbackHits.Load())
	}
}

func TestFetchStatusFailureRacesFallbackAndVX(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer primary.Close()
	fallbackStarted := make(chan struct{})
	fallbackCanceled := make(chan struct{})
	var fallbackStartOnce, fallbackCancelOnce sync.Once
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackStartOnce.Do(func() { close(fallbackStarted) })
		<-r.Context().Done()
		fallbackCancelOnce.Do(func() { close(fallbackCanceled) })
	}))
	defer fallback.Close()
	var vxHits atomic.Int32
	vx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vxHits.Add(1)
		timer := time.NewTimer(60 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, vxSuccess("from vx"))
	}))
	defer vx.Close()

	client := New(Config{
		FXBase: primary.URL, VXBase: vx.URL, FXFallback: fallback.URL,
		// A long hedge delay proves the non-404 failure itself starts the race.
		Timeout: time.Second, VXFallback: 5 * time.Second, Budget: 2 * time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	started := time.Now()
	raw, err := client.FetchStatus(context.Background(), "42")
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("failure race failed: %v", err)
	}
	if got := asText(raw["text"]); got != "from vx" {
		t.Fatalf("text = %q, want from vx", got)
	}
	if elapsed > time.Second {
		t.Fatalf("non-404 failure waited for hedge timer: %v", elapsed)
	}
	if vxHits.Load() != 1 {
		t.Fatalf("vx hits = %d, want 1", vxHits.Load())
	}
	select {
	case <-fallbackStarted:
	case <-time.After(time.Second):
		t.Fatal("fallback FX mirror was not started after non-404 failure")
	}
	select {
	case <-fallbackCanceled:
	case <-time.After(time.Second):
		t.Fatal("losing fallback FX request was not canceled")
	}
}

func TestFetchStatusFallbackFXWinsWhenVXFails(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer primary.Close()
	var fallbackHits atomic.Int32
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, fxSuccess("from fallback"))
	}))
	defer fallback.Close()
	vx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(40 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer vx.Close()
	client := New(Config{
		FXBase: primary.URL, VXBase: vx.URL, FXFallback: fallback.URL,
		Timeout: time.Second, VXFallback: 5 * time.Second, Budget: 2 * time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	raw, err := client.FetchStatus(context.Background(), "42")
	if err != nil {
		t.Fatalf("fallback fetch failed: %v", err)
	}
	if got := asText(raw["text"]); got != "from fallback" {
		t.Fatalf("text = %q, want from fallback", got)
	}
	if fallbackHits.Load() != 1 {
		t.Fatalf("fallback hits = %d, want 1", fallbackHits.Load())
	}
}

func TestFetchStatusPrimaryWinsAndCancelsVX(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timer := time.NewTimer(80 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, fxSuccess("from fx"))
	}))
	defer primary.Close()
	vxStarted := make(chan struct{})
	vxCanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once
	vx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(vxStarted) })
		<-r.Context().Done()
		cancelOnce.Do(func() { close(vxCanceled) })
	}))
	defer vx.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, fxSuccess("unused"))
	}))
	defer fallback.Close()
	client := New(Config{
		FXBase: primary.URL, VXBase: vx.URL, FXFallback: fallback.URL,
		Timeout: time.Second, VXFallback: 15 * time.Millisecond, Budget: time.Second,
		HTTPClient: &http.Client{Timeout: time.Second},
	})
	raw, err := client.FetchStatus(context.Background(), "42")
	if err != nil {
		t.Fatalf("primary fetch failed: %v", err)
	}
	if got := asText(raw["text"]); got != "from fx" {
		t.Fatalf("text = %q, want from fx", got)
	}
	select {
	case <-vxStarted:
	case <-time.After(time.Second):
		t.Fatal("hedge VX request was never started")
	}
	select {
	case <-vxCanceled:
	case <-time.After(time.Second):
		t.Fatal("losing VX hedge request was not canceled")
	}
}

func TestFetchStatusAllFailuresAndBudget(t *testing.T) {
	t.Run("all non-404 failures are fetch errors", func(t *testing.T) {
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer bad.Close()
		client := New(Config{
			FXBase: bad.URL, VXBase: bad.URL, FXFallback: bad.URL,
			Timeout: time.Second, VXFallback: 10 * time.Millisecond, Budget: 500 * time.Millisecond,
			HTTPClient: &http.Client{Timeout: time.Second},
		})
		_, err := client.FetchStatus(context.Background(), "42")
		if !errors.Is(err, ErrFetch) || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrFetch", err)
		}
	})

	t.Run("budget bounds slow mirrors", func(t *testing.T) {
		started := make(chan struct{})
		var startOnce sync.Once
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startOnce.Do(func() { close(started) })
			<-r.Context().Done()
		}))
		defer slow.Close()
		const budget = 120 * time.Millisecond
		client := New(Config{
			FXBase: slow.URL, VXBase: slow.URL, FXFallback: slow.URL,
			Timeout: 5 * time.Second, VXFallback: 10 * time.Millisecond, Budget: budget,
			HTTPClient: &http.Client{Timeout: 5 * time.Second},
		})
		start := time.Now()
		_, err := client.FetchStatus(context.Background(), "42")
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrFetch) {
			t.Fatalf("err = %v, want deadline exceeded", err)
		}
		if elapsed < budget/2 || elapsed > time.Second {
			t.Fatalf("budgeted fetch elapsed %v, want bounded near %v", elapsed, budget)
		}
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("primary request never started")
		}
	})

	t.Run("caller context bounds fetch", func(t *testing.T) {
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer slow.Close()
		client := New(Config{
			FXBase: slow.URL, VXBase: slow.URL, FXFallback: slow.URL,
			Timeout: 5 * time.Second, VXFallback: 10 * time.Millisecond, Budget: 5 * time.Second,
			HTTPClient: &http.Client{Timeout: 5 * time.Second},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := client.FetchStatus(ctx, "42")
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrFetch) {
			t.Fatalf("err = %v, want caller deadline exceeded", err)
		}
		if elapsed > time.Second {
			t.Fatalf("caller deadline not honored: %v", elapsed)
		}
	})
}

func TestConfigFromEnvUpstreamBudgets(t *testing.T) {
	t.Setenv("TWITTER_FETCH_TIMEOUT", "1234")
	t.Setenv("VX_FALLBACK_AFTER", "45")
	t.Setenv("TWITTER_FETCH_BUDGET", "4321")
	t.Setenv("TWITTER_ARTICLE_BUDGET", "7654")
	cfg := ConfigFromEnv()
	if cfg.Timeout != 1234*time.Millisecond || cfg.VXFallback != 45*time.Millisecond ||
		cfg.Budget != 4321*time.Millisecond || cfg.ArticleBudget != 7654*time.Millisecond {
		t.Fatalf("env budgets = %+v", cfg)
	}
}

func TestResolveArticleIDCapsCandidateVerification(t *testing.T) {
	var statusHits atomic.Int32
	links := make([]string, 0, 12)
	for i := 1; i <= 12; i++ {
		links = append(links, fmt.Sprintf(`<a href="https://x.com/u/status/%d">candidate</a>`, 10000+i))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/2/search":
			http.NotFound(w, r)
		case r.URL.Path == "/":
			_, _ = io.WriteString(w, strings.Join(links, "\n"))
		case strings.HasPrefix(r.URL.Path, "/2/status/"):
			statusHits.Add(1)
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"article":{"id":"999"}}}`, strings.TrimPrefix(r.URL.Path, "/2/status/"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(Config{
		FXBase: server.URL, FXFallback: server.URL, VXBase: server.URL,
		ArticleMirror: server.URL + "/", Timeout: time.Second,
		HTTPClient: server.Client(),
	})
	_, err := client.ResolveArticleID(context.Background(), testArticleID)
	if !errors.Is(err, ErrFetch) || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, an unverified tail must not produce a cacheable negative", err)
	}
	if got := statusHits.Load(); got != maxArticleCandidates {
		t.Fatalf("candidate checks = %d, want cap %d", got, maxArticleCandidates)
	}
}

func TestResolveArticleIDArticleBudgetBoundsCandidates(t *testing.T) {
	var statusHits atomic.Int32
	links := make([]string, 0, 6)
	for i := 1; i <= 6; i++ {
		links = append(links, fmt.Sprintf(`<a href="https://x.com/u/status/%d">candidate</a>`, 11000+i))
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/2/search":
			http.NotFound(w, r)
		case r.URL.Path == "/":
			_, _ = io.WriteString(w, strings.Join(links, "\n"))
		case strings.HasPrefix(r.URL.Path, "/2/status/"):
			statusHits.Add(1)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer slow.Close()
	const articleBudget = 100 * time.Millisecond
	client := New(Config{
		FXBase: slow.URL, FXFallback: slow.URL, VXBase: slow.URL,
		ArticleMirror: slow.URL + "/", Timeout: 5 * time.Second,
		Budget: 5 * time.Second, ArticleBudget: articleBudget,
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	})
	start := time.Now()
	_, err := client.ResolveArticleID(context.Background(), testArticleID)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrFetch) {
		t.Fatalf("err = %v, want article deadline exceeded", err)
	}
	if elapsed < articleBudget/2 || elapsed > time.Second {
		t.Fatalf("article resolve elapsed %v, want bounded near %v", elapsed, articleBudget)
	}
	if hits := statusHits.Load(); hits < 1 || hits > maxArticleCandidates {
		t.Fatalf("candidate checks = %d, want within 1..%d", hits, maxArticleCandidates)
	}
}
