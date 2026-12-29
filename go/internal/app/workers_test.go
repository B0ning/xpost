package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"xpost/internal/logging"
	"xpost/internal/metrics"
	"xpost/internal/trace"
	"xpost/internal/translate"
)

type privateUpdateHandler struct{ crash bool }

func (h privateUpdateHandler) Handle(_ context.Context, update map[string]any) error {
	value := update["message"].(string)
	if h.crash {
		panic(value)
	}
	return errors.New(value)
}

func TestUpdateDiagnosticsExcludePrivateDetails(t *testing.T) {
	t.Setenv(logging.LevelEnv, "info")
	previous := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	synctest.Test(t, func(t *testing.T) {
		update := map[string]any{"message": "private-chat-123 private-comment bot-secret"}
		for _, crash := range []bool{false, true} {
			h := privateUpdateHandler{crash: crash}
			handleUpdate(context.Background(), update, h, time.Second, &serverMetrics{})
			runUpdateWithDeadline(update, h, time.Second)
			synctest.Wait()
		}
	})
	out := logs.String()
	if strings.Contains(out, "private-") || strings.Contains(out, "bot-secret") || strings.Count(out, "handler_error") != 2 || strings.Count(out, "telegram update panicked") != 2 {
		t.Fatalf("unexpected worker diagnostics: %s", out)
	}
}

func TestWebParseTraceIsNotPublic(t *testing.T) {
	store := trace.NewStore(1, 10)
	h := New(Config{Tweets: fastTweets(t), Traces: store})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tweet?quick=1&url=/private-author/status/123456%3Fcomment%3Dprivate-input", nil))
	id := w.Header().Get(traceIDHeader)
	local, ok := store.Lookup(id)
	if id == "" || !ok || !bytes.Contains(local, []byte("quick=true")) || bytes.Contains(local, []byte("private-")) {
		t.Fatalf("missing or unsafe internal trace: %q %s", id, local)
	}
	for _, probe := range []struct{ method, id string }{{http.MethodGet, id}, {http.MethodHead, id}, {http.MethodGet, "UNKNOWN"}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(probe.method, "/api/trace/"+probe.id, nil))
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "quick=true") || strings.Contains(w.Body.String(), id) || w.Header().Get(traceIDHeader) != "" {
			t.Fatalf("anonymous %s got trace data: %d %v %s", probe.method, w.Code, w.Header(), w.Body)
		}
	}
}

type okHandler struct{ calls int }

func (h *okHandler) Handle(context.Context, map[string]any) error { h.calls++; return nil }

type failHandler struct{}

func (failHandler) Handle(context.Context, map[string]any) error { return errors.New("boom") }

func TestUpdateQueueRejectsWhenFull(t *testing.T) {
	metrics := &serverMetrics{}
	q := &updateQueue{ch: make(chan map[string]any, 1), metrics: metrics}
	if !q.submit(map[string]any{"update_id": 1}) {
		t.Fatal("first submit must be accepted")
	}
	if q.submit(map[string]any{"update_id": 2}) {
		t.Fatal("second submit must be rejected while the queue is full")
	}
	if got := metrics.updatesDropped.Load(); got != 1 {
		t.Fatalf("dropped=%d want 1", got)
	}
	if got := q.depth(); got != 1 {
		t.Fatalf("depth=%d want 1", got)
	}
}

func TestHandleUpdateCountsFailures(t *testing.T) {
	metrics := &serverMetrics{}
	handleUpdate(context.Background(), map[string]any{"update_id": 1}, failHandler{}, timeSecond(), metrics)
	if got := metrics.updatesFailed.Load(); got != 1 {
		t.Fatalf("failed=%d want 1", got)
	}
	if got := metrics.updatesDone.Load(); got != 0 {
		t.Fatalf("done=%d want 0", got)
	}
}

func TestHandleUpdateRecoversPanic(t *testing.T) {
	metrics := &serverMetrics{}
	handleUpdate(context.Background(), map[string]any{"update_id": 1}, panickingHandler{}, timeSecond(), metrics)
	if got := metrics.updatesFailed.Load(); got != 1 {
		t.Fatalf("panic not counted: failed=%d", got)
	}
}

func TestMetricsExposesQueueAndWorkerCounters(t *testing.T) {
	metrics := &serverMetrics{}
	metrics.updatesQueued.Add(2)
	metrics.cardsDone.Add(3)
	s := &server{
		metrics:     metrics,
		updates:     &updateQueue{ch: make(chan map[string]any, 4), metrics: metrics},
		fastUpdates: &updateQueue{ch: make(chan map[string]any, 4), metrics: metrics},
		chosen:      &updateQueue{ch: make(chan map[string]any, 4), metrics: metrics},
	}
	s.updates.ch <- map[string]any{}
	s.chosen.ch <- map[string]any{}
	rec := &responseRecorder{}
	s.metricsHandler(rec, nil)
	body := rec.body.String()
	for _, want := range []string{
		"xpost_log_write_failures_total",
		"xpost_http_rejection_logs_suppressed_total",
		"xpost_updates_queued_total 2",
		"xpost_webhook_queue_depth 1",
		"xpost_chosen_queue_depth 1",
		"xpost_cards_done_total 3",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

func TestMetricsExposesFailureCounters(t *testing.T) {
	sm := &serverMetrics{}
	s := &server{
		metrics:     sm,
		updates:     &updateQueue{ch: make(chan map[string]any, 4)},
		fastUpdates: &updateQueue{ch: make(chan map[string]any, 4)},
		chosen:      &updateQueue{ch: make(chan map[string]any, 4)},
	}
	upstreamBefore := metrics.UpstreamFailureCount(metrics.UpstreamStatus, metrics.ReasonError)
	translateBefore := metrics.TranslateFailureCount(metrics.TranslateTweet, metrics.ReasonError)
	metrics.IncUpstreamFailure(metrics.UpstreamStatus, metrics.ReasonError)
	metrics.IncTranslateFailure(metrics.TranslateTweet, metrics.ReasonError)

	rec := &responseRecorder{}
	s.metricsHandler(rec, nil)
	body := rec.body.String()
	for _, want := range []string{
		fmt.Sprintf(`xpost_upstream_failures_total{op="status",reason="error"} %d`, upstreamBefore+1),
		fmt.Sprintf(`xpost_translate_failures_total{stage="tweet",reason="error"} %d`, translateBefore+1),
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

func TestMetricsExposesTranslationFallbackCounters(t *testing.T) {
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer providerServer.Close()
	const apiKey = "metrics-secret-key"
	translator := translate.New(translate.Config{
		Base: providerServer.URL + "/v1", Key: apiKey, Model: "m",
		Timeout: time.Second, Client: providerServer.Client(),
	})
	if _, err := translator.Translate(context.Background(), "Metrics failure source."); err == nil {
		t.Fatal("expected translation failure")
	}
	fallbackMetrics := &serverMetrics{}
	s := &server{
		metrics: fallbackMetrics, translator: translator,
		updates:     &updateQueue{ch: make(chan map[string]any, 1), metrics: fallbackMetrics},
		fastUpdates: &updateQueue{ch: make(chan map[string]any, 1), metrics: fallbackMetrics},
		chosen:      &updateQueue{ch: make(chan map[string]any, 1), metrics: fallbackMetrics},
	}
	rec := &responseRecorder{}
	s.metricsHandler(rec, nil)
	body := rec.body.String()
	for _, want := range []string{
		"xpost_translate_attempts_total 1",
		"xpost_translate_success_total 0",
		"xpost_translate_provider_failures_total 1",
		"xpost_translate_fallbacks_total 0",
		"xpost_translate_cooldown_skips_total 0",
		`xpost_translate_provider_failures_by_class_total{error_class="auth"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
	for _, forbidden := range []string{apiKey, providerServer.URL} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("metrics leaked %q:\n%s", forbidden, body)
		}
	}
}

func timeSecond() time.Duration { return 1000 * time.Millisecond }

type responseRecorder struct {
	header http.Header
	body   strings.Builder
	code   int
}

func (r *responseRecorder) Header() http.Header {
	if r.header == nil {
		r.header = http.Header{}
	}
	return r.header
}
func (r *responseRecorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *responseRecorder) WriteHeader(code int)        { r.code = code }

func TestQueueForSeparatesInlineQueries(t *testing.T) {
	slow := &updateQueue{ch: make(chan map[string]any, 1)}
	fast := &updateQueue{ch: make(chan map[string]any, 1)}
	chosen := &updateQueue{ch: make(chan map[string]any, 1)}
	s := &server{updates: slow, fastUpdates: fast, chosen: chosen}
	if got := s.queueFor(map[string]any{"inline_query": map[string]any{}}); got != fast {
		t.Fatal("inline_query must use the fast queue")
	}
	if got := s.queueFor(map[string]any{"callback_query": map[string]any{}}); got != fast {
		t.Fatal("callback_query must use the fast queue")
	}
	if got := s.queueFor(map[string]any{"chosen_inline_result": map[string]any{}}); got != chosen {
		t.Fatal("chosen_inline_result must use the chosen queue")
	}
	if got := s.queueFor(map[string]any{"message": map[string]any{}}); got != slow {
		t.Fatal("message must use the slow queue")
	}
}

func TestLifecycleQueueDiscardsBufferedUpdatesAfterStop(t *testing.T) {
	life := newLifecycle()
	metrics := &serverMetrics{}
	handler := &shutdownQueueHandler{started: make(chan struct{}, 1)}
	queue := newLifecycleQueue(life, handler, metrics, 1, 2)
	s := &server{life: life, updates: queue, metrics: metrics}
	if !queue.submit(map[string]any{"id": 1}) || !queue.submit(map[string]any{"id": 2}) {
		t.Fatal("failed to enqueue test updates")
	}
	select {
	case <-handler.started:
	case <-time.After(time.Second):
		t.Fatal("first update did not start")
	}
	s.StopAdmission()
	select {
	case <-life.done:
	case <-time.After(time.Second):
		t.Fatal("lifecycle did not drain")
	}
	if got := handler.calls.Load(); got != 1 {
		t.Fatalf("handled updates = %d, want 1", got)
	}
	if got := metrics.updatesDropped.Load(); got != 1 {
		t.Fatalf("dropped updates = %d, want 1", got)
	}
}

type shutdownQueueHandler struct {
	started chan struct{}
	calls   atomic.Int32
}

func (h *shutdownQueueHandler) Handle(ctx context.Context, _ map[string]any) error {
	h.calls.Add(1)
	select {
	case h.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}
