package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/telegram"
)

func newManualQueue(size int, metrics *serverMetrics) *updateQueue {
	return &updateQueue{ch: make(chan queuedUpdate, size), metrics: metrics}
}

func fyChosenUpdate(resultID, query string) map[string]any {
	return map[string]any{"update_id": json.Number("100"), "chosen_inline_result": map[string]any{
		"result_id": resultID, "query": query, "inline_message_id": "im-fy-routing",
	}}
}

func xChosenUpdate() map[string]any {
	return map[string]any{"update_id": json.Number("101"), "chosen_inline_result": map[string]any{
		"result_id": "xpost-s123456", "query": "https://x.com/alice/status/123456", "inline_message_id": "im-x-routing",
	}}
}

func TestQueueForRoutesTextTranslationToDedicatedQueue(t *testing.T) {
	metrics := &serverMetrics{}
	slow := newManualQueue(1, metrics)
	fast := newManualQueue(1, metrics)
	chosen := newManualQueue(1, metrics)
	fy := newManualQueue(1, metrics)
	s := &server{updates: slow, fastUpdates: fast, chosen: chosen, fyTranslate: fy}

	for name, update := range map[string]map[string]any{
		"result id":    fyChosenUpdate("xpost-tABC12345.deadbeef", "fy hello"),
		"query only":   fyChosenUpdate("legacy-id", "FY hello"),
		"fy lowercase": fyChosenUpdate("xpost-t", "fy"),
	} {
		if got := s.queueFor(update); got != fy {
			t.Fatalf("%s routed to %p, want fyTranslate %p", name, got, fy)
		}
	}
	if got := s.queueFor(xChosenUpdate()); got != chosen {
		t.Fatalf("X chosen routed to %p, want chosen %p", got, chosen)
	}
	if got := s.queueFor(map[string]any{"inline_query": map[string]any{}}); got != fast {
		t.Fatal("inline query must keep using the fast queue")
	}
	if got := s.queueFor(map[string]any{"callback_query": map[string]any{}}); got != fast {
		t.Fatal("callback query must keep using the fast queue")
	}
	if got := s.queueFor(map[string]any{"message": map[string]any{}}); got != slow {
		t.Fatal("message must keep using the slow queue")
	}
}

func TestTextTranslationQueuesDoNotBlockEachOther(t *testing.T) {
	metrics := &serverMetrics{}
	chosen := newManualQueue(1, metrics)
	fy := newManualQueue(1, metrics)
	s := &server{chosen: chosen, fyTranslate: fy}

	// Filled X chosen queue must not reject or reroute fy chosen updates.
	if !chosen.submit(xChosenUpdate()) {
		t.Fatal("first X chosen should fill the chosen queue")
	}
	if chosen.submit(xChosenUpdate()) {
		t.Fatal("second X chosen should be rejected while chosen is full")
	}
	fyUpdate := fyChosenUpdate("xpost-tABC12345.deadbeef", "fy hello")
	if got := s.queueFor(fyUpdate); got != fy || !fy.submit(fyUpdate) {
		t.Fatal("full chosen queue blocked fy chosen routing")
	}

	// Filled fy queue must not reject or reroute X chosen updates.
	chosenFresh := newManualQueue(1, metrics)
	fyFull := newManualQueue(1, metrics)
	s = &server{chosen: chosenFresh, fyTranslate: fyFull}
	if !fyFull.submit(fyUpdate) {
		t.Fatal("first fy update should fill fyTranslate")
	}
	if fyFull.submit(fyUpdate) {
		t.Fatal("second fy update should be rejected while fyTranslate is full")
	}
	xUpdate := xChosenUpdate()
	if got := s.queueFor(xUpdate); got != chosenFresh || !chosenFresh.submit(xUpdate) {
		t.Fatal("full fyTranslate blocked X chosen routing")
	}
}

type queueIsolationHandler struct {
	fyBlock   <-chan struct{}
	xBlock    <-chan struct{}
	fyStarted chan struct{}
	fyDone    chan struct{}
	xStarted  chan struct{}
	xDone     chan struct{}
	fastDone  chan struct{}
}

func signalTestChannel(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (h *queueIsolationHandler) Handle(ctx context.Context, update map[string]any) error {
	switch updateKind(update) {
	case "chosen_inline_result":
		chosen, _ := update["chosen_inline_result"].(map[string]any)
		if telegram.IsTextTranslateChosen(chosen) {
			signalTestChannel(h.fyStarted)
			if h.fyBlock != nil {
				select {
				case <-h.fyBlock:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			signalTestChannel(h.fyDone)
			return nil
		}
		signalTestChannel(h.xStarted)
		if h.xBlock != nil {
			select {
			case <-h.xBlock:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		signalTestChannel(h.xDone)
	case "inline_query":
		signalTestChannel(h.fastDone)
	}
	return nil
}

func waitQueueSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func closeTestChannel(ch chan struct{}, once *sync.Once) {
	once.Do(func() { close(ch) })
}

func TestTextTranslationRealWorkerIsolation(t *testing.T) {
	t.Run("slow fy does not block X or fast queues", func(t *testing.T) {
		metrics := &serverMetrics{}
		fyBlock := make(chan struct{})
		var release sync.Once
		t.Cleanup(func() { closeTestChannel(fyBlock, &release) })
		handler := &queueIsolationHandler{
			fyBlock:   fyBlock,
			fyStarted: make(chan struct{}, 4), fyDone: make(chan struct{}, 4),
			xDone: make(chan struct{}, 4), fastDone: make(chan struct{}, 4),
		}
		s := &server{
			updates:     newUpdateQueue(handler, metrics, 1, 4),
			fastUpdates: newUpdateQueue(handler, metrics, 1, 4),
			chosen:      newUpdateQueue(handler, metrics, 1, 4),
			fyTranslate: newUpdateQueue(handler, metrics, 1, 4),
		}
		fyUpdate := fyChosenUpdate("xpost-tABC12345.deadbeef", "fy hello")
		if got := s.queueFor(fyUpdate); got != s.fyTranslate || !got.submit(fyUpdate) {
			t.Fatal("fy chosen did not enter fyTranslate")
		}
		waitQueueSignal(t, handler.fyStarted, "slow fy handler start")

		xUpdate := xChosenUpdate()
		if got := s.queueFor(xUpdate); got != s.chosen || !got.submit(xUpdate) {
			t.Fatal("X chosen did not enter chosen while fy was blocked")
		}
		waitQueueSignal(t, handler.xDone, "X chosen completion while fy is blocked")

		inlineUpdate := map[string]any{"inline_query": map[string]any{"id": "q", "query": "fy hello"}}
		if got := s.queueFor(inlineUpdate); got != s.fastUpdates || !got.submit(inlineUpdate) {
			t.Fatal("inline query did not enter fast queue while fy was blocked")
		}
		waitQueueSignal(t, handler.fastDone, "inline query completion while fy is blocked")

		closeTestChannel(fyBlock, &release)
		waitQueueSignal(t, handler.fyDone, "fy handler completion after release")
	})

	t.Run("full chosen queue still completes fy chosen", func(t *testing.T) {
		metrics := &serverMetrics{}
		xBlock := make(chan struct{})
		var release sync.Once
		t.Cleanup(func() { closeTestChannel(xBlock, &release) })
		handler := &queueIsolationHandler{
			xBlock:   xBlock,
			xStarted: make(chan struct{}, 4), xDone: make(chan struct{}, 4),
			fyDone: make(chan struct{}, 4),
		}
		s := &server{
			updates:     newUpdateQueue(handler, metrics, 1, 1),
			fastUpdates: newUpdateQueue(handler, metrics, 1, 1),
			chosen:      newUpdateQueue(handler, metrics, 1, 1),
			fyTranslate: newUpdateQueue(handler, metrics, 1, 1),
		}
		if !s.chosen.submit(xChosenUpdate()) {
			t.Fatal("first X chosen should be accepted")
		}
		waitQueueSignal(t, handler.xStarted, "blocking X chosen start")
		if !s.chosen.submit(xChosenUpdate()) {
			t.Fatal("second X chosen should fill the chosen queue")
		}
		if s.chosen.submit(xChosenUpdate()) {
			t.Fatal("third X chosen should be rejected while chosen is full")
		}

		fyUpdate := fyChosenUpdate("xpost-tABC12345.deadbeef", "fy hello")
		if got := s.queueFor(fyUpdate); got != s.fyTranslate || !got.submit(fyUpdate) {
			t.Fatal("fy chosen could not enter fyTranslate while chosen was full")
		}
		waitQueueSignal(t, handler.fyDone, "fy chosen completion while chosen is full")

		closeTestChannel(xBlock, &release)
		waitQueueSignal(t, handler.xDone, "first X chosen completion")
		waitQueueSignal(t, handler.xDone, "second X chosen completion")
	})

	t.Run("full fyTranslate still processes X chosen", func(t *testing.T) {
		metrics := &serverMetrics{}
		fyBlock := make(chan struct{})
		var release sync.Once
		t.Cleanup(func() { closeTestChannel(fyBlock, &release) })
		handler := &queueIsolationHandler{
			fyBlock:   fyBlock,
			fyStarted: make(chan struct{}, 4), fyDone: make(chan struct{}, 4),
			xDone: make(chan struct{}, 4),
		}
		s := &server{
			updates:     newUpdateQueue(handler, metrics, 1, 1),
			fastUpdates: newUpdateQueue(handler, metrics, 1, 1),
			chosen:      newUpdateQueue(handler, metrics, 1, 1),
			fyTranslate: newUpdateQueue(handler, metrics, 1, 1),
		}
		fyUpdate := fyChosenUpdate("xpost-tABC12345.deadbeef", "fy hello")
		if !s.fyTranslate.submit(fyUpdate) {
			t.Fatal("first fy chosen should be accepted")
		}
		waitQueueSignal(t, handler.fyStarted, "blocking fy chosen start")
		if !s.fyTranslate.submit(fyUpdate) {
			t.Fatal("second fy chosen should fill fyTranslate")
		}
		if s.fyTranslate.submit(fyUpdate) {
			t.Fatal("third fy chosen should be rejected while fyTranslate is full")
		}

		xUpdate := xChosenUpdate()
		if got := s.queueFor(xUpdate); got != s.chosen || !got.submit(xUpdate) {
			t.Fatal("X chosen could not enter chosen while fyTranslate was full")
		}
		waitQueueSignal(t, handler.xDone, "X chosen completion while fyTranslate is full")

		closeTestChannel(fyBlock, &release)
		waitQueueSignal(t, handler.fyDone, "first fy chosen completion")
		waitQueueSignal(t, handler.fyDone, "second fy chosen completion")
	})
}

func TestWebhookQueueFullIsolationForTextTranslation(t *testing.T) {
	const token = "routing-test-token"
	tg := telegram.New(telegram.Config{Token: token}, nil)
	metrics := &serverMetrics{}
	fy := newManualQueue(1, metrics)
	chosen := newManualQueue(1, metrics)
	fast := newManualQueue(2, metrics)
	slow := newManualQueue(1, metrics)
	s := &server{
		cfg: Config{TelegramToken: token}, telegram: tg, metrics: metrics,
		updates: slow, fastUpdates: fast, chosen: chosen, fyTranslate: fy,
	}
	fy.ch <- queuedUpdate{update: map[string]any{}} // fyTranslate is full

	post := func(update map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(update)
		req := httptest.NewRequest(http.MethodPost, "/tg/webhook", bytes.NewReader(body))
		req.Header.Set("x-telegram-bot-api-secret-token", tg.Secret())
		rec := httptest.NewRecorder()
		s.webhook(rec, req)
		return rec
	}

	fyRec := post(fyChosenUpdate("xpost-tABC12345.deadbeef", "fy hello"))
	if fyRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("full fyTranslate webhook status = %d body=%s, want 503", fyRec.Code, fyRec.Body.String())
	}
	xRec := post(xChosenUpdate())
	if xRec.Code != http.StatusOK {
		t.Fatalf("X chosen with full fyTranslate status = %d body=%s, want 200", xRec.Code, xRec.Body.String())
	}
	inlineRec := post(map[string]any{"update_id": json.Number("103"), "inline_query": map[string]any{"id": "q", "query": "fy hello"}})
	if inlineRec.Code != http.StatusOK {
		t.Fatalf("inline query with full fyTranslate status = %d body=%s, want 200", inlineRec.Code, inlineRec.Body.String())
	}
	if fy.depth() != 1 || chosen.depth() != 1 || fast.depth() != 1 {
		t.Fatalf("queue depths fy=%d chosen=%d fast=%d", fy.depth(), chosen.depth(), fast.depth())
	}
}

func TestWebhookRejectsTrailingAndInvalidKnownUpdates(t *testing.T) {
	const token = "{{SECRET_webhook_contract}}"
	tg := telegram.New(telegram.Config{Token: token}, nil)
	metrics := &serverMetrics{}
	s := &server{cfg: Config{TelegramToken: token}, telegram: tg, metrics: metrics,
		updates: newManualQueue(2, metrics), fastUpdates: newManualQueue(2, metrics),
		chosen: newManualQueue(2, metrics), guestUpdates: newManualQueue(2, metrics), fyTranslate: newManualQueue(2, metrics)}
	post := func(raw string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/tg/webhook", strings.NewReader(raw))
		req.Header.Set("x-telegram-bot-api-secret-token", tg.Secret())
		rec := httptest.NewRecorder()
		s.webhook(rec, req)
		return rec
	}
	if rec := post(`{"message":{}} {}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want 400", rec.Code)
	}
	if rec := post(`{"message":null}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid known update status = %d, want 400", rec.Code)
	}
	if rec := post(`{"message":{"message_id":1,"chat":{"id":42}}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing update_id status = %d, want 400", rec.Code)
	}
	if rec := post(`{"update_id":6,"message":{"message_id":1,"message_id":2,"chat":{"id":42}}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("nested duplicate key status = %d, want 400", rec.Code)
	}
	if s.updates.depth() != 0 {
		t.Fatalf("invalid updates occupied the queue: %d", s.updates.depth())
	}
	atLimit := `{"update_id":7,"message":{"message_id":1,"chat":{"id":42},"future":` + strings.Repeat("[", 126) + "0" + strings.Repeat("]", 126) + `}}`
	if rec := post(atLimit); rec.Code != http.StatusOK {
		t.Fatalf("update at 128 levels status = %d, want 200", rec.Code)
	}
	if s.updates.depth() != 1 {
		t.Fatalf("accepted boundary update queue depth = %d, want 1", s.updates.depth())
	}
	tooDeep := `{"update_id":8,"message":{"message_id":2,"chat":{"id":42},"future":` + strings.Repeat("[", 127) + "0" + strings.Repeat("]", 127) + `}}`
	if rec := post(tooDeep); rec.Code != http.StatusBadRequest {
		t.Fatalf("update beyond 128 levels status = %d, want 400", rec.Code)
	}
	if s.updates.depth() != 1 {
		t.Fatalf("too-deep invalid update changed queue depth: %d", s.updates.depth())
	}
	if rec := post(`{"message":{},"callback_query":{}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous update status = %d, want 400", rec.Code)
	}
	if rec := post(`{"message":{},"message":{}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate update status = %d, want 400", rec.Code)
	}
	if rec := post(`{"update_id":3,"edited_message":{"message_id":1}}`); rec.Code != http.StatusOK {
		t.Fatalf("unknown update status = %d", rec.Code)
	}
	if s.updates.depth() != 1 || s.fastUpdates.depth() != 0 {
		t.Fatalf("unknown update changed queues: regular=%d fast=%d", s.updates.depth(), s.fastUpdates.depth())
	}
	if rec := post(`{"update_id":4,"message":{"message_id":1,"chat":{"id":42}}}`); rec.Code != http.StatusOK {
		t.Fatalf("valid message status = %d, want 200", rec.Code)
	}
	if s.updates.depth() != 2 {
		t.Fatalf("valid update queue depth = %d, want 2 including accepted depth-boundary update", s.updates.depth())
	}
}

func TestTextTranslateConfigFromEnv(t *testing.T) {
	t.Setenv("TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN", "")
	t.Setenv("TELEGRAM_TEXT_TRANSLATE_WORKERS", "")
	t.Setenv("TELEGRAM_TEXT_TRANSLATE_QUEUE_LEN", "")
	cfg := ConfigFromEnv()
	if cfg.TelegramTextTranslatePerMin != 6 || cfg.TelegramTextTranslateWorkers != 2 || cfg.TelegramTextTranslateQueueLen != 32 {
		t.Fatalf("defaults = perMin:%d workers:%d queue:%d, want 6/2/32",
			cfg.TelegramTextTranslatePerMin, cfg.TelegramTextTranslateWorkers, cfg.TelegramTextTranslateQueueLen)
	}

	t.Setenv("TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN", "9")
	t.Setenv("TELEGRAM_TEXT_TRANSLATE_WORKERS", "3")
	t.Setenv("TELEGRAM_TEXT_TRANSLATE_QUEUE_LEN", "17")
	cfg = ConfigFromEnv()
	if cfg.TelegramTextTranslatePerMin != 9 || cfg.TelegramTextTranslateWorkers != 3 || cfg.TelegramTextTranslateQueueLen != 17 {
		t.Fatalf("overrides = perMin:%d workers:%d queue:%d, want 9/3/17",
			cfg.TelegramTextTranslatePerMin, cfg.TelegramTextTranslateWorkers, cfg.TelegramTextTranslateQueueLen)
	}

	for _, value := range []string{"bad", "0", "-5"} {
		t.Setenv("TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN", value)
		t.Setenv("TELEGRAM_TEXT_TRANSLATE_WORKERS", value)
		t.Setenv("TELEGRAM_TEXT_TRANSLATE_QUEUE_LEN", value)
		cfg = ConfigFromEnv()
		if cfg.TelegramTextTranslatePerMin != 6 || cfg.TelegramTextTranslateWorkers != 2 || cfg.TelegramTextTranslateQueueLen != 32 {
			t.Fatalf("invalid %q = perMin:%d workers:%d queue:%d, want defaults",
				value, cfg.TelegramTextTranslatePerMin, cfg.TelegramTextTranslateWorkers, cfg.TelegramTextTranslateQueueLen)
		}
	}
}

func TestFyTranslateQueueDepthObservability(t *testing.T) {
	metrics := &serverMetrics{}
	s := &server{
		cfg: Config{}, metrics: metrics,
		updates: newManualQueue(1, metrics), fastUpdates: newManualQueue(1, metrics),
		chosen: newManualQueue(1, metrics), fyTranslate: newManualQueue(2, metrics),
	}
	s.fyTranslate.ch <- queuedUpdate{update: map[string]any{}}

	rec := &responseRecorder{}
	s.metricsHandler(rec, nil)
	if body := rec.body.String(); !strings.Contains(body, "xpost_fy_translate_queue_depth 1") {
		t.Fatalf("metrics missing fyTranslate depth:\n%s", body)
	}

	health := httptest.NewRecorder()
	s.health(health, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var payload map[string]any
	if err := json.Unmarshal(health.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["fyTranslateQueue"] != float64(1) {
		t.Fatalf("health fyTranslateQueue = %#v, body=%s", payload["fyTranslateQueue"], health.Body.String())
	}
}
