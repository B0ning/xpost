package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/metrics"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/upstream"
)

func TestTweetAPIRejectsInvalidTargets(t *testing.T) {
	h := New(Config{Tweets: service.New(service.Config{})})
	for _, input := range []string{
		"https://example.test/alice/status/12345",
		"https://x.com/alice/status/12345extra",
		"https://x.com/?next=https://x.com/alice/status/12345",
		"/i/article/123456789012345678901",
	} {
		w := httptest.NewRecorder()
		target := "/api/tweet?quick=1&url=" + url.QueryEscape(input)
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":"INVALID_URL"`) {
			t.Errorf("url=%q: HTTP %d: %s", input, w.Code, w.Body)
		}
	}
}
func TestHTTPParseAndOGDistinguishUpstreamOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, code, outcome string
		want                int
		reason              metrics.FailureReason
	}{
		{"timeout", "TWEET_TIMEOUT", "timeout", http.StatusGatewayTimeout, metrics.ReasonTimeout},
		{"missing", "TWEET_NOT_FOUND", "not_found", http.StatusNotFound, metrics.ReasonNotFound},
		{"transient", "TWEET_FAILED", "error", http.StatusBadGateway, metrics.ReasonError},
		{"canceled", "TWEET_CANCELED", "canceled", 499, metrics.ReasonCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureHTTPLogs(t)
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch tc.name {
				case "timeout":
					<-r.Context().Done()
				case "missing":
					http.NotFound(w, r)
				default:
					w.WriteHeader(http.StatusForbidden)
				}
			}))
			defer fake.Close()
			store := trace.NewStore(10, 128)
			svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{
				FXBase: fake.URL, FXFallback: fake.URL, VXBase: fake.URL, ArticleMirror: fake.URL,
				HTTPClient: fake.Client(), Budget: 40 * time.Millisecond, ArticleBudget: 40 * time.Millisecond,
			})})
			h := New(Config{Tweets: svc, Traces: store})
			beforeStatus := metrics.UpstreamFailureCount(metrics.UpstreamStatus, tc.reason)
			beforeArticle := metrics.UpstreamFailureCount(metrics.UpstreamArticle, tc.reason)
			for _, target := range []string{"/api/tweet?url=12345", "/alice/status/12345", "/api/tweet?url=/i/article/12346", "/i/article/12346"} {
				r := httptest.NewRequest(http.MethodGet, target, nil)
				r.Header.Set("User-Agent", "TelegramBot (like TwitterBot)")
				if tc.name == "canceled" {
					ended, cancel := context.WithCancel(r.Context())
					cancel()
					r = r.WithContext(ended)
				}
				logs.Reset()
				w := serveObserved(h, r)
				id := w.Result().Header.Get(traceIDHeader)
				events := readHTTPEvents(t, logs)
				if len(events) != 1 {
					t.Fatalf("%s did not log one HTTP terminal event: %s", target, logs)
				}
				stage, outcome := "status_page", tc.outcome
				if strings.HasPrefix(target, "/api/") {
					stage = "parse_full"
				} else if strings.HasPrefix(target, "/i/article/") {
					stage = "article_page"
				}
				switch outcome {
				case "error":
					outcome = "failed"
				case "not_found":
					outcome = "rejected"
				}
				assertHTTPReference(t, w, events[0], tc.want, stage, outcome, tc.code)
				if strings.HasPrefix(target, "/api/") {
					if !strings.Contains(w.Body.String(), tc.code) {
						t.Fatalf("missing controlled error code %s: %s", tc.code, w.Body)
					}
				}
				record, _ := store.Lookup(id)
				want := fmt.Sprintf("outcome=%s error_code=%s status=%d", tc.outcome, tc.code, tc.want)
				if !strings.Contains(string(record), want) {
					t.Fatalf("trace disagrees with HTTP: %s", record)
				}
				if target == "/api/tweet?url=/i/article/12346" && tc.name != "canceled" && !strings.Contains(string(record), `"stage":"upstream-article"`) {
					t.Fatalf("article lookup did not retain the caller's trace: %s", record)
				}
			}
			wantStatus, wantArticle := int64(2), int64(2)
			if tc.name == "missing" {
				wantArticle = 1
			} else if tc.name == "canceled" {
				wantStatus, wantArticle = 0, 0 // No upstream attempt.
			}
			if got := metrics.UpstreamFailureCount(metrics.UpstreamStatus, tc.reason) - beforeStatus; got != wantStatus {
				t.Fatalf("status failures=%d, want %d", got, wantStatus)
			}
			if got := metrics.UpstreamFailureCount(metrics.UpstreamArticle, tc.reason) - beforeArticle; got != wantArticle {
				t.Fatalf("article failures=%d, want %d", got, wantArticle)
			}
		})
	}
}

func TestTweetAPIThreadFlagsAvoidHiddenRequestsAndShareBase(t *testing.T) {
	for _, tc := range []struct {
		flags           string
		parents, quotes int
	}{{"f", 0, 1}, {"s", 1, 0}, {"fs", 0, 0}} {
		t.Run(tc.flags, func(t *testing.T) {
			var mu sync.Mutex
			hits := map[string]int{}
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.URL.Path, "/2/status/")
				w.Header().Set("Content-Type", "application/json")
				mu.Lock()
				hits[id]++
				mu.Unlock()
				if id == "12345" {
					_, _ = io.WriteString(w, `{"status":{"id":"12345","text":"主帖","replying_to":{"status":"12346"},"quote":{"id":"12347","text":"引用"}}}`)
				} else {
					_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"text":"完整上下文"}}`, id)
				}
			}))
			defer fake.Close()
			svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{FXBase: fake.URL, HTTPClient: fake.Client()})})
			h := New(Config{Tweets: svc})
			get := func(query string) string {
				t.Helper()
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tweet?url=12345"+query, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("%s: HTTP %d: %s", query, w.Code, w.Body)
				}
				return w.Body.String()
			}
			if quick := get("&flags=" + tc.flags + "&quick=1"); strings.Contains(quick, "translationPending") != (tc.flags != "fs") {
				t.Fatalf("quick enrichment did not follow flags: %s", quick)
			}
			view := get("&flags=" + tc.flags)
			if strings.Contains(view, `"standalone":true`) || strings.Contains(view, `"parent":`) != (tc.parents > 0) ||
				strings.Contains(view, `"quote":`) != (tc.quotes > 0) {
				t.Fatalf("reduced response disagrees with flags=%s: %s", tc.flags, view)
			}
			mu.Lock()
			parentHits, quoteHits := hits["12346"], hits["12347"]
			mu.Unlock()
			if parentHits != tc.parents || quoteHits != tc.quotes || svc.CachedFull("12345") != nil {
				t.Fatalf("hidden work ran or polluted Full: parent=%d quote=%d", parentHits, quoteHits)
			}
			full := get("")
			if !strings.Contains(full, `"parent":`) || !strings.Contains(full, `"quote":`) {
				t.Fatalf("full response reused reduced view: %s", full)
			}
			mu.Lock()
			defer mu.Unlock()
			if hits["12345"] != 1 || hits["12346"] != 1 || hits["12347"] != 1 {
				t.Fatalf("switching views did not reuse shared Base: %+v", hits)
			}
		})
	}
}
