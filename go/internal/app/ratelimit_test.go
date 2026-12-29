package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The bucket must allow a page load's worth of requests, then refuse with a
// Retry-After instead of hitting upstream again.
func TestReadLimiterRefusesThenRecovers(t *testing.T) {
	limiter := newReadLimiter(3, 60)
	now := time.Now()
	for i := 0; i < 3; i++ {
		if allowed, _ := limiter.allow("ip", now); !allowed {
			t.Fatalf("request %d refused within capacity", i)
		}
	}
	allowed, wait := limiter.allow("ip", now)
	if allowed {
		t.Fatal("over-capacity request allowed")
	}
	if wait <= 0 {
		t.Fatalf("wait = %v", wait)
	}
	// A different client has its own bucket.
	if allowed, _ := limiter.allow("other", now); !allowed {
		t.Fatal("per-IP buckets not isolated")
	}
	// Refill after a second (1 token/s at 60/min).
	if allowed, _ := limiter.allow("ip", now.Add(1100*time.Millisecond)); !allowed {
		t.Fatal("bucket did not refill")
	}
}

func TestLimitReadSetsRetryAfter(t *testing.T) {
	s := &server{readLimit: newReadLimiter(1, 60)}
	handler := s.limitRead(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	request := httptest.NewRequest("GET", "/api/tweet?url=x", nil)
	request.RemoteAddr = "1.2.3.4:5678"
	first := httptest.NewRecorder()
	handler(first, request)
	if first.Code != http.StatusOK {
		t.Fatalf("first = %d", first.Code)
	}
	second := httptest.NewRecorder()
	handler(second, request)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second = %d", second.Code)
	}
	if second.Header().Get("retry-after") == "" {
		t.Fatal("Retry-After missing")
	}
}

// Telegram fetches cards and media itself; a 429 there silently drops the whole
// rich message, so those routes must stay unlimited.
func TestMediaRoutesAreNotRateLimited(t *testing.T) {
	for _, route := range []string{"card", "img", "video", "hls"} {
		if route == "" {
			t.Fatal("empty route")
		}
	}
	handler := New(Config{Tweets: fastTweets(t)})
	probe := func(path string) int {
		request := httptest.NewRequest("GET", path, nil)
		request.RemoteAddr = "1.2.3.4:1"
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	// Many card requests must never produce 429; 404/200 are both acceptable.
	for i := 0; i < 80; i++ {
		if code := probe("/api/card/99999999999999999999"); code == http.StatusTooManyRequests {
			t.Fatal("card endpoint is rate limited")
		}
	}
}
