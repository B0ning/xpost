package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"xpost/internal/logging"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/upstream"
)

func captureHTTPLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logs := new(bytes.Buffer)
	previous := logging.Default()
	logging.SetDefault(logging.New(logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	return logs
}

func readHTTPEvents(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var events []map[string]any
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for {
		var row map[string]any
		if err := decoder.Decode(&row); err != nil {
			if errors.Is(err, io.EOF) {
				return events
			}
			t.Fatal(err)
		}
		if row["event"] == "http_request" {
			events = append(events, row)
		}
	}
}

func serveObserved(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func assertHTTPReference(t *testing.T, response *httptest.ResponseRecorder, row map[string]any, status int, stage, outcome, code string) {
	t.Helper()
	headers := response.Result().Header
	requestID, traceID := headers.Get(requestIDHeader), headers.Get(traceIDHeader)
	if response.Code != status || requestID == "" || traceID == "" || headers.Get(errorCodeHeader) != code {
		t.Fatalf("status=%d code=%q request_id=%q trace_id=%q; want status=%d and code=%q with IDs", response.Code, headers.Get(errorCodeHeader), requestID, traceID, status, code)
	}
	if row["msg"] != "http request" || row["request_id"] != requestID || row["trace_id"] != traceID || row["status"] != float64(status) || row["stage"] != stage || row["outcome"] != outcome {
		t.Fatalf("terminal event does not match response: %#v", row)
	}
	if v, ok := row["duration_ms"].(float64); !ok || v < 0 {
		t.Fatalf("missing duration: %#v", row)
	}
	if v, _ := row["error_code"].(string); v != code {
		t.Fatalf("log code = %q, want %q", v, code)
	}
}

func TestHTTPReferencesOnRejectionBeforeParse(t *testing.T) {
	logs := captureHTTPLogs(t)
	for _, test := range []struct {
		name, target, stage, code string
		status                    int
		full, rate                bool
	}{
		{"missing url", "/api/tweet", "parse_full", "INVALID_URL", 400, false, false},
		{"invalid input", "/api/tweet?url=private-query", "parse_full", "INVALID_URL", 400, false, false},
		{"admission", "/api/tweet?quick=1&url=12345", "parse_quick", "BUSY", 503, true, false},
		{"read limiter", "/api/tweet?url=12345", "parse_full", "RATE_LIMITED", 429, false, true},
		{"image validation", "/api/img/private-path", "image", "BAD_REQUEST", 400, false, false},
		{"card validation", "/api/card/private-path", "card", "NOT_FOUND", 404, false, false},
		{"status validation", "/private-author/status/private-id", "status_page", "NOT_FOUND", 404, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs.Reset()
			store := trace.NewStore(1, 8)
			previousTrace := store.Start()
			s := &server{
				cfg:            Config{Build: "candidate", Traces: store, Tweets: service.New(service.Config{})},
				parseAdmission: make(chan struct{}, 1), readLimit: newReadLimiter(1, 1),
			}
			r := httptest.NewRequest(http.MethodGet, test.target, nil)
			r.Header.Set(requestIDHeader, "untrusted-request")
			r.Header.Set(traceIDHeader, previousTrace)
			r.Header.Set("Cookie", "credential=private-cookie")
			r.Header.Set("Authorization", "Bearer private-auth-value")
			if test.full {
				s.parseAdmission <- struct{}{}
			}
			if test.rate {
				s.readLimit.allow(s.clientIP(r), time.Now())
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/tweet", s.observeHTTP("tweet", "/api/tweet", s.admitParse(s.limitRead(s.tweet))))
			mux.HandleFunc("GET /api/img/{name}", s.observeHTTP("image", "/api/img/{name}", s.image))
			mux.HandleFunc("GET /api/card/{id}", s.observeHTTP("card", "/api/card/{id}", s.cardGet))
			mux.HandleFunc("GET /{user}/status/{id}", s.observeHTTP("status_page", "/{user}/status/{id}", s.tweetPage))
			response := serveObserved(mux, r)
			events := readHTTPEvents(t, logs)
			if len(events) != 1 {
				t.Fatalf("want one terminal event: %s", logs)
			}
			assertHTTPReference(t, response, events[0], test.status, test.stage, "rejected", test.code)
			id := response.Result().Header.Get(traceIDHeader)
			if id == previousTrace || response.Result().Header.Get(requestIDHeader) == "untrusted-request" || events[0]["build"] != "candidate" {
				t.Fatalf("trust boundary or build missing: %v %s", response.Header(), logs)
			}
			if _, ok := store.Snapshot(id); ok {
				t.Fatal("rejected input allocated a retained window")
			}
			if _, ok := store.Snapshot(previousTrace); !ok {
				t.Fatal("invalid traffic evicted the existing trace")
			}
			if strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), "untrusted-request") {
				t.Fatalf("request data reached process log: %s", logs)
			}
		})
	}
}

func TestHTTPDependencyFailureHasFindableCode(t *testing.T) {
	for _, test := range []struct {
		name, outcome, code string
		status              int
		err                 error
	}{
		{"timeout", "timeout", "IMAGE_TIMEOUT", 504, context.DeadlineExceeded},
		{"transport", "failed", "TWEET_FAILED", 502, errors.New("PRIVATE upstream echo of short key JQ")},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := captureHTTPLogs(t)
			store := trace.NewStore(2, 16)
			client := &http.Client{Transport: cardRoundTripFunc(func(_ *http.Request) (*http.Response, error) { return nil, test.err })}
			svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{
				FXBase: "https://mirror.test", VXBase: "https://mirror.test", FXFallback: "https://mirror.test",
				HTTPClient: client, Timeout: 2 * time.Second,
			}), FullBudget: 5 * time.Second})
			h := New(Config{Tweets: svc, Traces: store, UpstreamClient: client, AllowedHosts: map[string]struct{}{"media.test": {}}})
			path, stage := "/api/tweet?quick=1&url=12345", "parse_quick"
			if test.status == 504 {
				path, stage = "/api/img?u=https%3A%2F%2Fmedia.test%2Fprivate-file", "image"
			}
			response := serveObserved(h, httptest.NewRequest(http.MethodGet, path, nil))
			events := readHTTPEvents(t, logs)
			if len(events) != 1 {
				t.Fatalf("want one terminal event: %s", logs)
			}
			assertHTTPReference(t, response, events[0], test.status, stage, test.outcome, test.code)
			if !strings.Contains(response.Body.String(), test.code) {
				t.Fatalf("existing JSON API code missing: %s", response.Body)
			}
			local, _ := store.Lookup(response.Result().Header.Get(traceIDHeader))
			for _, out := range []string{logs.String(), response.Body.String(), string(local)} {
				if strings.Contains(out, "PRIVATE upstream") || strings.Contains(out, "short key") || strings.Contains(out, "mirror.test") || strings.Contains(out, "private-file") {
					t.Fatalf("transport error or destination leaked: %s", out)
				}
			}
		})
	}
}

func TestHTTPQuickFullContinuationAnd304(t *testing.T) {
	logs := captureHTTPLogs(t)
	store := trace.NewStore(16, 16)
	// A nonempty media slice has the same representation on the initial fetch
	// and cache hit; the service's existing clone uses nil for empty slices.
	svc := runtimeTweetService(t, func(id string) string {
		return cardTimeoutStatus(id, `,"media":{"all":[{"type":"photo","url":"https://pbs.twimg.com/media/fixture.jpg"}]}`, "")
	}, nil)
	h := New(Config{Tweets: svc, Traces: store})
	const raw = "/private-author/status/12345?comment=private-query"
	parse := func(raw, token, etag string, quick bool) *httptest.ResponseRecorder {
		uri := "/api/tweet?url=" + url.QueryEscape(raw)
		if quick {
			uri += "&quick=1"
		}
		r := httptest.NewRequest(http.MethodGet, uri, nil)
		r.Header.Set(requestIDHeader, "untrusted-request")
		r.Header.Set(traceIDHeader, "UNTRUSTD")
		if token != "" {
			r.Header.Set(traceContinuationHeader, token)
		}
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		return serveObserved(h, r)
	}
	quick := parse(raw, "", "", true)
	id, token, etag := quick.Result().Header.Get(traceIDHeader), quick.Result().Header.Get(traceContinuationHeader), quick.Result().Header.Get("ETag")
	if id == "" || token == "" || etag == "" || !strings.Contains(quick.Header().Get("Cache-Control"), "private") {
		t.Fatalf("missing quick references or private cache control: trace=%q continuation=%t etag=%q cache=%q", id, token != "", etag, quick.Header().Get("Cache-Control"))
	}
	full := parse(raw, token, "", false)
	unchangedFull := parse(raw, token, full.Header().Get("ETag"), false)
	unchangedQuick := parse(raw, "", etag, true)
	mismatched := parse("/status/54321", token, "", false)
	without := parse(raw, "", "", false)
	results := []struct {
		w              *httptest.ResponseRecorder
		stage, outcome string
		status         int
		same           bool
	}{
		{quick, "parse_quick", "responded", 200, true},
		{full, "parse_full", "responded", 200, true},
		{unchangedFull, "parse_full", "not_modified", 304, true},
		{unchangedQuick, "parse_quick", "not_modified", 304, false},
		{mismatched, "parse_full", "responded", 200, false},
		{without, "parse_full", "responded", 200, false},
	}
	seenRequests := make(map[string]bool)
	events := readHTTPEvents(t, logs)
	if len(events) != len(results) {
		t.Fatalf("expected one terminal per request: %s", logs)
	}
	for i, result := range results {
		assertHTTPReference(t, result.w, events[i], result.status, result.stage, result.outcome, "")
		headers := result.w.Result().Header
		if got := headers.Get(traceIDHeader); got == "UNTRUSTD" || (got == id) != result.same {
			t.Fatalf("request %d got wrong trace %q", i, got)
		}
		if req := headers.Get(requestIDHeader); req == "untrusted-request" || seenRequests[req] {
			t.Fatalf("request %d reused untrusted or existing request_id", i)
		} else {
			seenRequests[req] = true
		}
		if result.stage == "parse_full" && headers.Get(traceContinuationHeader) != "" {
			t.Fatal("Full unexpectedly renewed a continuation")
		}
		if result.status == 304 && result.w.Body.Len() != 0 {
			t.Fatal("304 has a body")
		}
	}
	if unchangedQuick.Header().Get(traceContinuationHeader) == "" {
		t.Fatal("quick 304 lost the replacement continuation")
	}
	rejectedContinuation := false
	for _, event := range events {
		if event["continuation_outcome"] == "rejected" {
			if event["continuation_reason"] != "invalid_signature" {
				t.Fatalf("unexpected continuation rejection reason: %#v", event)
			}
			rejectedContinuation = true
		}
	}
	if !rejectedContinuation {
		t.Fatal("mismatched continuation was not logged")
	}
	if strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), token) {
		t.Fatalf("URL or continuation reached the log: %s", logs)
	}
}

func TestContinuationValidationExpiryAndProcessKey(t *testing.T) {
	now := time.Unix(300_000, 0)
	key, other := newTraceContinuations(), newTraceContinuations()
	const traceID, tweetID, raw = "AB123CDF", "12345", "/i/article/98765"
	token := key.issue(traceID, tweetID, raw, now)
	if got, tweet, reason := key.verify(token, raw, now.Add(continuationTTL-time.Second)); got != traceID || tweet != tweetID || reason != "" {
		t.Fatal("valid token did not bind the resolved article result")
	}
	for _, test := range []struct {
		name, token, url, reason string
		at                       time.Time
		key                      *traceContinuations
	}{
		{"expired", token, raw, "expired", now.Add(continuationTTL), &key},
		{"other process", token, raw, "invalid_signature", now, &other},
		{"wrong post", token, "/status/12346", "invalid_signature", now, &key},
		{"invalid encoding", strings.Repeat("!", len(token)), raw, "invalid_format", now, &key},
		{"oversized", strings.Repeat("a", 1024), raw, "invalid_format", now, &key},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got, tweet, reason := test.key.verify(test.token, test.url, test.at); got != "" || tweet != "" || reason != test.reason {
				t.Fatalf("invalid token result = (%q, %q, %q), want reason %q", got, tweet, reason, test.reason)
			}
		})
	}
}

func TestHTTPProbeAndAdminReferenceBoundary(t *testing.T) {
	logs := captureHTTPLogs(t)
	h := New(Config{AdminPassword: "synthetic-admin", Tweets: fastTweets(t)})
	for _, path := range []string{"/api/version", "/api/health", "/not-an-app-route", "/admin/api/providers"} {
		resp := serveObserved(h, httptest.NewRequest(http.MethodGet, path, nil))
		for _, header := range []string{requestIDHeader, traceIDHeader, traceContinuationHeader} {
			if resp.Header().Get(header) != "" {
				t.Fatalf("%s exposed %s", path, header)
			}
		}
	}
	events := readHTTPEvents(t, logs)
	if len(events) != 1 || events[0]["stage"] != "admin" || events[0]["trace_id"] == nil || events[0]["request_id"] == nil || events[0]["outcome"] != "rejected" {
		t.Fatalf("expected only the private admin terminal: %s", logs)
	}
}

func TestHTTPRejectionSamplingLeavesDependencyFailures(t *testing.T) {
	logs := captureHTTPLogs(t)
	synctest.Test(t, func(t *testing.T) {
		s := &server{}
		run := func(status int, code string) {
			h := s.observeHTTP("image", "/api/img", func(w http.ResponseWriter, _ *http.Request) {
				writeError(w, status, code, "synthetic failure")
			})
			response := serveObserved(h, httptest.NewRequest(http.MethodGet, "/api/img", nil))
			if response.Result().Header.Get(traceIDHeader) == "" {
				t.Fatal("sampling removed the server response reference")
			}
		}
		for range rejectionsPerSecond + 2 {
			run(http.StatusBadRequest, "BAD_REQUEST")
		}
		for range 2 {
			run(http.StatusBadGateway, "UPSTREAM_ERROR")
		}
		run(http.StatusNotFound, "TWEET_NOT_FOUND")
		run(http.StatusNotFound, "CARD_NOT_FOUND")
		run(http.StatusTooManyRequests, "RATE_LIMITED")
		run(http.StatusServiceUnavailable, "BUSY")
		time.Sleep(time.Second)
		run(http.StatusBadRequest, "BAD_REQUEST")
		if got := s.rejectionLogs.suppressed.Load(); got != 2 {
			t.Fatalf("suppressed rejections = %d", got)
		}
	})
	got := make(map[string]int)
	for _, event := range readHTTPEvents(t, logs) {
		got[event["error_code"].(string)]++
	}
	if got["BAD_REQUEST"] != rejectionsPerSecond+1 || got["UPSTREAM_ERROR"] != 2 || got["RATE_LIMITED"] != 1 || got["BUSY"] != 1 ||
		got["TWEET_NOT_FOUND"] != 1 || got["CARD_NOT_FOUND"] != 1 {
		t.Fatalf("sampling took the wrong summaries: %v", got)
	}
}

func TestHTTPResponseIOIsNotDeliverySuccess(t *testing.T) {
	logs := captureHTTPLogs(t)
	s := &server{}
	h := s.observeHTTP("video", "/api/video", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.Copy(w, io.MultiReader(strings.NewReader("fixture"), failResponseRead{}))
	})
	response := serveObserved(h, httptest.NewRequest(http.MethodGet, "/api/video", nil))
	events := readHTTPEvents(t, logs)
	if response.Code != 206 || len(events) != 1 || events[0]["status"] != float64(206) || events[0]["outcome"] != "delivery_unknown" || events[0]["error_code"] != "RESPONSE_IO" || events[0]["request_id"] != response.Header().Get(requestIDHeader) || strings.Contains(logs.String(), "private read error") {
		t.Fatalf("failed copy incorrectly reported: %d %s", response.Code, logs)
	}
}

type failResponseRead struct{}

func (failResponseRead) Read([]byte) (int, error) { return 0, errors.New("private read error") }

func BenchmarkHTTPObservation(b *testing.B) {
	b.Setenv(logging.LevelEnv, "info")
	previous := logging.Default()
	logging.SetDefault(logging.New(io.Discard))
	b.Cleanup(func() { logging.SetDefault(previous) })
	s := &server{cfg: Config{Build: "benchmark"}}
	request := httptest.NewRequest(http.MethodGet, "/api/tweet?url=12345", nil)
	h := s.observeHTTP("tweet", "/api/tweet", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	})
	b.ReportAllocs()
	for b.Loop() {
		h.ServeHTTP(httptest.NewRecorder(), request)
	}
}
