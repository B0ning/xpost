package app

import (
	"bytes"
	"context"
	"encoding/json"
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
	q := &updateQueue{ch: make(chan queuedUpdate, 1), metrics: metrics}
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

type traceQueueHandler struct {
	seen chan string
}

func (h traceQueueHandler) Handle(ctx context.Context, update map[string]any) error {
	id := trace.ID(ctx)
	trace.Log(ctx, "queue-test", "handled")
	h.seen <- id + ":" + trace.Retention(ctx)
	return nil
}

func TestWebhookWorkerSharesTransportCorrelation(t *testing.T) {
	t.Setenv(logging.LevelEnv, "debug")
	t.Setenv(logging.FormatEnv, "json")
	previous := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	const token = "{{SECRET_telegram_worker_contract}}"
	store := trace.NewStore(10, 30)
	h := New(Config{TelegramToken: token, Traces: store})
	seen := make(chan string, 1)
	h.updates.handler = traceQueueHandler{seen: seen}
	request := httptest.NewRequest(http.MethodPost, "/tg/webhook", strings.NewReader(`{"update_id":31,"message":{"message_id":5,"chat":{"id":42,"type":"private"},"from":{"id":42},"text":"private body"}}`))
	request.Header.Set("x-telegram-bot-api-secret-token", h.telegram.Secret())
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("webhook = %d, want 200: %s", response.Code, response.Body.String())
	}
	select {
	case got := <-seen:
		if !strings.HasSuffix(got, ":not_tracked") {
			t.Fatalf("worker transport trace retention = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("webhook worker did not handle update")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := h.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	var enqueue, terminal, httpEvent map[string]any
	for {
		var row map[string]any
		if err := decoder.Decode(&row); err != nil {
			break
		}
		if row["event"] == "telegram_update" && row["stage"] == "enqueue" {
			enqueue = row
		}
		if row["event"] == "telegram_update" && row["stage"] == "worker" {
			terminal = row
		}
		if row["event"] == "http_request" && row["path"] == "/tg/webhook" {
			httpEvent = row
		}
	}
	if enqueue == nil || terminal == nil || httpEvent == nil {
		t.Fatalf("missing webhook/worker lifecycle records: %s", logs.String())
	}
	for _, field := range []string{"trace_id", "request_id", "operation_id"} {
		if enqueue[field] == nil || terminal[field] != enqueue[field] {
			t.Fatalf("%s not joined across enqueue and worker: enqueue=%#v worker=%#v", field, enqueue, terminal)
		}
	}
	if httpEvent["trace_id"] != enqueue["trace_id"] || httpEvent["request_id"] != enqueue["request_id"] {
		t.Fatalf("HTTP response and queue lifecycle not joined: http=%#v enqueue=%#v", httpEvent, enqueue)
	}
}

func TestQueuedUpdateKeepsTransportIDUntrackedUntilBusinessWork(t *testing.T) {
	store := trace.NewStore(10, 20)
	seen := make(chan string, 1)
	metrics := &serverMetrics{}
	q := &updateQueue{
		ch: make(chan queuedUpdate, 1), handler: traceQueueHandler{seen: seen},
		metrics: metrics, name: "webhook",
	}
	id := trace.NewID()
	parent := trace.WithID(context.Background(), id)
	if !q.submitContext(parent, map[string]any{"message": map[string]any{}}) {
		t.Fatal("submit rejected")
	}
	close(q.ch)
	workerDone := make(chan struct{})
	go func() {
		q.work()
		close(workerDone)
	}()
	select {
	case got := <-seen:
		if got != id+":not_tracked" {
			t.Fatalf("worker transport trace = %q, want %q", got, id+":not_tracked")
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not handle queued update")
	}
	select {
	case <-workerDone:
	case <-time.After(time.Second):
		t.Fatal("queue worker did not exit")
	}
	if _, tracked := store.Snapshot(id); tracked {
		t.Fatal("queue transport allocated a business trace before handler classification")
	}
	if metrics.updatesDone.Load() != 1 {
		t.Fatalf("done=%d want 1", metrics.updatesDone.Load())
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

type failedOutcomeHandler struct{}

func (failedOutcomeHandler) Handle(context.Context, map[string]any) error {
	return context.DeadlineExceeded
}
func (failedOutcomeHandler) HandleWithOutcome(context.Context, map[string]any) (error, string) {
	return context.DeadlineExceeded, "failed"
}

type deadlineNilHandler struct{}

func (deadlineNilHandler) Handle(ctx context.Context, _ map[string]any) error {
	<-ctx.Done()
	return nil
}

func TestHandleUpdateDeadlineWinsAfterHandlerReturnsNil(t *testing.T) {
	previous := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	metrics := &serverMetrics{}
	handleUpdate(context.Background(), map[string]any{"update_id": 1}, deadlineNilHandler{}, 10*time.Millisecond, metrics)
	if metrics.updatesDone.Load() != 0 || metrics.updatesFailed.Load() != 1 {
		t.Fatalf("done=%d failed=%d, want 0/1", metrics.updatesDone.Load(), metrics.updatesFailed.Load())
	}
	if !strings.Contains(logs.String(), `"outcome":"timeout"`) {
		t.Fatalf("timeout terminal missing: %s", logs.String())
	}
}

func TestHandleUpdateClassifiesFailedOutcomeTimeout(t *testing.T) {
	previous := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	metrics := &serverMetrics{}
	handleUpdate(context.Background(), map[string]any{"update_id": 1}, failedOutcomeHandler{}, time.Second, metrics)
	if got := metrics.updatesFailed.Load(); got != 1 {
		t.Fatalf("failed=%d, want 1", got)
	}
	if !strings.Contains(logs.String(), `"outcome":"timeout"`) {
		t.Fatalf("timeout outcome missing from worker terminal: %s", logs.String())
	}
}

func TestMetricsExposesQueueAndWorkerCounters(t *testing.T) {
	metrics := &serverMetrics{}
	metrics.updatesQueued.Add(2)
	metrics.cardsDone.Add(3)
	s := &server{
		metrics:     metrics,
		updates:     &updateQueue{ch: make(chan queuedUpdate, 4), metrics: metrics},
		fastUpdates: &updateQueue{ch: make(chan queuedUpdate, 4), metrics: metrics},
		chosen:      &updateQueue{ch: make(chan queuedUpdate, 4), metrics: metrics},
	}
	s.updates.ch <- queuedUpdate{update: map[string]any{}}
	s.chosen.ch <- queuedUpdate{update: map[string]any{}}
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
		updates:     &updateQueue{ch: make(chan queuedUpdate, 4)},
		fastUpdates: &updateQueue{ch: make(chan queuedUpdate, 4)},
		chosen:      &updateQueue{ch: make(chan queuedUpdate, 4)},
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
		updates:     &updateQueue{ch: make(chan queuedUpdate, 1), metrics: fallbackMetrics},
		fastUpdates: &updateQueue{ch: make(chan queuedUpdate, 1), metrics: fallbackMetrics},
		chosen:      &updateQueue{ch: make(chan queuedUpdate, 1), metrics: fallbackMetrics},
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
	slow := &updateQueue{ch: make(chan queuedUpdate, 1)}
	fast := &updateQueue{ch: make(chan queuedUpdate, 1)}
	chosen := &updateQueue{ch: make(chan queuedUpdate, 1)}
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

func TestStoppedQueueAdmissionIsNotBufferedAbandonment(t *testing.T) {
	life := newLifecycle()
	metrics := &serverMetrics{}
	queue := &updateQueue{ch: make(chan queuedUpdate, 1), metrics: metrics, life: life, name: "webhook"}
	queue.stop()
	if queue.submit(map[string]any{"message": map[string]any{}}) {
		t.Fatal("stopped queue accepted work")
	}
	if got := metrics.updatesDropped.Load(); got != 1 {
		t.Fatalf("dropped=%d, want 1", got)
	}
	if got := metrics.updatesAbandoned.Load(); got != 0 {
		t.Fatalf("abandoned=%d, want 0 for rejected admission", got)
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
	if got := metrics.updatesAbandoned.Load(); got != 1 {
		t.Fatalf("abandoned updates = %d, want 1", got)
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

type guestRejectOutcomeHandler struct{}

func (guestRejectOutcomeHandler) Handle(context.Context, map[string]any) error {
	return errors.New("guest rejection answer failed")
}
func (guestRejectOutcomeHandler) HandleWithOutcome(context.Context, map[string]any) (error, string) {
	return errors.New("guest rejection answer failed"), "guest_reject_failed"
}

func TestHandleUpdateClassifiesGuestRejectFailure(t *testing.T) {
	var logs bytes.Buffer
	previous := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	metrics := &serverMetrics{}
	handleUpdate(context.Background(), map[string]any{"update_id": 1}, guestRejectOutcomeHandler{}, timeSecond(), metrics)
	if metrics.updatesFailed.Load() != 1 {
		t.Fatalf("failed=%d, want 1", metrics.updatesFailed.Load())
	}
	if !strings.Contains(logs.String(), `"error_code":"UPDATE_GUEST_REJECT_FAILED"`) ||
		!strings.Contains(logs.String(), `"outcome":"guest_reject_failed"`) {
		t.Fatalf("guest rejection terminal missing: %s", logs.String())
	}
}
