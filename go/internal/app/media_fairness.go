package app

import (
	"context"
	"sync"
)

const (
	// Leave one process-wide slot for a different client in each route class.
	mediaPerIPLimit   = 7
	cardPerIPLimit    = 1
	mediaPerIPEntries = 4096
)

type ipConcurrency struct {
	mu     sync.Mutex
	active map[string]int
	limit  int
}

type cardClientContextKey struct{}

func cardClient(ctx context.Context) string {
	if value, ok := ctx.Value(cardClientContextKey{}).(string); ok && value != "" {
		return value
	}
	return "unknown"
}

// Telegram fetches a quick preview card and the final export card from the
// same egress IP. Give each Telegram card variant its own bounded fairness
// bucket so the preview cannot reject the final card; ordinary web/OG cards keep
// one shared bucket per client.
func cardFairKey(ctx context.Context, policy cardPolicy) string {
	client := cardClient(ctx)
	if policy.telegramAlbum() {
		return client + "\x00" + string(policy)
	}
	return client
}

func newIPConcurrency(limit int) *ipConcurrency {
	return &ipConcurrency{active: make(map[string]int), limit: limit}
}

func (p *ipConcurrency) acquire(key string) (func(), bool) {
	if p == nil {
		return func() {}, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active[key] >= p.limit {
		return nil, false
	}
	if len(p.active) >= mediaPerIPEntries && p.active[key] == 0 {
		return nil, false
	}
	p.active[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if p.active[key] <= 1 {
				delete(p.active, key)
			} else {
				p.active[key]--
			}
			p.mu.Unlock()
		})
	}, true
}
