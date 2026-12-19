package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/card"
	"xpost/internal/service"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

type cardRoundTripFunc func(*http.Request) (*http.Response, error)

func (f cardRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func runtimeCardRenderer(t *testing.T, client *http.Client) *card.Renderer {
	t.Helper()
	renderer := card.New(card.Config{
		FontFile:     filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Medium.ttf"),
		SemiboldFile: filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Semibold.ttf"),
		Client:       client,
		AllowedHosts: map[string]struct{}{"pbs.twimg.com": {}},
	})
	if err := renderer.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	return renderer
}

func runtimeTweetService(t *testing.T, status func(id string) string, translator *translate.Translator) *service.Service {
	t.Helper()
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		w.Header().Set("content-type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":200,"status":%s}`, status(id))
	}))
	t.Cleanup(upstreamFake.Close)
	return service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			Timeout: 2 * time.Second, HTTPClient: upstreamFake.Client(),
		}),
		Translator: translator,
	})
}

func cardTimeoutStatus(id, media, article string) string {
	return fmt.Sprintf(`{
		"id":%q,"url":"https://x.com/alice/status/%s","text":"中文图片测试","lang":"zh",
		"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":1,"replies":2,"retweets":3,"views":4,
		"author":{"name":"Alice","screen_name":"alice","avatar_url":""}%s%s
	}`, id, id, media, article)
}

func TestCardTotalDeadlineSlowMediaReleasesSlots(t *testing.T) {
	blocking := &http.Client{Transport: cardRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	renderer := runtimeCardRenderer(t, blocking)
	svc := runtimeTweetService(t, func(id string) string {
		if id == "7004" {
			return cardTimeoutStatus(id, "", "")
		}
		return cardTimeoutStatus(id, `,"media":{"all":[{"type":"photo","url":"https://pbs.twimg.com/media/slow.jpg"}]}`, "")
	}, nil)
	const timeout = 1500 * time.Millisecond
	srv := httptest.NewServer(New(Config{
		StartedAt: time.Now(), Tweets: svc, Cards: renderer, CardTimeout: timeout,
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 5 * time.Second}

	for _, id := range []string{"7001", "7002"} {
		started := time.Now()
		resp, err := client.Get(srv.URL + "/api/card/" + id)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		elapsed := time.Since(started)
		if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(body), "CARD_TIMEOUT") {
			t.Fatalf("slow media card %s = %d %s", id, resp.StatusCode, body)
		}
		if elapsed < timeout/2 || elapsed > 4*time.Second {
			t.Fatalf("slow media card %s elapsed %v, want bounded near %v", id, elapsed, timeout)
		}
	}

	metricsResp, err := client.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	metricsBody, _ := io.ReadAll(metricsResp.Body)
	metricsResp.Body.Close()
	if !strings.Contains(string(metricsBody), "xpost_cards_active 0") {
		t.Fatalf("card slot still active after timeout:\n%s", metricsBody)
	}

	started := time.Now()
	fastResp, err := client.Get(srv.URL + "/api/card/7004")
	if err != nil {
		t.Fatal(err)
	}
	fastResp.Body.Close()
	if fastResp.StatusCode != http.StatusOK {
		t.Fatalf("fast card after timeouts = %d", fastResp.StatusCode)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("slot was not released: fast card took %v", elapsed)
	}
}

func TestCardTotalDeadlineSlowArticleTranslationReleasesSlots(t *testing.T) {
	slowTranslator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"慢译文"}}]}`)
		}
	}))
	defer slowTranslator.Close()
	translator := translate.New(translate.Config{
		Base: slowTranslator.URL, Key: "k", Model: "m", Timeout: 5 * time.Second,
		Client: slowTranslator.Client(),
	})
	articleFake := `,"article":{"id":"8888","title":"English article title","preview_text":"preview","content":{"blocks":[{"type":"unstyled","text":"English paragraph"}]}}`
	svc := runtimeTweetService(t, func(id string) string {
		if id == "8002" {
			return cardTimeoutStatus(id, "", "")
		}
		return cardTimeoutStatus(id, "", articleFake)
	}, translator)
	renderer := runtimeCardRenderer(t, &http.Client{Timeout: time.Second})
	const timeout = 1500 * time.Millisecond
	srv := httptest.NewServer(New(Config{
		StartedAt: time.Now(), Tweets: svc, Cards: renderer, CardTimeout: timeout,
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 5 * time.Second}

	started := time.Now()
	resp, err := client.Get(srv.URL + "/api/card/8001?translationOnly=1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	elapsed := time.Since(started)
	if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(body), "CARD_TIMEOUT") {
		t.Fatalf("slow translation card = %d %s", resp.StatusCode, body)
	}
	if elapsed < timeout/2 || elapsed > 4*time.Second {
		t.Fatalf("slow translation elapsed %v, want bounded near %v", elapsed, timeout)
	}

	metricsResp, err := client.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	metricsBody, _ := io.ReadAll(metricsResp.Body)
	metricsResp.Body.Close()
	if !strings.Contains(string(metricsBody), "xpost_cards_active 0") {
		t.Fatalf("card slot still active after translation timeout:\n%s", metricsBody)
	}

	fastResp, err := client.Get(srv.URL + "/api/card/8002?translationOnly=1")
	if err != nil {
		t.Fatal(err)
	}
	fastResp.Body.Close()
	if fastResp.StatusCode != http.StatusOK {
		t.Fatalf("fast card after translation timeout = %d", fastResp.StatusCode)
	}
}

func blockingUpstreamTweets(t *testing.T, started chan<- struct{}) *service.Service {
	t.Helper()
	var once sync.Once
	transport := cardRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		once.Do(func() { close(started) })
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	return service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: "https://fx.test", VXBase: "https://vx.test", FXFallback: "https://fx2.test",
		Timeout: 5 * time.Second, HTTPClient: &http.Client{Transport: transport},
	})})
}

func TestLinkPanelBaseTimeoutMapsToCardTimeout(t *testing.T) {
	started := make(chan struct{})
	handler := New(Config{
		StartedAt: time.Now(), Tweets: blockingUpstreamTweets(t, started),
		CardTimeout: 100 * time.Millisecond,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/card/9001?panel=link", nil)
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("link panel request did not respect its deadline")
	}
	body := rec.Body.String()
	if rec.Code != http.StatusGatewayTimeout || !strings.Contains(body, "CARD_TIMEOUT") {
		t.Fatalf("link panel timeout = %d %s, want 504 CARD_TIMEOUT", rec.Code, body)
	}
}

func TestLinkPanelBaseCancelMapsToCardCanceled(t *testing.T) {
	started := make(chan struct{})
	handler := New(Config{
		StartedAt: time.Now(), Tweets: blockingUpstreamTweets(t, started),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/card/9002?panel=link", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(3 * time.Second):
		t.Fatal("link panel Base request never started")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled link panel request did not return")
	}
	body := rec.Body.String()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, "CARD_CANCELED") {
		t.Fatalf("link panel cancel = %d %s, want 503 CARD_CANCELED", rec.Code, body)
	}
}

func TestCardTimeoutConfigFromEnv(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"1500", 1500 * time.Millisecond},
		{"2s", 2 * time.Second},
		{"", defaultCardTimeout},
		{"bad", defaultCardTimeout},
	} {
		t.Setenv("CARD_TIMEOUT_MS", tc.raw)
		if got := ConfigFromEnv().CardTimeout; got != tc.want {
			t.Fatalf("CARD_TIMEOUT_MS=%q -> %v, want %v", tc.raw, got, tc.want)
		}
	}
}
