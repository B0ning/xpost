package imageutil

import (
	"context"
	"errors"
	"sync"
)

var ErrDecodeBudget = errors.New("image decode budget exhausted")

// Budget bounds the estimated RGBA memory held by concurrent decoders. It is
// deliberately non-blocking: callers can return a retryable overload response
// instead of accumulating waiters while memory is constrained.
type Budget struct {
	mu   sync.Mutex
	max  int64
	used int64
}

func NewBudget(maxBytes int64) *Budget {
	if maxBytes <= 0 {
		return nil
	}
	return &Budget{max: maxBytes}
}

func (b *Budget) Reserve(ctx context.Context, pixels int64) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pixels <= 0 || pixels > (1<<62)/4 {
		return nil, ErrDecodeBudget
	}
	bytes := pixels * 4
	b.mu.Lock()
	defer b.mu.Unlock()
	if bytes > b.max || b.used > b.max-bytes {
		return nil, ErrDecodeBudget
	}
	b.used += bytes
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.used -= bytes
			b.mu.Unlock()
		})
	}, nil
}

func (b *Budget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}
