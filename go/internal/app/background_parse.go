package app

import (
	"context"
	"log/slog"
	"sync"

	"xpost/internal/logging"
)

const maxBackgroundParses = 2

type backgroundParses struct {
	mu     sync.Mutex
	active map[string]string
}

func (p *backgroundParses) reserve(id string) (op, outcome, code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if op := p.active[id]; op != "" {
		return op, "joined", ""
	}
	if len(p.active) >= maxBackgroundParses {
		return "", "skipped", "BUSY"
	}
	if p.active == nil {
		p.active = make(map[string]string, maxBackgroundParses)
	}
	op = newHTTPID()
	p.active[id] = op
	return op, "", ""
}

func (p *backgroundParses) release(id string) {
	p.mu.Lock()
	delete(p.active, id)
	p.mu.Unlock()
}

func (s *server) skipBackgroundFull(ctx context.Context, outcome, code string) {
	logging.Emit(ctx, slog.LevelDebug, "background full not started", logging.Event{
		Name: "parse_enrichment", Stage: "background_full", Outcome: outcome, ErrorCode: code,
	})
}
