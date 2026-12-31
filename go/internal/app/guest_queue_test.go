package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"xpost/internal/telegram"
)

func guestTestUpdate() map[string]any {
	return map[string]any{"update_id": json.Number("102"), "guest_message": map[string]any{
		"guest_query_id": "guest-queue-query",
		"message_id":     json.Number("50"),
		"chat":           map[string]any{"id": json.Number("-1001")},
		"from":           map[string]any{"id": json.Number("42"), "is_bot": false},
		"text":           "@xpost_bot",
		"reply_to_message": map[string]any{
			"message_id": json.Number("49"),
			"chat":       map[string]any{"id": json.Number("-1001")},
			"text":       "https://x.com/alice/status/123456",
		},
	}}
}

func TestGuestQueueRouting(t *testing.T) {
	metrics := &serverMetrics{}
	slow := newManualQueue(1, metrics)
	fast := newManualQueue(1, metrics)
	chosen := newManualQueue(1, metrics)
	guest := newManualQueue(1, metrics)
	s := &server{updates: slow, fastUpdates: fast, chosen: chosen, guestUpdates: guest}

	if got := updateKind(guestTestUpdate()); got != "guest_message" {
		t.Fatalf("updateKind(guest_message) = %q", got)
	}
	if got := updateKind(map[string]any{"message": map[string]any{}}); got != "message" {
		t.Fatalf("updateKind(message) = %q", got)
	}
	if got := s.queueFor(guestTestUpdate()); got != guest {
		t.Fatalf("guest_message routed to %p, want dedicated guest queue %p", got, guest)
	}
	if got := s.queueFor(map[string]any{"message": map[string]any{}}); got != slow {
		t.Fatal("guest queue routing changed member message lane")
	}
	if got := s.queueFor(map[string]any{"inline_query": map[string]any{}}); got != fast {
		t.Fatal("guest queue routing changed inline lane")
	}
	if got := s.queueFor(xChosenUpdate()); got != chosen {
		t.Fatal("guest queue routing changed chosen lane")
	}
	if guestWorkers != 2 || guestQueueLen != 32 {
		t.Fatalf("guest queue defaults = workers:%d len:%d, want 2/32", guestWorkers, guestQueueLen)
	}
}

func TestGuestQueueWebhookFullReturns503AndIsolatesOtherLanes(t *testing.T) {
	const token = "guest-queue-test-token"
	tg := telegram.New(telegram.Config{Token: token}, nil)
	metrics := &serverMetrics{}
	slow := newManualQueue(2, metrics)
	fast := newManualQueue(2, metrics)
	chosen := newManualQueue(2, metrics)
	guest := newManualQueue(1, metrics)
	s := &server{
		cfg: Config{TelegramToken: token}, telegram: tg, metrics: metrics,
		updates: slow, fastUpdates: fast, chosen: chosen, guestUpdates: guest,
	}
	guest.ch <- queuedUpdate{update: map[string]any{}} // guest queue is full

	post := func(update map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(update)
		req := httptest.NewRequest(http.MethodPost, "/tg/webhook", bytes.NewReader(body))
		req.Header.Set("x-telegram-bot-api-secret-token", tg.Secret())
		rec := httptest.NewRecorder()
		s.webhook(rec, req)
		return rec
	}

	full := post(guestTestUpdate())
	if full.Code != http.StatusServiceUnavailable || !strings.Contains(full.Body.String(), "BUSY") {
		t.Fatalf("full guest queue webhook = %d body=%s, want 503 BUSY", full.Code, full.Body.String())
	}
	if full.Header().Get("Retry-After") != "1" {
		t.Fatalf("full guest queue Retry-After = %q", full.Header().Get("Retry-After"))
	}
	member := post(map[string]any{"update_id": json.Number("104"), "message": map[string]any{"message_id": json.Number("1"), "chat": map[string]any{"id": json.Number("42")}}})
	if member.Code != http.StatusOK {
		t.Fatalf("member message blocked by full guest queue: %d body=%s", member.Code, member.Body.String())
	}
	inline := post(map[string]any{"update_id": json.Number("105"), "inline_query": map[string]any{"id": "q", "query": "fy hello"}})
	if inline.Code != http.StatusOK {
		t.Fatalf("inline blocked by full guest queue: %d body=%s", inline.Code, inline.Body.String())
	}
	if guest.depth() != 1 || slow.depth() != 1 || fast.depth() != 1 {
		t.Fatalf("depths guest=%d slow=%d fast=%d", guest.depth(), slow.depth(), fast.depth())
	}
	if got := metrics.updatesDropped.Load(); got != 1 {
		t.Fatalf("dropped count = %d, want 1", got)
	}
}

func TestGuestQueueWiredThroughNew(t *testing.T) {
	h := New(Config{StartedAt: time.Now(), Tweets: fastTweets(t)})
	server := httptest.NewServer(h)
	defer server.Close()
	response, err := http.Get(server.URL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if value, ok := payload["guestQueue"].(float64); !ok || value != 0 {
		t.Fatalf("health guestQueue = %#v, body=%#v", payload["guestQueue"], payload)
	}
	metricsResponse, err := http.Get(server.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer metricsResponse.Body.Close()
	var body strings.Builder
	if _, err := io.Copy(&body, metricsResponse.Body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.String(), "xpost_guest_queue_depth 0") {
		t.Fatalf("metrics missing guest queue gauge:\n%s", body.String())
	}
}

func TestGuestQueueHealthAndMetrics(t *testing.T) {
	metrics := &serverMetrics{}
	s := &server{
		cfg: Config{}, metrics: metrics,
		updates: newManualQueue(1, metrics), fastUpdates: newManualQueue(1, metrics),
		chosen: newManualQueue(1, metrics), guestUpdates: newManualQueue(2, metrics),
	}
	s.guestUpdates.ch <- queuedUpdate{update: map[string]any{}}

	rec := &responseRecorder{}
	s.metricsHandler(rec, nil)
	if body := rec.body.String(); !strings.Contains(body, "xpost_guest_queue_depth 1") {
		t.Fatalf("metrics missing guest queue depth:\n%s", body)
	}
	health := httptest.NewRecorder()
	s.health(health, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var payload map[string]any
	if err := json.Unmarshal(health.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["guestQueue"] != float64(1) {
		t.Fatalf("health guestQueue = %#v, body=%s", payload["guestQueue"], health.Body.String())
	}

	// Nil queue (legacy test servers) still exposes zero rather than panicking.
	empty := &server{
		cfg: Config{}, metrics: metrics,
		updates: newManualQueue(1, metrics), fastUpdates: newManualQueue(1, metrics),
		chosen: newManualQueue(1, metrics),
	}
	rec = &responseRecorder{}
	empty.metricsHandler(rec, nil)
	if body := rec.body.String(); !strings.Contains(body, "xpost_guest_queue_depth 0") {
		t.Fatalf("metrics missing zero guest queue depth:\n%s", body)
	}
	health = httptest.NewRecorder()
	empty.health(health, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	payload = nil
	if err := json.Unmarshal(health.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["guestQueue"] != float64(0) {
		t.Fatalf("empty health guestQueue = %#v", payload["guestQueue"])
	}
}
