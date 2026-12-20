package admin

import (
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type windowCounter struct {
	start time.Time
	count int
}

// windowLimiter is a fixed-window per-IP and global limiter. A request consumes
// both budgets only when both have room.
type windowLimiter struct {
	mu          sync.Mutex
	perIP       int
	global      int
	window      time.Duration
	ipCounters  map[string]*windowCounter
	globalCount windowCounter
}

func newWindowLimiter(perIP, global int, window time.Duration) *windowLimiter {
	return &windowLimiter{
		perIP:      perIP,
		global:     global,
		window:     window,
		ipCounters: map[string]*windowCounter{},
	}
}

func (l *windowLimiter) allow(ip string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ip == "" {
		ip = "unknown"
	}
	l.expireLocked(now)

	global := &l.globalCount
	if global.start.IsZero() || now.Before(global.start) || now.Sub(global.start) >= l.window {
		global.start = now
		global.count = 0
	}
	if global.count >= l.global {
		return false, l.window - now.Sub(global.start)
	}

	counter := l.ipCounters[ip]
	if counter == nil {
		counter = &windowCounter{}
		l.ipCounters[ip] = counter
	}
	if counter.start.IsZero() || now.Before(counter.start) || now.Sub(counter.start) >= l.window {
		counter.start = now
		counter.count = 0
	}
	if counter.count >= l.perIP {
		return false, l.window - now.Sub(counter.start)
	}

	global.count++
	counter.count++
	if len(l.ipCounters) > 2048 {
		l.evictLocked(now)
	}
	return true, 0
}

func (l *windowLimiter) expireLocked(now time.Time) {
	for key, counter := range l.ipCounters {
		if now.Before(counter.start) || now.Sub(counter.start) >= l.window {
			delete(l.ipCounters, key)
		}
	}
}

func (l *windowLimiter) evictLocked(now time.Time) {
	l.expireLocked(now)
	for key := range l.ipCounters {
		if len(l.ipCounters) <= 1024 {
			break
		}
		delete(l.ipCounters, key)
	}
}

func retryAfterSeconds(wait time.Duration) int {
	if wait <= 0 {
		return 1
	}
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}

func clientIP(r *http.Request) string {
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" {
		if first := strings.TrimSpace(strings.Split(forwarded, ",")[0]); first != "" {
			return first
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}
