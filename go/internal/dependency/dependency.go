// Package dependency bounds shared outbound work independently of HTTP and
// Telegram admission. Background enrichment cannot borrow reserved capacity.
package dependency

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

var ErrLimit = errors.New("dependency capacity exhausted")

func (k Kind) String() string {
	if int(k) >= 0 && int(k) < len(names) {
		return names[k]
	}
	return "unknown"
}

type backgroundKey struct{}

func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

type Kind uint8

const (
	Mirror Kind = iota
	Provider
)

var pools = [...]pool{
	{total: make(chan struct{}, 24), background: make(chan struct{}, 4)},
	{total: make(chan struct{}, 12), background: make(chan struct{}, 2)},
}
var names = [...]string{"mirror", "provider"}
var buckets = [...]time.Duration{50 * time.Millisecond, 200 * time.Millisecond, time.Second, 5 * time.Second, 15 * time.Second}

type pool struct {
	total, background chan struct{}
	rejected          atomic.Int64
	rateLimited       atomic.Int64
	count             atomic.Int64
	nanos             atomic.Int64
	buckets           [len(buckets)]atomic.Int64
}

// Acquire waits only for the caller's remaining budget, capped at a short
// interval. The returned release covers response consumption, not just headers.
func (k Kind) Acquire(ctx context.Context) (func(httpStatus int), error) {
	p := &pools[k]
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bg, _ := ctx.Value(backgroundKey{}).(bool)
	if bg {
		select {
		case p.background <- struct{}{}:
		default:
			p.rejected.Add(1)
			return nil, ErrLimit
		}
	}
	if err := p.acquire(ctx); err != nil {
		if bg {
			<-p.background
		}
		return nil, err
	}
	started := time.Now()
	return func(status int) {
		<-p.total
		if bg {
			<-p.background
		}
		if status == 429 {
			p.rateLimited.Add(1)
		}
		elapsed := time.Since(started)
		p.nanos.Add(int64(elapsed))
		for i, bound := range buckets {
			if elapsed <= bound {
				p.buckets[i].Add(1)
				break
			}
		}
		p.count.Add(1)
	}, nil
}

func (p *pool) acquire(ctx context.Context) error {
	select {
	case p.total <- struct{}{}:
		return nil
	default:
	}
	wait := time.NewTimer(500 * time.Millisecond)
	defer wait.Stop()
	select {
	case p.total <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-wait.C:
		p.rejected.Add(1)
		return ErrLimit
	}
}

func WritePrometheus(w io.Writer) {
	fmt.Fprintln(w, "# TYPE xpost_dependency_in_flight gauge\n# TYPE xpost_dependency_admission_rejected_total counter\n# TYPE xpost_dependency_remote_429_total counter\n# TYPE xpost_dependency_duration_seconds histogram")
	for i, name := range names {
		p := &pools[i]
		fmt.Fprintf(w, "xpost_dependency_in_flight{dependency=%q} %d\nxpost_dependency_admission_rejected_total{dependency=%q} %d\nxpost_dependency_remote_429_total{dependency=%q} %d\n", name, len(p.total), name, p.rejected.Load(), name, p.rateLimited.Load())
		var count int64
		for j, bound := range buckets {
			count += p.buckets[j].Load()
			fmt.Fprintf(w, "xpost_dependency_duration_seconds_bucket{dependency=%q,le=%q} %d\n", name, fmt.Sprint(bound.Seconds()), count)
		}
		fmt.Fprintf(w, "xpost_dependency_duration_seconds_bucket{dependency=%q,le=\"+Inf\"} %d\nxpost_dependency_duration_seconds_count{dependency=%q} %d\nxpost_dependency_duration_seconds_sum{dependency=%q} %g\n", name, p.count.Load(), name, p.count.Load(), name, float64(p.nanos.Load())/float64(time.Second))
	}
}
