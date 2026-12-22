package app

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

// readLimiter is a per-IP token bucket for the expensive read endpoints.
//
// `/api/tweet` and `/api/card` fan out to third-party mirrors and render PNGs;
// unlimited access lets one client exhaust upstream quotas and the render pool.
// The limit is deliberately generous: a page load makes a handful of requests,
// and the browser export posts a card of up to 8 MB.
type readLimiter struct {
	mu      sync.Mutex
	buckets map[string]*readBucket

	capacity   float64
	refillRate float64 // tokens per second
}

type readBucket struct {
	tokens float64
	at     time.Time
}

func newReadLimiter(capacity float64, perMinute float64) *readLimiter {
	return &readLimiter{
		buckets:    map[string]*readBucket{},
		capacity:   capacity,
		refillRate: perMinute / 60,
	}
}

// allow consumes one token, reporting whether the request may proceed and, when
// it may not, how long the caller should wait before retrying.
func (l *readLimiter) allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	bucket := l.buckets[key]
	if bucket == nil {
		bucket = &readBucket{tokens: l.capacity, at: now}
		l.buckets[key] = bucket
	}
	bucket.tokens += now.Sub(bucket.at).Seconds() * l.refillRate
	if bucket.tokens > l.capacity {
		bucket.tokens = l.capacity
	}
	bucket.at = now
	if bucket.tokens < 1 {
		wait := time.Duration((1 - bucket.tokens) / l.refillRate * float64(time.Second))
		if len(l.buckets) > 4000 {
			l.evictLocked()
		}
		return false, wait
	}
	bucket.tokens--
	if len(l.buckets) > 4000 {
		l.evictLocked()
	}
	return true, 0
}

// evictLocked drops one arbitrary bucket; the map is only a memory bound, so
// losing a bucket just resets that client's allowance.
func (l *readLimiter) evictLocked() {
	for key := range l.buckets {
		delete(l.buckets, key)
		break
	}
}

// limitRead is the middleware for the expensive upstream-backed read routes.
//
// It deliberately does NOT cover /api/card, /api/img, /api/video or /api/hls:
// Telegram itself fetches those to build a rich message, and a 429 there makes
// Telegram drop the whole message without reporting anything to the user.
// It answers 429 with Retry-After instead of doing the work.
func (s *server) limitRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if allowed, wait := s.readLimit.allow(s.clientIP(r), time.Now()); !allowed {
			seconds := int(wait.Seconds()) + 1
			w.Header().Set("retry-after", strconv.Itoa(seconds))
			writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "请求过于频繁，请稍后再试")
			return
		}
		next(w, r)
	}
}
