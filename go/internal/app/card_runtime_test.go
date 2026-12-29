package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/card"
	"xpost/internal/model"
	"xpost/internal/rich"
	"xpost/internal/service"
	"xpost/internal/trace"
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

func cardEnglishStatus(id string) string {
	return fmt.Sprintf(`{
		"id":%q,"url":"https://x.com/alice/status/%s","text":"English source text for the export card","lang":"en",
		"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":1,"replies":2,"retweets":3,"views":4,
		"author":{"name":"Alice","screen_name":"alice","avatar_url":""}
	}`, id, id)
}

func cardEnglishTweets(t *testing.T, id string, translator *translate.Translator) *service.Service {
	t.Helper()
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":200,"status":%s}`, cardEnglishStatus(id))
	}))
	t.Cleanup(upstreamFake.Close)
	return service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			Timeout: 2 * time.Second, HTTPClient: upstreamFake.Client(),
		}),
		Translator: translator,
		FullBudget: 5 * time.Second,
	})
}

func newCardTestServer(t *testing.T, cfg Config) (*server, *httptest.Server) {
	t.Helper()
	s := &server{
		cfg:        cfg,
		cards:      map[string]*cardEntry{},
		linkPanels: map[string]*cardEntry{},
		covers:     map[string]coverEntry{},
		flights:    map[string]*cardCall{},
		fails:      map[string]failureEntry{},
		metrics:    &serverMetrics{},
		cardSlots:  make(chan struct{}, cardSlots),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/card/{id}", s.cardGet)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return s, ts
}

func fetchCard(t *testing.T, url string) (*http.Response, []byte) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func TestThumbCardUsesQuickDataAndIsolatedCacheKey(t *testing.T) {
	const id = "9101"
	var translateCalls atomic.Int32
	translatorFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translateCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"译文内容"}}]}`)
	}))
	defer translatorFake.Close()
	translator := translate.New(translate.Config{
		Base: translatorFake.URL, Key: "k", Model: "m",
		Timeout: 2 * time.Second, Client: translatorFake.Client(),
	})
	renderer := runtimeCardRenderer(t, &http.Client{Timeout: time.Second})
	s, ts := newCardTestServer(t, Config{
		Tweets: cardEnglishTweets(t, id, translator), Cards: renderer,
		CardTimeout: 5 * time.Second, PublicBase: "https://xpost.test",
	})
	view := model.View{}
	thumbKey := cardKey(id, view, telegramThumb)
	formalKey := cardKey(id, view, telegramFold)

	started := time.Now()
	resp, thumbBody := fetchCard(t, ts.URL+"/api/card/"+id+"?telegram=album&thumb=1")
	if resp.StatusCode != http.StatusOK || len(thumbBody) == 0 {
		t.Fatalf("thumb card = %d, %d bytes", resp.StatusCode, len(thumbBody))
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("thumb card took %v", elapsed)
	}
	if got := translateCalls.Load(); got != 0 {
		t.Fatalf("thumb card triggered %d translation calls, want 0", got)
	}
	s.cardMu.Lock()
	thumbEntry := s.cards[thumbKey]
	formalCached := s.cards[formalKey] != nil
	webCached := s.cards[cardKey(id, view, webCard)] != nil
	s.cardMu.Unlock()
	if thumbEntry == nil || formalCached || webCached {
		t.Fatalf("thumb cache isolation: thumb=%v formal=%v web=%v", thumbEntry != nil, formalCached, webCached)
	}

	resp, formalBody := fetchCard(t, ts.URL+"/api/card/"+id+"?telegram=album")
	if resp.StatusCode != http.StatusOK || len(formalBody) == 0 {
		t.Fatalf("formal card = %d, %d bytes", resp.StatusCode, len(formalBody))
	}
	if got := translateCalls.Load(); got == 0 {
		t.Fatal("formal card skipped translation")
	}
	if bytes.Equal(formalBody, thumbBody) {
		t.Fatal("formal translated card reused the untranslated thumb image")
	}
	if got := resp.Header.Get("cache-control"); got != "public, max-age=300" {
		t.Fatalf("formal card cache-control = %q", got)
	}
	if resp.Header.Get("etag") == "" {
		t.Fatal("formal card has no ETag")
	}
	s.cardMu.Lock()
	formalEntry := s.cards[formalKey]
	sameThumb := s.cards[thumbKey] == thumbEntry
	s.cardMu.Unlock()
	if formalEntry == nil || formalEntry.noStore || !sameThumb {
		t.Fatalf("formal cache after translation: formal=%v sameThumb=%v", formalEntry != nil, sameThumb)
	}
}

func TestPartialFullCardAndCoverRecoverAfterProvider504(t *testing.T) {
	const id = "9103"
	const quote = `{"id":"9104","text":"Quoted post in English.","lang":"en","author":{"name":"Bob","screen_name":"bob"}}`
	const partialTTL = 100 * time.Millisecond
	var recovered atomic.Bool
	var failures atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/2/status/" + id:
			_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"text":"English main post.","lang":"en","author":{"name":"Alice","screen_name":"alice"},"quote":%s}}`, id, quote)
		case "/2/status/9104":
			_, _ = fmt.Fprintf(w, `{"status":%s}`, quote)
		case "/chat/completions":
			body, _ := io.ReadAll(r.Body)
			translation := "引用帖译文"
			if bytes.Contains(body, []byte("English main post.")) {
				if !recovered.Load() {
					failures.Add(1)
					w.WriteHeader(http.StatusGatewayTimeout)
					return
				}
				translation = "主帖恢复后的译文"
			}
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, translation)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	tweets := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: fake.URL, VXBase: fake.URL, FXFallback: fake.URL,
			Timeout: time.Second, HTTPClient: fake.Client(),
		}),
		Translator: translate.New(translate.Config{
			Base: fake.URL, Key: "k", Model: "m", Timeout: time.Second, Client: fake.Client(),
		}),
		PartialTTL: partialTTL,
	})
	s, ts := newCardTestServer(t, Config{
		Tweets: tweets, Cards: runtimeCardRenderer(t, &http.Client{Timeout: time.Second}),
		PublicBase: "https://xpost.test",
	})
	// A previous Full caller can leave a usable thread with only the quote translated.
	traces := trace.NewStore(1, 64)
	traceID := traces.Start()
	first, err := tweets.Full(traces.ToContext(t.Context(), traceID), id)
	if err != nil || failures.Load() == 0 || first.Text != "English main post." || first.Translation != "" ||
		first.Quote == nil || first.Quote.Translation != "引用帖译文" {
		t.Fatalf("expected main 504 and translated quote: full=%+v err=%v failures=%d", first, err, failures.Load())
	}
	events, _ := traces.Lookup(traceID)
	if !bytes.Contains(events, []byte("part=post outcome=partial")) || !bytes.Contains(events, []byte("quote ok depth=1")) {
		t.Errorf("trace does not distinguish the failed main post and successful quote: %s", events)
	}
	fold := rich.BuildWith(first, rich.Options{})
	if strings.Count(fold, model.TranslationUnavailable) != 1 || !strings.Contains(fold, "引用帖译文") ||
		!strings.Contains(fold, model.TranslationUnavailable+"</b></p><p>English main post.</p>") {
		t.Errorf("missing translation notice on the wrong post: %s", fold)
	}
	only := rich.BuildWith(tweets.Present(first, model.View{TranslationOnly: true}), rich.Options{})
	if strings.Count(only, model.TranslationUnavailable) != 1 || strings.Contains(only, "English main post.") {
		t.Errorf("translation-only fold repeated the notice or leaked the original: %s", only)
	}
	url := ts.URL + "/api/card/" + id + "?telegram=album"
	key := cardKey(id, model.View{}, telegramFold)
	fetch := func(suffix string, complete bool) []byte {
		t.Helper()
		resp, body := fetchCard(t, url+suffix)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || len(body) == 0 {
			t.Fatalf("%q: status=%d bytes=%d", suffix, resp.StatusCode, len(body))
		}
		want := "no-store"
		if complete {
			want = "public, max-age=300"
		}
		if cc, tag := resp.Header.Get("Cache-Control"), resp.Header.Get("ETag"); cc != want || (tag != "") != complete {
			t.Errorf("%q: Cache-Control=%q ETag=%q, want %q (complete=%t)", suffix, cc, tag, want, complete)
		}
		return body
	}
	checkCaches := func(complete bool) {
		t.Helper()
		s.cardMu.Lock()
		defer s.cardMu.Unlock()
		_, cover := s.covers[key]
		if cached := s.cards[key] != nil; cached != complete || cover != complete {
			t.Errorf("card cached=%t cover cached=%t, want both %t", cached, cover, complete)
		}
	}
	original := fetch("", false)
	originalCover := fetch("&cover=1", false)
	checkCaches(false)

	recovered.Store(true)
	time.Sleep(partialTTL + 20*time.Millisecond) // Expire only the service's partial result, without invalidating images.
	translated := fetch("", true)
	translatedCover := fetch("&cover=1", true)
	checkCaches(true)
	if got := tweets.CachedFull(id); got == nil || got.Translation != "主帖恢复后的译文" {
		t.Errorf("same card URL did not refresh the main translation: %+v", got)
	} else if fold := rich.BuildWith(got, rich.Options{}); strings.Contains(fold, model.TranslationUnavailable) ||
		!strings.Contains(fold, "主帖恢复后的译文") || !strings.Contains(fold, "引用帖译文") {
		t.Errorf("recovered fold = %s", fold)
	}
	if bytes.Equal(original, translated) || bytes.Equal(originalCover, translatedCover) {
		t.Error("card or cover still shows the partial image after recovery")
	}
}

func TestTranslationOnlyArticleFailureIsNoStoreAndRecovers(t *testing.T) {
	const id = "9107"
	var recovered atomic.Bool
	var titleFailures atomic.Int32
	translatorFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("English article title")) && !recovered.Load() {
			titleFailures.Add(1)
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		w.Header().Set("content-type", "application/json")
		translation := "文章正文译文"
		if bytes.Contains(body, []byte("English article title")) {
			translation = "文章标题译文"
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, translation)
	}))
	defer translatorFake.Close()
	translator := translate.New(translate.Config{
		Base: translatorFake.URL, Key: "k", Model: "m", Timeout: time.Second, Client: translatorFake.Client(),
	})
	tweets := runtimeTweetService(t, func(id string) string {
		return fmt.Sprintf(`{
			"id":%q,"url":"https://x.com/alice/status/%s","text":"中文主帖","lang":"zh",
			"author":{"name":"Alice","screen_name":"alice"},
			"article":{"id":"article-9107","title":"English article title","content":{"blocks":[
				{"type":"unstyled","text":"English article body"}
			]}}
		}`, id, id)
	}, translator)
	s, ts := newCardTestServer(t, Config{
		Tweets: tweets, Cards: runtimeCardRenderer(t, &http.Client{Timeout: time.Second}),
		CardTimeout: 5 * time.Second, PublicBase: "https://xpost.test",
	})
	view := model.View{TranslationOnly: true}
	thumbKey := cardKey(id, view, telegramThumb)
	formalKey := cardKey(id, view, telegramFold)
	url := ts.URL + "/api/card/" + id + "?telegram=album&translationOnly=1"

	thumbResp, thumbBody := fetchCard(t, url+"&thumb=1")
	if thumbResp.StatusCode != http.StatusOK || len(thumbBody) == 0 || thumbResp.Header.Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("thumb response = %d, %d bytes, headers=%v", thumbResp.StatusCode, len(thumbBody), thumbResp.Header)
	}
	if got := titleFailures.Load(); got != 0 {
		t.Fatalf("thumb made %d article translation calls", got)
	}
	s.cardMu.Lock()
	thumbEntry := s.cards[thumbKey]
	s.cardMu.Unlock()
	if thumbEntry == nil {
		t.Fatal("quick thumb was not cached independently")
	}

	for _, suffix := range []string{"", "&cover=1"} {
		resp, body := fetchCard(t, url+suffix)
		if resp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Fatalf("failed translation %q: status=%d bytes=%d", suffix, resp.StatusCode, len(body))
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("failed translation %q Cache-Control=%q, want no-store", suffix, got)
		}
		if got := resp.Header.Get("ETag"); got != "" {
			t.Errorf("failed translation %q ETag=%q, want none", suffix, got)
		}
	}
	if titleFailures.Load() == 0 {
		t.Fatal("article title translation did not fail with 504")
	}
	s.cardMu.Lock()
	_, coverCached := s.covers[formalKey]
	formalCached := s.cards[formalKey] != nil
	sameThumb := s.cards[thumbKey] == thumbEntry
	s.cardMu.Unlock()
	if coverCached || formalCached || !sameThumb {
		t.Fatalf("partial article caches: card=%t cover=%t thumb unchanged=%t", formalCached, coverCached, sameThumb)
	}

	recovered.Store(true)
	resp, body := fetchCard(t, url)
	if resp.StatusCode != http.StatusOK || len(body) == 0 || resp.Header.Get("Cache-Control") != "public, max-age=300" || resp.Header.Get("ETag") == "" {
		t.Fatalf("recovered article = %d, %d bytes, headers=%v", resp.StatusCode, len(body), resp.Header)
	}
	s.cardMu.Lock()
	formalEntry := s.cards[formalKey]
	sameThumb = s.cards[thumbKey] == thumbEntry
	s.cardMu.Unlock()
	if formalEntry == nil || formalEntry.noStore || !sameThumb {
		t.Fatalf("complete article caches: formal=%v thumb unchanged=%t", formalEntry != nil, sameThumb)
	}
	if _, coverBody := fetchCard(t, url+"&cover=1"); len(coverBody) == 0 {
		t.Fatal("complete article cover is empty")
	}
	s.cardMu.Lock()
	_, coverCached = s.covers[formalKey]
	s.cardMu.Unlock()
	if !coverCached {
		t.Fatal("complete article cover was not cached")
	}
}

func TestFormalCardWithoutTranslationNeededIsCacheable(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected translation request")
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer fake.Close()
	tweets := runtimeTweetService(t, func(id string) string {
		if id == "9105" {
			return cardTimeoutStatus(id, "", "")
		}
		return `{"id":"9106","text":"@alice 12345","lang":"en","author":{"name":"Bob","screen_name":"bob"}}`
	}, translate.New(translate.Config{Base: fake.URL, Key: "k", Model: "m", Client: fake.Client()}))
	s, ts := newCardTestServer(t, Config{Tweets: tweets, Cards: runtimeCardRenderer(t, &http.Client{Timeout: time.Second})})
	for _, id := range []string{"9105", "9106"} {
		resp, _ := fetchCard(t, ts.URL+"/api/card/"+id)
		s.cardMu.Lock()
		cached := s.cards[cardKey(id, model.View{}, webCard)] != nil
		s.cardMu.Unlock()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "public, max-age=300" || resp.Header.Get("ETag") == "" || !cached {
			t.Errorf("%s: status=%d headers=%v cached=%t", id, resp.StatusCode, resp.Header, cached)
		}
	}
}

func TestFallbackCardIsNoStoreAndNotCached(t *testing.T) {
	const id = "9102"
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var translateCalls atomic.Int32
	translatorFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translateCalls.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"译文内容"}}]}`)
	}))
	defer translatorFake.Close()
	translator := translate.New(translate.Config{
		Base: translatorFake.URL, Key: "k", Model: "m",
		Timeout: 5 * time.Second, Client: translatorFake.Client(),
	})
	tweets := cardEnglishTweets(t, id, translator)
	renderer := runtimeCardRenderer(t, &http.Client{Timeout: time.Second})
	s, ts := newCardTestServer(t, Config{
		Tweets: tweets, Cards: renderer, CardTimeout: 5 * time.Second, PublicBase: "https://xpost.test",
	})
	s.cardFullTimeoutOverride = 200 * time.Millisecond
	view := model.View{}
	formalKey := cardKey(id, view, telegramFold)

	resp, quickBody := fetchCard(t, ts.URL+"/api/card/"+id+"?telegram=album")
	if resp.StatusCode != http.StatusOK || len(quickBody) == 0 {
		t.Fatalf("fallback card = %d, %d bytes", resp.StatusCode, len(quickBody))
	}
	if got := resp.Header.Get("cache-control"); got != "no-store" {
		t.Fatalf("fallback cache-control = %q, want no-store", got)
	}
	if got := resp.Header.Get("etag"); got != "" {
		t.Fatalf("fallback ETag = %q, want none", got)
	}
	s.cardMu.Lock()
	cachedFallback := s.cards[formalKey] != nil
	s.cardMu.Unlock()
	if cachedFallback {
		t.Fatal("fallback card was written to the formal card cache")
	}

	resp, coverBody := fetchCard(t, ts.URL+"/api/card/"+id+"?telegram=album&cover=1")
	if resp.StatusCode != http.StatusOK || len(coverBody) == 0 {
		t.Fatalf("fallback cover = %d, %d bytes", resp.StatusCode, len(coverBody))
	}
	if got := resp.Header.Get("cache-control"); got != "no-store" {
		t.Fatalf("fallback cover cache-control = %q, want no-store", got)
	}
	if got := resp.Header.Get("etag"); got != "" {
		t.Fatalf("fallback cover ETag = %q, want none", got)
	}
	s.cardMu.Lock()
	_, coverCached := s.covers[formalKey]
	cachedCover := coverCached || s.cards[formalKey] != nil
	s.cardMu.Unlock()
	if cachedCover {
		t.Fatal("fallback cover or card entered a cache")
	}

	unblock()
	translated, err := tweets.Full(context.Background(), id)
	if err != nil || translated.Translation == "" {
		t.Fatalf("translated full = %#v, err=%v", translated, err)
	}

	resp, finalBody := fetchCard(t, ts.URL+"/api/card/"+id+"?telegram=album")
	if resp.StatusCode != http.StatusOK || len(finalBody) == 0 {
		t.Fatalf("final card = %d, %d bytes", resp.StatusCode, len(finalBody))
	}
	if bytes.Equal(finalBody, quickBody) {
		t.Fatal("formal card still served the cached quick fallback image")
	}
	if got := resp.Header.Get("cache-control"); got != "public, max-age=300" {
		t.Fatalf("final cache-control = %q", got)
	}
	if resp.Header.Get("etag") == "" {
		t.Fatal("final card has no ETag")
	}
	s.cardMu.Lock()
	finalEntry := s.cards[formalKey]
	s.cardMu.Unlock()
	if finalEntry == nil || finalEntry.noStore {
		t.Fatalf("final cache entry = %#v", finalEntry)
	}
}
