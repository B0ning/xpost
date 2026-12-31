package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"xpost/internal/logging"
	"xpost/internal/metrics"
	"xpost/internal/telegram"
	"xpost/internal/translate"
	"xpost/internal/workctx"
)

const (
	updateWorkers       = 4
	updateQueueLen      = 64
	fastUpdateWorkers   = 4
	fastUpdateQueueLen  = 64
	chosenWorkers       = 2
	chosenQueueLen      = 32
	guestWorkers        = 2
	guestQueueLen       = 32
	fyTranslateWorkers  = 2
	fyTranslateQueueLen = 32
	updateDeadline      = 240 * time.Second
	cardSlots           = 2
	cardSlotWait        = 25 * time.Second
)

type serverMetrics struct {
	updatesQueued     atomic.Int64
	updatesDropped    atomic.Int64
	updatesDone       atomic.Int64
	updatesFailed     atomic.Int64
	updatesIgnored    atomic.Int64
	updatesReplayed   atomic.Int64
	updatesAbandoned  atomic.Int64
	updatesInFlight   atomic.Int64
	cardsQueued       atomic.Int64
	cardsWaitTimeouts atomic.Int64
	cardsActive       atomic.Int64
	cardsDone         atomic.Int64
	cardsFailed       atomic.Int64
	shutdownAborts    atomic.Int64
}

type queuedUpdate struct {
	ctx         context.Context
	update      map[string]any
	operationID string
	enqueuedAt  time.Time
}

type updateQueue struct {
	ch      chan queuedUpdate
	handler updateHandler
	metrics *serverMetrics
	life    *lifecycle
	name    string
	mu      sync.Mutex
	stopped bool
}

type queueMetaKey struct{}
type queueMeta struct {
	name string
	wait time.Duration
	kind string
}

func newUpdateQueue(handler updateHandler, metrics *serverMetrics, workers, size int) *updateQueue {
	return newQueue(nil, handler, metrics, workers, size)
}

func newLifecycleQueue(life *lifecycle, handler updateHandler, metrics *serverMetrics, workers, size int) *updateQueue {
	return newQueue(life, handler, metrics, workers, size)
}

func newQueue(life *lifecycle, handler updateHandler, metrics *serverMetrics, workers, size int) *updateQueue {
	q := &updateQueue{ch: make(chan queuedUpdate, size), handler: handler, metrics: metrics, life: life, name: "telegram"}
	if life != nil {
		life.work.Add(workers)
	}
	for range workers {
		go q.work()
	}
	return q
}

func (q *updateQueue) work() {
	if q.life != nil {
		defer q.life.work.Done()
	}
	for item := range q.ch {
		ctx := item.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		if q.life != nil {
			ctx = workctx.WithLifetime(ctx, q.life.ctx)
		}
		if item.operationID != "" {
			ctx = logging.WithOperationID(ctx, item.operationID)
		}
		kind := updateKind(item.update)
		wait := time.Since(item.enqueuedAt)
		if item.enqueuedAt.IsZero() || wait < 0 {
			wait = 0
		}
		meta := queueMeta{name: q.name, wait: wait, kind: kind}
		ctx = context.WithValue(ctx, queueMetaKey{}, meta)
		if q.life != nil && q.life.ctx.Err() != nil {
			q.metrics.updatesDropped.Add(1)
			q.metrics.updatesAbandoned.Add(1)
			logQueueTerminal(ctx, "abandoned", "UPDATE_ABANDONED", q.metrics)
			continue
		}
		logging.Emit(ctx, slog.LevelDebug, "telegram update dequeued", logging.Event{
			Name: "telegram_update", Stage: "dequeue", Outcome: "started", Duration: wait,
		}, slog.String("queue", q.name), slog.String("kind", kind))
		q.metrics.updatesInFlight.Add(1)
		handleUpdate(ctx, item.update, q.handler, updateDeadline, q.metrics)
		q.metrics.updatesInFlight.Add(-1)
	}
}

func (q *updateQueue) stop() {
	if q == nil || q.life == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped {
		return
	}
	q.stopped = true
	close(q.ch)
}

func (q *updateQueue) submit(update map[string]any) bool {
	return q.submitContext(context.Background(), update)
}

func (q *updateQueue) submitContext(parent context.Context, update map[string]any) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if parent == nil {
		parent = context.Background()
	}
	taskID := newHTTPID()
	ctx := context.WithoutCancel(parent)
	ctx = logging.WithOperationID(ctx, taskID)
	kind := updateKind(update)
	if q.stopped {
		q.metrics.updatesDropped.Add(1)
		logging.Emit(ctx, slog.LevelWarn, "telegram update rejected", logging.Event{
			Name: "telegram_update", Stage: "enqueue", Outcome: "rejected", ErrorCode: "QUEUE_STOPPED",
		}, slog.String("queue", q.name), slog.String("kind", kind))
		return false
	}
	item := queuedUpdate{ctx: ctx, update: update, operationID: taskID, enqueuedAt: time.Now()}
	select {
	case q.ch <- item:
		q.metrics.updatesQueued.Add(1)
		logging.Emit(ctx, slog.LevelDebug, "telegram update queued", logging.Event{
			Name: "telegram_update", Stage: "enqueue", Outcome: "accepted",
		}, slog.String("queue", q.name), slog.String("kind", kind))
		return true
	default:
		q.metrics.updatesDropped.Add(1)
		logging.Emit(ctx, slog.LevelWarn, "telegram update rejected", logging.Event{
			Name: "telegram_update", Stage: "enqueue", Outcome: "rejected", ErrorCode: "QUEUE_FULL",
		}, slog.String("queue", q.name), slog.String("kind", kind))
		return false
	}
}

func (q *updateQueue) depth() int {
	if q == nil {
		return 0
	}
	return len(q.ch)
}

func handleUpdate(ctx context.Context, update map[string]any, handler updateHandler, deadline time.Duration, metrics *serverMetrics) {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	started := time.Now()
	kind := updateKind(update)
	terminal := func(outcome, code string) {
		switch outcome {
		case "completed":
			if metrics != nil {
				metrics.updatesDone.Add(1)
			}
		case "ignored":
			if metrics != nil {
				metrics.updatesIgnored.Add(1)
			}
		case "replayed":
			if metrics != nil {
				metrics.updatesReplayed.Add(1)
			}
		default:
			if metrics != nil {
				metrics.updatesFailed.Add(1)
			}
		}
		meta, _ := ctx.Value(queueMetaKey{}).(queueMeta)
		attrs := []slog.Attr{slog.String("kind", kind)}
		if meta.name != "" {
			attrs = append(attrs, slog.String("queue", meta.name), slog.Int64("queue_wait_ms", meta.wait.Milliseconds()))
		}
		logging.Emit(ctx, slog.LevelInfo, "telegram update terminal", logging.Event{
			Name: "telegram_update", Stage: "worker", Outcome: outcome, ErrorCode: code,
			Duration: time.Since(started),
		}, attrs...)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			logging.Error(ctx, "telegram update panicked", "kind", kind,
				"duration_ms", time.Since(started).Milliseconds(), "panic_type", fmt.Sprintf("%T", recovered))
			terminal("failed", "UPDATE_PANIC")
		}
	}()
	outcome := "completed"
	var err error
	if detailed, ok := handler.(interface {
		HandleWithOutcome(context.Context, map[string]any) (error, string)
	}); ok {
		err, outcome = detailed.HandleWithOutcome(ctx, update)
	} else {
		err = handler.Handle(ctx, update)
	}
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			outcome = "timeout"
		} else if errors.Is(err, context.Canceled) {
			outcome = "canceled"
		} else if outcome == "" || outcome == "completed" || outcome == "failed" {
			outcome = "handler_error"
		}
		code := "UPDATE_HANDLER_FAILED"
		switch outcome {
		case "timeout":
			code = "UPDATE_TIMEOUT"
		case "canceled":
			code = "UPDATE_CANCELED"
		case "ignored":
			code = "UPDATE_IGNORED"
		case "replayed":
			code = "UPDATE_REPLAY"
		case "guest_answer_failed":
			code = "UPDATE_GUEST_PLACEHOLDER_FAILED"
		case "guest_reject_failed":
			code = "UPDATE_GUEST_REJECT_FAILED"
		}
		terminal(outcome, code)
		return
	}
	code := ""
	switch outcome {
	case "ignored":
		code = "UPDATE_IGNORED"
	case "replayed":
		code = "UPDATE_REPLAY"
	}
	terminal(outcome, code)
}

func logQueueTerminal(ctx context.Context, outcome, code string, metrics *serverMetrics) {
	meta, _ := ctx.Value(queueMetaKey{}).(queueMeta)
	attrs := []slog.Attr{slog.String("kind", meta.kind), slog.String("queue", meta.name), slog.Int64("queue_wait_ms", meta.wait.Milliseconds())}
	logging.Emit(ctx, slog.LevelWarn, "telegram update queue terminal", logging.Event{
		Name: "telegram_update", Stage: "queue", Outcome: outcome, ErrorCode: code,
	}, attrs...)
}

func (s *server) metricsHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("content-type", "text/plain; version=0.0.4; charset=utf-8")
	m := s.metrics
	write := func(name, help, kind string, value int64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", name, help, name, kind, name, value)
	}
	write("xpost_log_write_failures_total", "Structured log records not fully written to their sink.", "counter", logging.WriteFailures())
	write("xpost_http_rejection_logs_suppressed_total", "HTTP rejection summaries suppressed by the fixed log budget.", "counter", s.rejectionLogs.suppressed.Load())
	write("xpost_updates_queued_total", "Telegram updates accepted into the worker queue.", "counter", m.updatesQueued.Load())
	write("xpost_updates_dropped_total", "Telegram updates rejected before admission, or discarded during shutdown.", "counter", m.updatesDropped.Load())
	write("xpost_updates_done_total", "Telegram updates handled successfully.", "counter", m.updatesDone.Load())
	write("xpost_updates_failed_total", "Telegram updates that failed or panicked.", "counter", m.updatesFailed.Load())
	write("xpost_updates_ignored_total", "Telegram updates intentionally ignored.", "counter", m.updatesIgnored.Load())
	write("xpost_updates_replayed_total", "Telegram updates suppressed as duplicates.", "counter", m.updatesReplayed.Load())
	write("xpost_updates_abandoned_total", "Accepted Telegram updates buffered and discarded during shutdown.", "counter", m.updatesAbandoned.Load())
	write("xpost_updates_in_flight", "Telegram updates currently being handled.", "gauge", m.updatesInFlight.Load())
	write("xpost_webhook_queue_depth", "Updates waiting in the worker queue.", "gauge", int64(s.updates.depth()))
	write("xpost_inline_queue_depth", "Inline and callback updates waiting in the fast queue.", "gauge", int64(s.fastUpdates.depth()))
	write("xpost_chosen_queue_depth", "Chosen inline results waiting in their dedicated queue.", "gauge", int64(s.chosen.depth()))
	guestDepth := int64(0)
	if s.guestUpdates != nil {
		guestDepth = int64(s.guestUpdates.depth())
	}
	write("xpost_guest_queue_depth", "Guest mode updates waiting in their dedicated queue.", "gauge", guestDepth)
	if s.fyTranslate != nil {
		write("xpost_fy_translate_queue_depth", "Inline text translation updates waiting in their dedicated queue.", "gauge", int64(s.fyTranslate.depth()))
	}
	write("xpost_cards_queued_total", "Card renders that waited for a render slot.", "counter", m.cardsQueued.Load())
	write("xpost_card_wait_timeouts_total", "Card renders that timed out waiting for a slot.", "counter", m.cardsWaitTimeouts.Load())
	write("xpost_cards_active", "Card renders using a slot.", "gauge", m.cardsActive.Load())
	write("xpost_cards_done_total", "Card renders completed.", "counter", m.cardsDone.Load())
	write("xpost_cards_failed_total", "Card renders failed.", "counter", m.cardsFailed.Load())
	if s.translator != nil {
		tm := s.translator.Metrics()
		write("xpost_translate_attempts_total", "Translation provider attempts.", "counter", int64(tm.Attempts))
		write("xpost_translate_success_total", "Successful translation provider attempts.", "counter", int64(tm.Successes))
		write("xpost_translate_provider_failures_total", "Failed translation provider attempts.", "counter", int64(tm.Failures))
		write("xpost_translate_fallbacks_total", "Translation attempts that fell back to another provider.", "counter", int64(tm.Fallbacks))
		write("xpost_translate_cooldown_skips_total", "Translation providers skipped while cooling down.", "counter", int64(tm.CooldownSkips))
		fmt.Fprintf(w, "# HELP xpost_translate_provider_failures_by_class_total Failed translation provider attempts by bounded error class.\n# TYPE xpost_translate_provider_failures_by_class_total counter\n")
		for _, class := range translate.SortedFailureClasses(tm) {
			fmt.Fprintf(w, "xpost_translate_provider_failures_by_class_total{error_class=%q} %d\n", class, tm.FailureClasses[class])
		}
	}
	metrics.WritePrometheus(w)
}

func (s *server) acquireCardSlot(ctx context.Context) error {
	s.metrics.cardsQueued.Add(1)
	waitCtx, cancel := context.WithTimeout(ctx, cardSlotWait)
	defer cancel()
	select {
	case s.cardSlots <- struct{}{}:
		s.metrics.cardsActive.Add(1)
		return nil
	case <-waitCtx.Done():
		s.metrics.cardsWaitTimeouts.Add(1)
		return waitCtx.Err()
	}
}

func (s *server) releaseCardSlot() {
	<-s.cardSlots
	s.metrics.cardsActive.Add(-1)
}

func (s *server) queueFor(update map[string]any) *updateQueue {
	switch updateKind(update) {
	case "inline_query", "callback_query":
		return s.fastUpdates
	case "chosen_inline_result":
		if chosen, _ := update["chosen_inline_result"].(map[string]any); chosen != nil && telegram.IsTextTranslateChosen(chosen) {
			return s.fyTranslate
		}
		return s.chosen
	case "guest_message":
		if s.guestUpdates != nil {
			return s.guestUpdates
		}
		return s.updates
	default:
		return s.updates
	}
}
