package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"xpost/internal/imageutil"
	"xpost/internal/testutil"
)

func TestImagePageUsesSharedDecodeBudgetAndReleases(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	budget := imageutil.NewBudget(24)
	hold, err := budget.Reserve(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/img?page=1", nil)
	busy := httptest.NewRecorder()
	serveImage(busy, request, encoded.Bytes(), "image/png", &mediaDelivery{}, budget)
	if busy.Code != http.StatusServiceUnavailable || budget.Used() != 4 {
		t.Fatalf("busy image page status=%d budget=%d, want 503 and held 4 bytes", busy.Code, budget.Used())
	}
	hold()
	available := httptest.NewRecorder()
	serveImage(available, request, encoded.Bytes(), "image/png", &mediaDelivery{}, budget)
	if available.Code != http.StatusOK || budget.Used() != 0 {
		t.Fatalf("available image page status=%d budget=%d, want 200 and released budget", available.Code, budget.Used())
	}
}

func TestProxyMediaPolicyScopesRedirectsWithInjectedTransport(t *testing.T) {
	const origin = testutil.MediaOrigin + "/photos/"
	for _, test := range []struct {
		name, target, location string
		status, hits           int
	}{
		{"allowed", origin + "entry.jpg", "https://edge.cdn.test/path/image.jpg", 200, 2},
		{"off_path", origin + "entry.jpg", "https://edge.cdn.test/other/image.jpg", 502, 1},
		{"off_port", "https://media.test:8443/photos/image.jpg", "", 403, 0},
		{"exact_no_subdomain", "https://edge.media.test/photos/image.jpg", "", 403, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var hits int
			h := New(Config{AllowedHosts: map[string]struct{}{"media.test/photos": {}, ".cdn.test/path": {}},
				UpstreamClient: &http.Client{Transport: cardRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits++
					header := make(http.Header)
					if hits == 1 {
						header.Set("Location", test.location)
						return &http.Response{StatusCode: 302, Header: header, Body: http.NoBody}, nil
					}
					if r.Header.Get("Referer") != "https://x.com/" {
						t.Fatal("redirect exposed the initial media destination")
					}
					header.Set("Content-Type", "image/jpeg")
					return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader("fixture"))}, nil
				})},
			})
			w := serveObserved(h, httptest.NewRequest(http.MethodGet, "/api/img?u="+url.QueryEscape(test.target), nil))
			if w.Code != test.status || hits != test.hits || strings.Contains(w.Body.String(), "edge.cdn.test") {
				t.Fatalf("status = %d, fetches = %d, body = %s", w.Code, hits, w.Body)
			}
		})
	}
}

func TestHLSRedirectedPlaybackAndChunkedRangeResource(t *testing.T) {
	const variant = "/assets/rendition/variant"
	const part = "/assets/rendition/segment"
	prefixSent := make(chan struct{})
	finish := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/entry/master.m3u8":
			http.Redirect(w, r, "/assets/master", http.StatusFound)
		case "/assets/master":
			w.Header().Set("Content-Type", "application/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nrendition/variant\n")
		case variant:
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:BYTERANGE=\"2@0\",URI=\"init\"\n#EXTINF:2,\nsegment\n#EXT-X-ENDLIST\n")
		case part:
			if r.Header.Get("Range") != "bytes=1-4" {
				http.Error(w, "missing requested byte range", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Range", "bytes 1-4/5")
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "bc")
			w.(http.Flusher).Flush()
			close(prefixSent)
			select {
			case <-finish:
				_, _ = io.WriteString(w, "de")
			case <-r.Context().Done():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	srv := httptest.NewServer(New(Config{AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
		UpstreamClient: testutil.MediaClient(upstream, testutil.MediaHost),
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 2 * time.Second}
	playlist := func(endpoint string) string {
		t.Helper()
		resp, err := client.Get(srv.URL + endpoint)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("playlist status = %d; headers = %v; read = %v", resp.StatusCode, resp.Header, err)
		}
		return string(body)
	}
	master := playlist("/api/hls?u=" + url.QueryEscape(testutil.MediaOrigin+"/entry/master.m3u8"))
	variantEndpoint := "/api/hls?u=" + url.QueryEscape(testutil.MediaOrigin+variant)
	if !strings.Contains(master, "\n"+variantEndpoint+"\n") {
		t.Fatalf("master did not use the redirect's base: %s", master)
	}
	body := playlist(variantEndpoint)
	resource := "/api/hls/resource?u=" + url.QueryEscape(testutil.MediaOrigin+part)
	if !strings.Contains(body, "\n"+resource+"\n") || !strings.Contains(body, `URI="/api/hls/resource?u=`+url.QueryEscape(testutil.MediaOrigin+"/assets/rendition/init")+`"`) {
		t.Fatalf("variant did not separate resources: %s", body)
	}
	req, err := http.NewRequest(http.MethodGet, srv.URL+resource, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=1-4")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 206 || resp.Header.Get("Content-Type") != "video/mp2t" || resp.Header.Get("Content-Range") != "bytes 1-4/5" || resp.ContentLength != -1 {
		t.Fatalf("resource status = %d; headers = %v; length = %d", resp.StatusCode, resp.Header, resp.ContentLength)
	}
	select {
	case <-prefixSent:
	case <-time.After(time.Second):
		t.Fatal("upstream did not flush its first chunk")
	}
	first := make([]byte, 2)
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "bc" {
		t.Fatalf("initial chunk = %q, %v", first, err)
	}
	close(finish)
	if rest, err := io.ReadAll(resp.Body); !bytes.Equal(rest, []byte("de")) || err != nil {
		t.Fatalf("last chunk = %q, %v", rest, err)
	}
}

func TestHLSRefusesUnscopedReferenceWithoutExposingIt(t *testing.T) {
	const source = testutil.MediaOrigin + "/hls/manifest"
	const rejected = "https://outside.test/private-reference"
	h := New(Config{AllowedHosts: map[string]struct{}{testutil.MediaHost + "/hls": {}},
		UpstreamClient: &http.Client{Transport: cardRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != source {
				t.Fatal("HLS manifest inspection must not fetch nested references")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("#EXTM3U\n#EXTINF:2,\n" + rejected + "\n"))}, nil
		})},
	})
	w := serveObserved(h, httptest.NewRequest(http.MethodGet, "/api/hls?u="+url.QueryEscape(source), nil))
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), rejected) {
		t.Fatalf("outside reference was not suppressed: status %d, response %q", w.Code, w.Body)
	}
}

func TestMediaDeliveryDistinguishesCommittedFailures(t *testing.T) {
	for _, test := range []struct {
		name, result                    string
		status, written                 int
		brokenRead, brokenWrite, cancel bool
	}{
		{"complete", "complete", 206, 4, false, false, false},
		{"read", "upstream_read", 206, 4, true, false, false},
		{"write", "downstream_write", 206, 2, false, true, false},
		{"peer_cancel", "canceled", 206, 2, false, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := captureHTTPLogs(t)
			h := New(Config{AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
				UpstreamClient: &http.Client{Transport: cardRoundTripFunc(func(*http.Request) (*http.Response, error) {
					var body io.Reader = strings.NewReader("data")
					if test.brokenRead {
						body = io.MultiReader(body, failResponseRead{})
					}
					return &http.Response{StatusCode: 206, ContentLength: 4, Body: io.NopCloser(body), Header: http.Header{"Content-Type": {"video/mp4"}}}, nil
				})},
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := httptest.NewRequest(http.MethodGet, "/api/video?u="+url.QueryEscape(testutil.MediaOrigin+"/private-media.mp4"), nil).WithContext(ctx)
			r.Header.Set("Range", "fixture-private-range")
			w := httptest.NewRecorder()
			var writer http.ResponseWriter = w
			if test.brokenWrite {
				writer = mediaWriteFailure{ResponseWriter: w, cancel: func() {
					if test.cancel {
						cancel()
					}
				}}
			}
			var aborted any
			func() {
				defer func() { aborted = recover() }()
				h.ServeHTTP(writer, r)
			}()
			if test.result == "complete" && aborted != nil || test.result != "complete" && aborted != http.ErrAbortHandler {
				t.Fatalf("abort = %v for %s", aborted, test.result)
			}
			events := readHTTPEvents(t, logs)
			if len(events) != 1 || w.Code != test.status || events[0]["media_result"] != test.result ||
				events[0]["media_bytes"] != float64(test.written) || events[0]["upstream_status"] != float64(test.status) ||
				events[0]["media_admitted"] != true || events[0]["media_attempts"] != float64(1) {
				t.Fatalf("delivery summary = %s", logs)
			}
			for _, forbidden := range []string{"private-media", "private-range", "private read", "private write"} {
				if strings.Contains(logs.String(), forbidden) {
					t.Fatalf("request details reached the log: %s", logs)
				}
			}
		})
	}
}

type mediaWriteFailure struct {
	http.ResponseWriter
	cancel func()
}

func (w mediaWriteFailure) Write(body []byte) (int, error) {
	n, _ := w.ResponseWriter.Write(body[:min(len(body), 2)])
	w.cancel()
	return n, errors.New("private write error")
}

func TestMediaDeliveryOversizeDoesNotWriteBeyondLimit(t *testing.T) {
	for _, test := range []struct{ body, want string }{{"12345", "oversize"}, {"1234", "complete"}} {
		var out bytes.Buffer
		n, result := copyMediaStream(context.Background(), &out, &http.Response{
			ContentLength: -1, Body: io.NopCloser(strings.NewReader(test.body)),
		}, 4, nil)
		if n != 4 || result != test.want || out.String() != "1234" {
			t.Fatalf("copy of %q: n=%d result=%q body=%q", test.body, n, result, out.String())
		}
	}
}
