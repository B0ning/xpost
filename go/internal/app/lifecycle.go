package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"xpost/internal/logging"
	"xpost/internal/workctx"
)

// lifecycle owns the cancellation and completion of work that can outlive
// HTTP requests. Its lock serializes admission with the start of shutdown.
type lifecycle struct {
	mu              sync.Mutex
	stopping        bool
	ctx             context.Context
	cancel          context.CancelFunc
	work            sync.WaitGroup
	done            chan struct{}
	admissionClosed chan struct{}
	abort           sync.Once
}

func newLifecycle() *lifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	return &lifecycle{ctx: ctx, cancel: cancel, done: make(chan struct{}), admissionClosed: make(chan struct{})}
}

func (s *server) admitBackground(parent context.Context) (context.Context, func(), bool) {
	if s.life == nil { // Standalone server fixtures keep request-independent work.
		return context.WithoutCancel(parent), func() {}, true
	}
	life := s.life
	life.mu.Lock()
	defer life.mu.Unlock()
	if life.stopping {
		return nil, nil, false
	}
	life.work.Add(1)
	return workctx.WithLifetime(parent, life.ctx), life.work.Done, true
}

// RunBackground is the Telegram scheduler for bounded work that must survive
// the end of an update but still participates in application shutdown.
func (s *server) RunBackground(parent context.Context, run func(context.Context)) bool {
	ctx, done, accepted := s.admitBackground(parent)
	if !accepted {
		return false
	}
	go func() {
		defer done()
		run(ctx)
	}()
	return true
}

func (s *server) updateQueues() [5]*updateQueue {
	return [5]*updateQueue{s.updates, s.fastUpdates, s.chosen, s.guestUpdates, s.fyTranslate}
}

// StopAdmission starts draining accepted work. It is safe to call repeatedly
// or concurrently with Shutdown and ServeHTTP.
func (s *server) StopAdmission() {
	life := s.life
	life.mu.Lock()
	defer life.mu.Unlock()
	if life.stopping {
		return
	}
	life.stopping = true
	close(life.admissionClosed)
	for _, q := range s.updateQueues() {
		if q != nil {
			q.stop()
		}
	}
	// Cancel active handlers immediately; waiting for them before cancellation
	// would deadlock the drain when an accepted operation is blocked on I/O.
	life.cancel()
	go func() {
		life.work.Wait()
		close(life.done)
	}()
}

// Shutdown waits for accepted work until ctx ends. On expiry it cancels
// in-flight I/O and workers discard jobs that have yet to start. A later call
// can wait for those workers to finish accounting for the remaining jobs.
func (s *server) Shutdown(ctx context.Context) error {
	started := time.Now()
	s.StopAdmission()
	life := s.life
	select {
	case <-life.done:
		return nil
	case <-ctx.Done():
		select {
		case <-life.done:
			return nil
		default:
		}
		life.abort.Do(func() {
			life.cancel()
			outcome, code := "canceled", "SHUTDOWN_CANCELED"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				outcome, code = "timeout", "SHUTDOWN_TIMEOUT"
			}
			s.metrics.shutdownAborts.Add(1)
			logging.Emit(ctx, slog.LevelWarn, "application drain interrupted", logging.Event{
				Name: "app_shutdown", Stage: "drain", Outcome: outcome, ErrorCode: code, Duration: time.Since(started),
			})
		})
		return ctx.Err()
	}
}
