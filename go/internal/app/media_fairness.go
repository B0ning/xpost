package app

import "sync"

const (
	// Keep the historical HLS/video slot fanout intact while bounding each
	// client below the process-wide media budget when it is larger.
	mediaPerIPLimit   = 8
	mediaPerIPEntries = 4096
)

type ipConcurrency struct {
	mu     sync.Mutex
	active map[string]int
}

func newIPConcurrency() *ipConcurrency {
	return &ipConcurrency{active: make(map[string]int)}
}

func (p *ipConcurrency) acquire(key string) (func(), bool) {
	if p == nil {
		return func() {}, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active[key] >= mediaPerIPLimit {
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
