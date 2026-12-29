package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"xpost/internal/logging"
	"xpost/internal/metrics"
	"xpost/internal/telegram"
	"xpost/internal/translate"
)

const (
	updateWorkers      = 4
	updateQueueLen     = 64
	fastUpdateWorkers  = 4
	fastUpdateQueueLen = 64
	chosenWorkers      = 2
	chosenQueueLen     = 32
	// guestWorkers/QueueLen bound Telegram Guest Mode updates apart from
	// member messages and inline/chosen traffic.
	guestWorkers  = 2
	guestQueueLen = 32
	// fyTranslateWorkers/QueueLen bound explicit inline text translation apart
	// from the X chosen lane; app.Config can override both.
	fyTranslateWorkers  = 2
	fyTranslateQueueLen = 32
	updateDeadline      = 240 * time.Second
	cardSlots           = 2
	cardSlotWait        = 25 * time.Second
)

// serverMetrics is the small, dependency-free counter set exposed at /metrics.
// It avoids pulling in a metrics SDK while still making queue pressure and
// failures visible to an operator.
type serverMetrics struct {
	updatesQueued     atomic.Int64
	updatesDropped    atomic.Int64
	updatesDone       atomic.Int64
	updatesFailed     atomic.Int64
	updatesInFlight   atomic.Int64
	cardsQueued       atomic.Int64
	cardsWaitTimeouts atomic.Int64
	cardsActive       atomic.Int64
	cardsDone         atomic.Int64
	cardsFailed       atomic.Int64
	shutdownAborts    atomic.Int64
}

// updateQueue is a bounded worker pool for Telegram updates. The webhook
// enqueues and returns at once; when the queue is full the request is rejected
// with 503 so Telegram retries instead of the process spawning unbounded
// goroutines.
type updateQueue struct {
	ch      chan map[string]any
	handler updateHandler
	metrics *serverMetrics
}

func newUpdateQueue(handler updateHandler, metrics *serverMetrics, workers, size int) *updateQueue {
	q := &updateQueue{
		ch:      make(chan map[string]any, size),
		handler: handler,
		metrics: metrics,
	}
	for range workers {
		go q.work()
	}
	return q
}

func (q *updateQueue) work() {
	for update := range q.ch {
		q.metrics.updatesInFlight.Add(1)
		handleUpdate(context.Background(), update, q.handler, updateDeadline, q.metrics)
		q.metrics.updatesInFlight.Add(-1)
	}
}

func (q *updateQueue) submit(update map[string]any) bool {
	select {
	case q.ch <- update:
		q.metrics.updatesQueued.Add(1)
		return true
	default:
		q.metrics.updatesDropped.Add(1)
		return false
	}
}

func (q *updateQueue) depth() int {
	if q == nil {
		return 0
	}
	return len(q.ch)
}

// handleUpdate runs one update with a deadline and panic guard. It is
// synchronous so a bounded worker owns the whole job.
func handleUpdate(ctx context.Context, update map[string]any, handler updateHandler, deadline time.Duration, metrics *serverMetrics) {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	started := time.Now()
	kind := updateKind(update)
	defer func() {
		if recovered := recover(); recovered != nil {
			if metrics != nil {
				metrics.updatesFailed.Add(1)
			}
			logging.Error(ctx, "telegram update panicked", "kind", kind,
				"duration_ms", time.Since(started).Milliseconds(), "panic_type", fmt.Sprintf("%T", recovered))
		}
	}()
	if err := handler.Handle(ctx, update); err != nil {
		if metrics != nil {
			metrics.updatesFailed.Add(1)
		}
		// Transport errors can contain the full Bot API URL or response text.
		outcome := "handler_error"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			outcome = "timeout"
		case errors.Is(err, context.Canceled):
			outcome = "canceled"
		}
		logging.Warn(ctx, "telegram update failed", "kind", kind,
			"duration_ms", time.Since(started).Milliseconds(), "outcome", outcome)
		return
	}
	if metrics != nil {
		metrics.updatesDone.Add(1)
	} else {
		logging.Info(ctx, "telegram update handled", "kind", kind, "duration_ms", time.Since(started).Milliseconds())
	}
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
	write("xpost_updates_dropped_total", "Telegram updates rejected because the queue was full.", "counter", m.updatesDropped.Load())
	write("xpost_updates_done_total", "Telegram updates handled successfully.", "counter", m.updatesDone.Load())
	write("xpost_updates_failed_total", "Telegram updates that failed or panicked.", "counter", m.updatesFailed.Load())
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

// acquireCardSlot bounds concurrent Canvas renders. Waiting requests are
// cancelled by the caller's context or the slot timeout.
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

// queueFor keeps inline queries and callback taps off the slow parse lane so a
// few long chosen/message jobs cannot delay the inline result popup.
func (s *server) queueFor(update map[string]any) *updateQueue {
	switch updateKind(update) {
	case "inline_query", "callback_query":
		return s.fastUpdates
	case "chosen_inline_result":
		// Explicit inline text translation has its own bounded lane. Route it
		// before touching the X chosen queue so a slow Provider chain cannot
		// starve X deliveries and vice versa.
		if chosen, _ := update["chosen_inline_result"].(map[string]any); chosen != nil &&
			telegram.IsTextTranslateChosen(chosen) {
			return s.fyTranslate
		}
		// A chosen result is a user-visible delivery, not a background parse;
		// keep it off the slow lane without letting it block inline popups.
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
