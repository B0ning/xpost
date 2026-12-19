package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/card"
	"xpost/internal/model"
	"xpost/internal/rich"
	"xpost/internal/service"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

func TestHealth(t *testing.T) {
	srv := httptest.NewServer(New(ConfigFromEnv()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != true || body["name"] != "XPost" {
		t.Fatalf("unexpected body: %#v", body)
	}
}

func TestVersion(t *testing.T) {
	srv := httptest.NewServer(New(ConfigFromEnv()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/version")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["runtime"] == "" {
		t.Fatalf("missing runtime: %#v", body)
	}
}

func TestImageProxyWhitelist(t *testing.T) {
	srv := httptest.NewServer(New(ConfigFromEnv()))
	defer srv.Close()

	for _, raw := range []string{
		"http://pbs.twimg.com/a.jpg",
		"https://evil.example/a.jpg",
		"https://pbs.twimg.com.evil.example/a.jpg",
	} {
		resp, err := http.Get(srv.URL + "/api/img?u=" + raw)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: status = %d", raw, resp.StatusCode)
		}
	}
}

func testPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 30, A: 255})
		}
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func testJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 30, A: 255})
		}
	}
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// imageProxyServer serves one upstream image so the page tests control the
// source dimensions and content type.
func imageProxyServer(t *testing.T, body []byte, contentType string) *httptest.Server {
	t.Helper()
	transport := &countingTransport{}
	transport.response = func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    req,
		}, nil
	}
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"pbs.twimg.com": {}},
		UpstreamClient: &http.Client{Transport: transport},
	}))
	t.Cleanup(srv.Close)
	return srv
}

// proxyImage requests one image through the proxy with the given raw query.
func proxyImage(t *testing.T, srv *httptest.Server, query string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/img/media.png?" + query)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

// A page request returns the exact 1.8:1 slice: integer boundaries tile the
// source without a gap or an overlap.
func TestImageProxyPageSlices(t *testing.T) {
	const source = "https://pbs.twimg.com/a.png"
	body := testPNG(t, 10, 50) // ceil(50/18) = 3 pages
	srv := imageProxyServer(t, body, "image/png")
	tops := []int{0, 16, 33}
	bottoms := []int{15, 32, 49}
	for index := range tops {
		resp, data := proxyImage(t, srv, "u="+url.QueryEscape(source)+"&page="+strconv.Itoa(index+1))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page %d status = %d", index+1, resp.StatusCode)
		}
		if got := resp.Header.Get("content-type"); got != "image/png" {
			t.Fatalf("page %d content-type = %q", index+1, got)
		}
		if resp.ContentLength != int64(len(data)) {
			t.Fatalf("page %d content-length = %d, body %d", index+1, resp.ContentLength, len(data))
		}
		if got := resp.Header.Get("cache-control"); got != "public, max-age=604800, immutable" {
			t.Fatalf("page %d cache-control = %q", index+1, got)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("page %d: %v", index+1, err)
		}
		height := img.Bounds().Dy()
		if want := bottoms[index] - tops[index] + 1; height != want {
			t.Fatalf("page %d is %d rows, want %d", index+1, height, want)
		}
		if got := int(color.RGBAModel.Convert(img.At(0, 0)).(color.RGBA).G); got != tops[index] {
			t.Fatalf("page %d starts at row %d, want %d", index+1, got, tops[index])
		}
		if got := int(color.RGBAModel.Convert(img.At(0, height-1)).(color.RGBA).G); got != bottoms[index] {
			t.Fatalf("page %d ends at row %d, want %d", index+1, got, bottoms[index])
		}
	}
}

// Exercise the exact links emitted for a nine-photo album through the real
// route. A thumbnail substitution, reordered photo or JPEG re-encode fails.
func TestRichAlbumProxyPreservesNineOriginals(t *testing.T) {
	const height = 204
	tweet := &model.Tweet{ID: "1", Media: make([]model.Media, 9)}
	originals := make(map[string][]byte, len(tweet.Media))
	for i := range tweet.Media {
		base := "https://pbs.twimg.com/media/photo" + strconv.Itoa(i) + ".jpg"
		width := 90 + i
		photo := model.Media{
			Type: "photo", Width: int64(width), Height: height,
			URL: base + "?format=jpg&name=orig", Thumb: base + "?name=small",
		}
		tweet.Media[i] = photo
		originals[photo.URL] = testJPEG(t, width, height)
	}
	transport := &countingTransport{}
	transport.response = func(req *http.Request) (*http.Response, error) {
		body, ok := originals[req.URL.String()]
		if !ok {
			return nil, errors.New("unexpected upstream URL " + req.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"image/jpeg"}},
			Body: io.NopCloser(bytes.NewReader(body)), Request: req,
		}, nil
	}
	handler := New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"pbs.twimg.com": {}},
		UpstreamClient: &http.Client{Transport: transport},
	})
	doc := rich.BuildWith(tweet, rich.Options{VideoBase: "https://x.test", IncludeMedia: true})
	_, album, found := strings.Cut(doc, "<tg-slideshow>")
	album, _, closed := strings.Cut(album, "</tg-slideshow>")
	links := regexp.MustCompile(`<img src="([^"]+)"`).FindAllStringSubmatch(album, -1)
	if !found || !closed || len(links) != len(tweet.Media) || strings.Count(doc, "<img ") != len(links) {
		t.Fatalf("expected one album of nine originals: %s", doc)
	}
	for i, match := range links {
		photo := tweet.Media[i]
		req := httptest.NewRequest(http.MethodGet, match[1], nil)
		if req.URL.RawQuery != "u="+url.QueryEscape(photo.URL) {
			t.Fatalf("photo %d: unexpected proxy query %q", i+1, req.URL.RawQuery)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), originals[photo.URL]) {
			t.Fatalf("photo %d: HTTP %d, expected original JPEG bytes", i+1, w.Code)
		}
		size, err := jpeg.DecodeConfig(w.Body)
		if err != nil || int64(size.Width) != photo.Width || int64(size.Height) != photo.Height {
			t.Fatalf("photo %d: got %dx%d, want %dx%d, err=%v", i+1, size.Width, size.Height, photo.Width, photo.Height, err)
		}
	}
}

// JPEG stays JPEG when sliced, so Telegram's fetcher sees the type it expects.
func TestImageProxyPageJPEG(t *testing.T) {
	const source = "https://pbs.twimg.com/a.jpg"
	body := testJPEG(t, 100, 200) // ceil(200/180) = 2 pages
	srv := imageProxyServer(t, body, "image/jpeg")
	resp, data := proxyImage(t, srv, "u="+url.QueryEscape(source)+"&page=2")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("content-type"); got != "image/jpeg" {
		t.Fatalf("content-type = %q", got)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got := img.Bounds().Dy(); got != 100 {
		t.Fatalf("second page is %d rows, want 100", got)
	}
}

// A page past the count, a page parameter without a value, and a malformed or
// zero page all answer 404 without caching; the last page still works.
func TestImageProxyPageNotFound(t *testing.T) {
	const source = "https://pbs.twimg.com/a.png"
	srv := imageProxyServer(t, testPNG(t, 10, 50), "image/png")
	for _, page := range []string{"4", "0", "-1", "abc", ""} {
		resp, _ := proxyImage(t, srv, "u="+url.QueryEscape(source)+"&page="+url.QueryEscape(page))
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("page %q status = %d", page, resp.StatusCode)
		}
		if got := resp.Header.Get("cache-control"); got != "no-store" {
			t.Fatalf("page %q cache-control = %q", page, got)
		}
	}
	if resp, _ := proxyImage(t, srv, "u="+url.QueryEscape(source)+"&page=3"); resp.StatusCode != http.StatusOK {
		t.Fatalf("last page status = %d", resp.StatusCode)
	}
}

// The page parameter is optional: without it the proxy forwards the whole
// image byte for byte, and a single-page image answers only page 1.
func TestImageProxyPageOptional(t *testing.T) {
	const source = "https://pbs.twimg.com/a.png"
	body := testPNG(t, 10, 10)
	srv := imageProxyServer(t, body, "image/png")
	resp, data := proxyImage(t, srv, "u="+url.QueryEscape(source))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no page status = %d", resp.StatusCode)
	}
	if !bytes.Equal(data, body) {
		t.Fatalf("no page body changed: %d bytes, want %d", len(data), len(body))
	}
	resp, data = proxyImage(t, srv, "u="+url.QueryEscape(source)+"&page=1")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(data, body) {
		t.Fatalf("single page = %d, %d bytes", resp.StatusCode, len(data))
	}
	if resp, _ := proxyImage(t, srv, "u="+url.QueryEscape(source)+"&page=2"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("single-page image answered page 2 with %d", resp.StatusCode)
	}
	// The source parameter remains required and keeps its own error.
	if resp, _ := proxyImage(t, srv, "page=2"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing u status = %d", resp.StatusCode)
	}
}

func postCard(t *testing.T, serverURL, id, contentType string, body []byte, origin string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, serverURL+"/api/card/"+id, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("content-type", contentType)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestCardUploadAndCover(t *testing.T) {
	fonts := card.New(card.Config{
		FontFile:     filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Medium.ttf"),
		SemiboldFile: filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Semibold.ttf"),
	})
	srv := httptest.NewServer(New(Config{Cards: fonts, StartedAt: time.Now()}))
	defer srv.Close()

	payload := testPNG(t, 1080, 600)
	resp := postCard(t, srv.URL, "123456", "image/png", payload, srv.URL)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d", resp.StatusCode)
	}

	resp, err := http.Get(srv.URL + "/api/card/123456")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d", resp.StatusCode)
	}
	decoded, err := png.Decode(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Bounds().Dx() != 1080 || decoded.Bounds().Dy() != 600 {
		t.Fatalf("card = %v", decoded.Bounds())
	}
	resp.Body.Close()

	resp, err = http.Get(srv.URL + "/api/card/123456?cover=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	cover, err := png.Decode(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if cover.Bounds().Dx() != 1080 || cover.Bounds().Dy() != 566 {
		t.Fatalf("cover = %v", cover.Bounds())
	}
}

// A browser pre-render uploaded through POST must remain on the web/OG card
// key. Telegram's ?telegram=album card renders under its own key and cover
// cache, so the upload cannot overwrite or supply the Telegram no-duplicate
// card.
func TestCardUploadDoesNotOverrideTelegramAlbumCard(t *testing.T) {
	fonts := card.New(card.Config{
		FontFile:     filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Medium.ttf"),
		SemiboldFile: filepath.Join("..", "..", "..", "assets", "fonts", "PingFangSC-Semibold.ttf"),
	})
	status := `{"status":{
		"id":"123456","url":"https://x.com/alice/status/123456","text":"","lang":"zh",
		"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":1,"replies":2,"retweets":3,"views":4,
		"author":{"name":"Alice","screen_name":"alice","avatar_url":""},
		"media":{"photos":[
			{"type":"photo","url":"https://pbs.twimg.com/media/a.jpg"},
			{"type":"photo","url":"https://pbs.twimg.com/media/b.jpg"},
			{"type":"photo","url":"https://pbs.twimg.com/media/c.jpg"},
			{"type":"photo","url":"https://pbs.twimg.com/media/d.jpg"}
		]}
	}}`
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, status)
	}))
	defer upstreamFake.Close()
	tweets := service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
		Timeout: time.Second, HTTPClient: upstreamFake.Client(),
	})})
	srv := httptest.NewServer(New(Config{Cards: fonts, Tweets: tweets, StartedAt: time.Now()}))
	defer srv.Close()
	getCard := func(path string) []byte {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, resp.StatusCode)
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	uploaded := testPNG(t, 1080, 444)
	resp := postCard(t, srv.URL, "123456", "image/png", uploaded, srv.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d", resp.StatusCode)
	}
	resp.Body.Close()
	if got := getCard("/api/card/123456"); !bytes.Equal(got, uploaded) {
		t.Fatal("default card did not serve the browser upload")
	}
	telegramCard := getCard("/api/card/123456?telegram=album")
	if bytes.Equal(telegramCard, uploaded) {
		t.Fatal("Telegram card reused the browser upload instead of rendering its own policy")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(telegramCard))
	if err != nil || cfg.Width != 1080 || cfg.Height == 444 {
		t.Fatalf("Telegram album card = %dx%d err=%v", cfg.Width, cfg.Height, err)
	}
	plainCover := getCard("/api/card/123456?cover=1")
	albumCover := getCard("/api/card/123456?telegram=album&cover=1")
	if bytes.Equal(plainCover, albumCover) {
		t.Fatal("Telegram cover reused the browser upload's cover cache")
	}
	fallback := getCard("/api/card/123456?telegram=album&noFold=1")
	if bytes.Equal(fallback, telegramCard) || bytes.Equal(fallback, uploaded) {
		t.Fatal("no-fold Telegram card reused a cache entry with the wrong media hint")
	}
	// A later browser upload still must not touch the Telegram key/cache.
	uploaded2 := testPNG(t, 1080, 466)
	resp = postCard(t, srv.URL, "123456", "image/png", uploaded2, srv.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second upload status = %d", resp.StatusCode)
	}
	resp.Body.Close()
	if got := getCard("/api/card/123456?telegram=album"); !bytes.Equal(got, telegramCard) {
		t.Fatal("second browser upload overwrote the Telegram album card")
	}
	if got := getCard("/api/card/123456"); !bytes.Equal(got, uploaded2) {
		t.Fatal("default card did not switch to the newer browser upload")
	}
}

func TestLinkPanelEndpoint(t *testing.T) {
	var hitsMu sync.Mutex
	hits := map[string]int{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsMu.Lock()
		hits[r.URL.Path]++
		hitsMu.Unlock()
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case "/2/status/10001":
			_, _ = io.WriteString(w, `{"status":{"id":"10001","card":{"url":"https://root.test/","title":"Root link"},"replying_to":{"status":"10002"},"quote":{"id":"10003","author":{"screen_name":"first"},"quote":{"id":"10004","author":{"screen_name":"nested"},"card":{"url":"https://owner.test/","title":"Nested owner link","description":"Description of the nested preview","image":"https://pbs.twimg.com/nested.png","card_name":"summary_large_image"}}}}}`)
		case "/2/status/10002":
			_, _ = io.WriteString(w, `{"status":{"id":"10002","card":{"url":"https://parent.test/","title":"Parent link"}}}`)
		case "/2/status/10005":
			_, _ = io.WriteString(w, `{"status":{"id":"10005","text":"Do not translate this fallback post","card":{"url":"https://fallback.test/","title":"Fallback preview","image":"https://pbs.twimg.com/unavailable.png"}}}`)
		case "/2/status/10006":
			_, _ = io.WriteString(w, `{"status":{"id":"10006","card":{"url":"https://fallback.test/","title":"Fallback preview"}}}`)
		case "/2/status/10007":
			_, _ = io.WriteString(w, `{"status":{"id":"10005","card":{"url":"https://fallback.test/","title":"Wrong owner"}}}`)
		case "/2/status/10008":
			_, _ = io.WriteString(w, `{"status":{"id":"10008","card":{"url":"https://fallback.test/","title":"Fallback preview","image":"https://not-allowed.test/thumbnail.png"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()
	calls := func(path string) int {
		hitsMu.Lock()
		defer hitsMu.Unlock()
		return hits[path]
	}
	thumb := image.NewRGBA(image.Rect(0, 0, 16, 16))
	red := color.RGBA{R: 220, G: 12, B: 40, A: 255}
	for y := range 16 {
		for x := range 16 {
			thumb.SetRGBA(x, y, red)
		}
	}
	var thumbnail bytes.Buffer
	if err := png.Encode(&thumbnail, thumb); err != nil {
		t.Fatal(err)
	}
	mediaRequests := map[string]int{}
	transport := &countingTransport{response: func(req *http.Request) (*http.Response, error) {
		mediaRequests[req.URL.String()]++
		status, body := http.StatusBadGateway, []byte("not an image")
		if req.URL.Path == "/nested.png" {
			status, body = http.StatusOK, thumbnail.Bytes()
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
	}}
	fonts := filepath.Join("..", "..", "..", "assets", "fonts")
	renderer := card.New(card.Config{
		FontFile: filepath.Join(fonts, "PingFangSC-Medium.ttf"), SemiboldFile: filepath.Join(fonts, "PingFangSC-Semibold.ttf"),
		AllowedHosts: map[string]struct{}{"pbs.twimg.com": {}}, Client: &http.Client{Transport: transport, Timeout: time.Second},
	})
	tweets := service.New(service.Config{
		Upstream:   upstream.New(upstream.Config{FXBase: up.URL, VXBase: up.URL, FXFallback: up.URL, Timeout: time.Second, HTTPClient: up.Client()}),
		Translator: translate.New(translate.Config{Base: up.URL, Key: "test", Client: up.Client(), Timeout: time.Second}),
	})
	h := New(Config{Cards: renderer, Tweets: tweets})
	request := func(method, path, etag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("If-None-Match", etag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	panelFill := color.RGBA{R: 22, G: 24, B: 28, A: 255}
	decode := func(w *httptest.ResponseRecorder) image.Image {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(w.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		bounds := img.Bounds()
		if w.Header().Get("Content-Type") != "image/png" || bounds.Size() != image.Pt(1008, 222) {
			t.Fatalf("link panel content type = %q, bounds = %v", w.Header().Get("Content-Type"), bounds)
		}
		for _, y := range [...]int{bounds.Min.Y, bounds.Max.Y - 1} {
			for _, x := range [...]int{bounds.Min.X, bounds.Max.X - 1} {
				if got := color.RGBAModel.Convert(img.At(x, y)); got != panelFill {
					t.Fatalf("link panel corner (%d, %d) = %v, want %v", x, y, got, panelFill)
				}
			}
		}
		return img
	}
	const ownerPath = "/api/card/10004?panel=link"
	const nestedPath = ownerPath + "&root=10001"
	// A miss before the thread is parsed must not mask its richer metadata.
	request(http.MethodGet, nestedPath, "", http.StatusNotFound)
	if calls("/2/status/10001") != 0 {
		t.Fatal("an uncached root hint was fetched")
	}
	if _, err := tweets.Full(context.Background(), "10001"); err != nil {
		t.Fatal(err)
	}
	ownerCalls, parentCalls := calls("/2/status/10004"), calls("/2/status/10002")
	response := request(http.MethodGet, nestedPath+"&image=https://pbs.twimg.com/caller.png", "", http.StatusOK)
	img := decode(response)
	if got := color.RGBAModel.Convert(img.At(850, 90)); got != red {
		t.Fatalf("right-hand thumbnail pixel = %v, want %v", got, red)
	}
	if got := color.RGBAModel.Convert(img.At(10, 90)); got != panelFill {
		t.Fatalf("left panel pixel = %v, want panel fill, not raw thumbnail or frame", got)
	}
	ink := false
	for y := 20; y < 175 && !ink; y++ {
		for x := 20; x < 640 && !ink; x++ {
			ink = color.RGBAModel.Convert(img.At(x, y)) != panelFill
		}
	}
	if !ink {
		t.Fatal("link metadata did not render to the left of the thumbnail")
	}
	root := request(http.MethodGet, "/api/card/10001?panel=link", "", http.StatusOK)
	parent := request(http.MethodGet, "/api/card/10002?panel=link&root=10001", "", http.StatusOK)
	if bytes.Equal(root.Body.Bytes(), response.Body.Bytes()) || bytes.Equal(root.Body.Bytes(), parent.Body.Bytes()) || color.RGBAModel.Convert(decode(parent).At(850, 90)) != panelFill {
		t.Fatal("different owners did not get distinct panel content")
	}
	if calls("/2/status/10004") != ownerCalls || calls("/2/status/10002") != parentCalls || len(mediaRequests) != 1 {
		t.Fatalf("cached thread lookup made extra status or thumbnail requests: nested=%d parent=%d media=%v", calls("/2/status/10004"), calls("/2/status/10002"), mediaRequests)
	}
	etag := response.Header().Get("ETag")
	if etag == "" {
		t.Fatal("link panel has no ETag")
	}
	head := request(http.MethodHead, ownerPath+"&root=55555&view=ft&telegram=album", "", http.StatusOK)
	if head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(response.Body.Len()) || head.Header().Get("ETag") != etag {
		t.Fatal("HEAD did not use the fixed owner panel variant")
	}
	conditional := request(http.MethodGet, ownerPath, etag, http.StatusNotModified)
	if conditional.Body.Len() != 0 || calls("/2/status/55555") != 0 || transport.calls != 1 {
		t.Fatal("conditional request bypassed the panel cache or fetched the root hint")
	}
	request(http.MethodGet, nestedPath+"&cover=1", "", http.StatusBadRequest)
	request(http.MethodGet, ownerPath+"&root=https://root.test/", "", http.StatusBadRequest)
	request(http.MethodGet, ownerPath+"&root=%QZ", "", http.StatusBadRequest)
	request(http.MethodGet, "/api/card/nope?panel=link", "", http.StatusNotFound)
	request(http.MethodGet, "/api/card/10007?panel=link", "", http.StatusNotFound)

	failed := request(http.MethodGet, "/api/card/10005?panel=link&root=12345&t=1", "", http.StatusOK)
	missing := request(http.MethodGet, "/api/card/10006?panel=link", "", http.StatusOK)
	blocked := request(http.MethodGet, "/api/card/10008?panel=link", "", http.StatusOK)
	if color.RGBAModel.Convert(decode(failed).At(850, 90)) != panelFill || !bytes.Equal(failed.Body.Bytes(), missing.Body.Bytes()) || !bytes.Equal(missing.Body.Bytes(), blocked.Body.Bytes()) {
		t.Fatal("a failed or disallowed thumbnail did not produce the same text-only PNG as an absent thumbnail")
	}
	if transport.calls != 2 || mediaRequests["https://pbs.twimg.com/unavailable.png"] != 1 || calls("/2/status/12345") != 0 || calls("/chat/completions") != 0 {
		t.Fatalf("unexpected fetches during Base fallback: media=%v root=%d translation=%d", mediaRequests, calls("/2/status/12345"), calls("/chat/completions"))
	}

	uploaded := testPNG(t, 600, 300)
	// Upload and cover requests for the same owner must not touch the link panel.
	r := httptest.NewRequest(http.MethodPost, nestedPath, bytes.NewReader(uploaded))
	r.Header.Set("Content-Type", "image/png")
	r.Header.Set("Origin", "http://example.com")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("upload status = %d", w.Code)
	}
	web := request(http.MethodGet, "/api/card/10004", "", http.StatusOK)
	cover := request(http.MethodGet, "/api/card/10004?cover=1", "", http.StatusOK)
	request(http.MethodGet, "/api/card/10004?telegram=album", "", http.StatusNotFound)
	stillPanel := request(http.MethodGet, nestedPath, "", http.StatusOK)
	if !bytes.Equal(web.Body.Bytes(), uploaded) || bytes.Equal(cover.Body.Bytes(), response.Body.Bytes()) ||
		!bytes.Equal(stillPanel.Body.Bytes(), response.Body.Bytes()) || transport.calls != 2 {
		t.Fatal("upload, cover or Telegram cache interfered with the link panel")
	}
}

func TestCardUploadRejectsWrongMagic(t *testing.T) {
	srv := httptest.NewServer(New(Config{StartedAt: time.Now()}))
	defer srv.Close()
	resp := postCard(t, srv.URL, "123", "image/png", []byte("not a png"), srv.URL)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestCardUploadRequiresSameOrigin(t *testing.T) {
	srv := httptest.NewServer(New(Config{StartedAt: time.Now()}))
	defer srv.Close()
	payload := testPNG(t, 1080, 600)
	resp := postCard(t, srv.URL, "1", "image/png", payload, "https://evil.example")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d", resp.StatusCode)
	}
	resp = postCard(t, srv.URL, "2", "image/png", payload, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing origin status = %d", resp.StatusCode)
	}
}

func TestCardUploadRejectsTinyImage(t *testing.T) {
	srv := httptest.NewServer(New(Config{StartedAt: time.Now()}))
	defer srv.Close()
	payload := testPNG(t, 1, 1)
	resp := postCard(t, srv.URL, "3", "image/png", payload, srv.URL)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("tiny image status = %d", resp.StatusCode)
	}
}

func TestCardUploadRateLimit(t *testing.T) {
	srv := httptest.NewServer(New(Config{StartedAt: time.Now()}))
	defer srv.Close()
	payload := testPNG(t, 1080, 600)
	for attempt := 0; attempt < 5; attempt++ {
		resp := postCard(t, srv.URL, "4", "image/png", payload, srv.URL)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d status = %d", attempt+1, resp.StatusCode)
		}
	}
	resp := postCard(t, srv.URL, "4", "image/png", payload, srv.URL)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limit status = %d", resp.StatusCode)
	}
}
func TestHLSRewrite(t *testing.T) {
	upstreamServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXT-X-STREAM-INF:BANDWIDTH=1\nchunk.m3u8\n"))
	}))
	defer upstreamServer.Close()
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"127.0.0.1": {}},
		UpstreamClient: upstreamServer.Client(),
	}))
	defer srv.Close()

	playlist := upstreamServer.URL + "/master.m3u8"
	resp, err := http.Get(srv.URL + "/api/hls?u=" + url.QueryEscape(playlist))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	page := string(body)
	if !strings.Contains(page, "/api/hls?u=") {
		t.Fatalf("playlist was not rewritten: %q", page)
	}
	if !strings.Contains(page, "#EXT-X-STREAM-INF:BANDWIDTH=1\n/api/hls?u=") {
		t.Fatalf("segment line was not rewritten: %q", page)
	}
	if resp.Header.Get("content-type") != "application/vnd.apple.mpegurl" {
		t.Fatalf("content-type = %q", resp.Header.Get("content-type"))
	}
}

func TestOGPageForBot(t *testing.T) {
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":{
			"id":"123456","url":"https://x.com/alice/status/123456","text":"hello <world> and more",
			"lang":"en","created_at":"Tue, 26 Nov 2026 18:01:29 GMT",
			"author":{"name":"Alice","screen_name":"alice","avatar_url":""}
		}}`))
	}))
	defer upstreamFake.Close()
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			Timeout: time.Second, HTTPClient: upstreamFake.Client(),
		}),
	})
	srv := httptest.NewServer(New(Config{
		StartedAt:  time.Now(),
		Tweets:     svc,
		PublicDir:  filepath.Join("..", "..", "..", "public"),
		PublicBase: "https://xpost.test",
		Build:      "test-build",
	}))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/alice/status/123456", nil)
	req.Header.Set("user-agent", "TelegramBot (like TwitterBot)")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	page := string(body)
	if !strings.Contains(page, `property="og:title" content="Alice on X"`) {
		t.Fatalf("missing og:title: %s", page[:min(len(page), 500)])
	}
	if !strings.Contains(page, `property="og:image" content="https://xpost.test/api/card/123456"`) {
		t.Fatalf("missing og:image")
	}
	if !strings.Contains(page, "<title>Alice on X</title>") {
		t.Fatalf("missing document title")
	}
	if strings.Contains(page, "__BUILD__") {
		t.Fatalf("build placeholder not replaced")
	}
}

func TestTweetAPIStandaloneInQuickAndFullViews(t *testing.T) {
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/123456"):
			_, _ = io.WriteString(w, `{"status":{"id":"123456","lang":"en","text":" ","replies":22,"media":{"photos":[{"type":"photo","url":"https://pbs.twimg.com/p.jpg"}]}}}`)
		case strings.HasSuffix(r.URL.Path, "/123457"):
			_, _ = io.WriteString(w, `{"status":{"id":"123457","text":"caption","quote":{"type":"tombstone"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstreamFake.Close()
	svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
		Timeout: time.Second, HTTPClient: upstreamFake.Client(),
	})})
	handler := New(Config{StartedAt: time.Now(), Tweets: svc})
	for _, quick := range []string{"", "&quick=1"} {
		for _, tc := range []struct {
			id   string
			want bool
		}{{"123456", true}, {"123457", false}} {
			req := httptest.NewRequest(http.MethodGet, "/api/tweet?url="+tc.id+"&flags=st"+quick, nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			var got struct {
				Standalone *bool        `json:"standalone"`
				Text       string       `json:"text"`
				Quote      *model.Tweet `json:"quote"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
				t.Fatalf("%s: HTTP %d %v: %s", req.URL, w.Code, err, w.Body)
			}
			if got.Standalone == nil || *got.Standalone != tc.want || got.Quote != nil {
				t.Fatalf("%s: wrong source context: %s", req.URL, w.Body)
			}
			if tc.want && got.Text != "" {
				t.Fatalf("%s: photo-only source acquired text %q", req.URL, got.Text)
			}
		}
	}
}

// `t=1` returns the projection both the web reader and the bot consume: the
// article title/body are translated first, and no foreign original survives.
func TestTweetAPITranslationOnlyProjection(t *testing.T) {
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":{
			"id":"123456","url":"https://x.com/alice/status/123456","text":"hello world","lang":"en",
			"created_at":"Tue, 26 Nov 2026 18:01:29 GMT",
			"author":{"name":"Alice","screen_name":"alice","avatar_url":""},
			"article":{"id":"8888","title":"English title","preview_text":"english preview",
				"content":{"blocks":[
					{"type":"unstyled","text":"hello article"},
					{"type":"unstyled","text":"中文段落"}
				]}}
		}}`))
	}))
	defer upstreamFake.Close()
	translator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"这是译文"}}]}`))
	}))
	defer translator.Close()
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			Timeout: time.Second, HTTPClient: upstreamFake.Client(),
		}),
		Translator: translate.New(translate.Config{
			Base: translator.URL, Key: "k", Model: "m", Timeout: 2 * time.Second,
			Client: translator.Client(),
		}),
	})
	srv := httptest.NewServer(New(Config{StartedAt: time.Now(), Tweets: svc}))
	defer srv.Close()

	var projected model.Tweet
	resp, err := http.Get(srv.URL + "/api/tweet?url=/alice/status/123456&t=1")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&projected); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if projected.Text != "这是译文" || projected.Translation != "" {
		t.Fatalf("body = %q / %q", projected.Text, projected.Translation)
	}
	if projected.Article == nil || projected.Article.Title != "这是译文" {
		t.Fatalf("article title = %#v", projected.Article)
	}
	if got := projected.Article.Body[0].Text; got != "这是译文" {
		t.Fatalf("article body[0] = %q", got)
	}
	if got := projected.Article.Body[1].Text; got != "中文段落" {
		t.Fatalf("article body[1] = %q", got)
	}
	if len(projected.Article.Translation) != 0 || projected.Article.TranslatedTitle != "" {
		t.Fatalf("article translation fields leaked: %#v", projected.Article)
	}

	var full model.Tweet
	resp, err = http.Get(srv.URL + "/api/tweet?url=/alice/status/123456")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(resp.Body).Decode(&full); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if full.Text != "hello world" || full.Translation != "这是译文" {
		t.Fatalf("plain view = %q / %q", full.Text, full.Translation)
	}
	if full.Article == nil || full.Article.Title != "English title" {
		t.Fatalf("plain article = %#v", full.Article)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// fastTweets returns a service whose upstream answers 404 immediately, so card
// tests never hit the real network.
func fastTweets(t *testing.T) *service.Service {
	t.Helper()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(fake.Close)
	return service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: fake.URL, VXBase: fake.URL, FXFallback: fake.URL,
		Timeout: time.Second, HTTPClient: fake.Client(),
	})})
}

func TestCardErrorMapping(t *testing.T) {
	srv := httptest.NewServer(New(Config{StartedAt: time.Now(), Tweets: fastTweets(t)}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/card/999")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("missing card status = %d", resp.StatusCode)
	}
}

func TestImageProxyFailureIsNotCached(t *testing.T) {
	// A failing client keeps this test offline; the handler must fail the image
	// instead of answering 200 with a placeholder Telegram would cache.
	transport := &countingTransport{err: errors.New("offline test")}
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"pbs.twimg.com": {}},
		UpstreamClient: &http.Client{Transport: transport},
	}))
	defer srv.Close()
	paths := []string{
		"/api/img/media.jpg?u=https%3A%2F%2Fpbs.twimg.com%2Fa.jpg",
		"/api/img/media.png?u=https%3A%2F%2Fpbs.twimg.com%2Fa.png",
		"/api/img/media.jpg?u=https%3A%2F%2Fpbs.twimg.com%2Fa.jpg&page=2",
	}
	for _, path := range paths {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s -> %d", path, resp.StatusCode)
		}
		if got := resp.Header.Get("cache-control"); got != "no-store" {
			t.Fatalf("%s cache-control = %q", path, got)
		}
		if got := resp.Header.Get("content-type"); strings.HasPrefix(got, "image/") {
			t.Fatalf("%s served an image failure body: %q", path, got)
		}
	}
	if transport.calls != len(paths)*2 {
		t.Fatalf("attempts = %d, want one retry per request", transport.calls)
	}
}

func TestImageProxyRetriesOnce(t *testing.T) {
	body := testPNG(t, 4, 4)
	transport := &countingTransport{}
	transport.response = func(req *http.Request) (*http.Response, error) {
		if transport.calls == 1 {
			return nil, errors.New("temporary upstream failure")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    req,
		}, nil
	}
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"pbs.twimg.com": {}},
		UpstreamClient: &http.Client{Transport: transport},
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/img/media.png?u=https%3A%2F%2Fpbs.twimg.com%2Fa.png")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("retried body = %d bytes, want %d", len(got), len(body))
	}
	if transport.calls != 2 {
		t.Fatalf("attempts = %d, want 2", transport.calls)
	}
}

func TestImageProxyTimeoutReturns504(t *testing.T) {
	transport := &countingTransport{err: context.DeadlineExceeded}
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"pbs.twimg.com": {}},
		UpstreamClient: &http.Client{Transport: transport},
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/img/media.jpg?u=https%3A%2F%2Fpbs.twimg.com%2Fa.jpg")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("cache-control"); got != "no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	if transport.calls != 2 {
		t.Fatalf("attempts = %d, want 2", transport.calls)
	}
}

func TestImageProxyAllowsYouTubeThumbnails(t *testing.T) {
	if _, ok := defaultImageHosts()["i.ytimg.com"]; !ok {
		t.Fatal("i.ytimg.com is not in the default image proxy hosts")
	}
}

type countingTransport struct {
	calls    int
	err      error
	response func(*http.Request) (*http.Response, error)
}

func (transport *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	transport.calls++
	if transport.response != nil {
		return transport.response(req)
	}
	return nil, transport.err
}

func TestFaviconServed(t *testing.T) {
	srv := httptest.NewServer(New(Config{StartedAt: time.Now()}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("favicon status = %d", resp.StatusCode)
	}
	if resp.Header.Get("content-type") != "image/svg+xml" {
		t.Fatalf("favicon type = %q", resp.Header.Get("content-type"))
	}
}

func TestCardFailureIsCached(t *testing.T) {
	srv := httptest.NewServer(New(Config{StartedAt: time.Now(), Tweets: fastTweets(t)}))
	defer srv.Close()
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := http.Get(srv.URL + "/api/card/888")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Fatalf("attempt %d unexpectedly succeeded (%d)", attempt, resp.StatusCode)
		}
	}
}

func TestImageProxyForwardsYouTubeThumbnail(t *testing.T) {
	const thumbnail = "https://i.ytimg.com/vi/ybfcp2so/maxresdefault.jpg"
	body := testPNG(t, 4, 4)
	transport := &countingTransport{}
	var requested string
	transport.response = func(req *http.Request) (*http.Response, error) {
		requested = req.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    req,
		}, nil
	}
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"i.ytimg.com": {}},
		UpstreamClient: &http.Client{Transport: transport},
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/img?u=" + url.QueryEscape(thumbnail))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if requested != thumbnail {
		t.Fatalf("upstream URL = %q, want %q", requested, thumbnail)
	}
}

func TestImageTargetsFallsBackFromMaxres(t *testing.T) {
	body := testPNG(t, 4, 4)
	transport := &countingTransport{}
	var requested []string
	transport.response = func(req *http.Request) (*http.Response, error) {
		requested = append(requested, req.URL.String())
		if strings.Contains(req.URL.Path, "maxresdefault") {
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    req,
		}, nil
	}
	srv := httptest.NewServer(New(Config{
		StartedAt:      time.Now(),
		AllowedHosts:   map[string]struct{}{"i.ytimg.com": {}},
		UpstreamClient: &http.Client{Transport: transport},
	}))
	defer srv.Close()
	const maxres = "https://i.ytimg.com/vi/ybfcp2so/maxresdefault.jpg"
	resp, err := http.Get(srv.URL + "/api/img?u=" + url.QueryEscape(maxres))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	want := []string{maxres, "https://i.ytimg.com/vi/ybfcp2so/mqdefault.jpg"}
	if len(requested) != len(want) || requested[0] != want[0] || requested[1] != want[1] {
		t.Fatalf("requests = %#v, want %#v", requested, want)
	}
}
