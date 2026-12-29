package app

import (
	"context"
	"net/http"
	"sync"
	"time"

	"xpost/internal/trace"
)

const (
	mediaTraceHeader = "X-Media-Trace-Link"
	mediaTraceTTL    = 5 * time.Minute
	maxMediaLinks    = 512
)

type mediaTraceLink struct {
	traceID string
	expires time.Time
}

// Opaque per-instance handles authorize correlation only, never log access.
// Use a fixed replacement ring; eviction and restarts mean uncorrelated media.
// Keys and parent IDs never enter a media URL or reach an upstream server.
type mediaTraceLinks struct {
	mu      sync.Mutex
	entries map[string]mediaTraceLink
	order   [maxMediaLinks]string
	next    int
}

func (s *server) setMediaTraceLink(w http.ResponseWriter, r *http.Request, ctx context.Context) {
	id := trace.ID(ctx)
	if r.Method != http.MethodGet || id == "" {
		return
	}
	token := newHTTPID()
	m := &s.mediaLinks
	m.mu.Lock()
	if m.entries == nil {
		m.entries = make(map[string]mediaTraceLink)
	}
	delete(m.entries, m.order[m.next])
	m.order[m.next] = token
	m.next = (m.next + 1) % len(m.order)
	m.entries[token] = mediaTraceLink{traceID: id, expires: time.Now().Add(mediaTraceTTL)}
	m.mu.Unlock()
	w.Header().Set(mediaTraceHeader, token)
}

func (s *server) mediaParent(r *http.Request, stage string, now time.Time) (id, outcome string) {
	switch stage {
	case "card", "image", "video", "hls":
	default:
		return "", ""
	}
	values := r.Header.Values(mediaTraceHeader)
	if len(values) == 0 {
		return "", "not_supplied"
	}
	if len(values) != 1 || len(values[0]) != 32 {
		return "", "unavailable"
	}
	m := &s.mediaLinks
	m.mu.Lock()
	item, ok := m.entries[values[0]]
	if ok && !now.Before(item.expires) {
		delete(m.entries, values[0])
		ok = false
	}
	m.mu.Unlock()
	if !ok {
		return "", "unavailable"
	}
	return item.traceID, "linked"
}
