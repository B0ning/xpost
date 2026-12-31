package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/provider"
	"xpost/internal/service"
	"xpost/internal/testutil"
	"xpost/internal/trace"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

func TestDiagnosticReferenceMatrixHTTPErrorAndAccessBoundary(t *testing.T) {
	t.Setenv(logging.LevelEnv, "info")
	previous := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })

	h := New(Config{})
	cases := []struct {
		name, target, code string
		status             int
		busy, limited      bool
	}{
		{"invalid input", "/api/tweet?url=not-an-x-link", "INVALID_URL", http.StatusBadRequest, false, false},
		{"parse admission", "/api/tweet?quick=1&url=12345", "BUSY", http.StatusServiceUnavailable, true, false},
		{"read limit", "/api/tweet?url=12345", "RATE_LIMITED", http.StatusTooManyRequests, false, true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			logs.Reset()
			if test.busy {
				for range cap(h.parseAdmission) {
					h.parseAdmission <- struct{}{}
				}
			}
			request := httptest.NewRequest(http.MethodGet, test.target, nil)
			if test.limited {
				h.readLimit = newReadLimiter(1, 1)
				h.readLimit.allow(h.clientIP(request), time.Now())
			}
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			traceID := response.Header().Get(traceIDHeader)
			if response.Code != test.status || traceID == "" || response.Header().Get(errorCodeHeader) != test.code {
				t.Fatalf("response status=%d code=%q trace=%q, want %d/%s", response.Code, response.Header().Get(errorCodeHeader), traceID, test.status, test.code)
			}
			if !strings.Contains(logs.String(), `"event":"http_request"`) ||
				!strings.Contains(logs.String(), `"error_code":"`+test.code+`"`) ||
				!strings.Contains(logs.String(), `"trace_id":"`+traceID+`"`) {
				t.Fatalf("reference %s is not present in a structured terminal: %s", traceID, logs.String())
			}
			traceRequest := httptest.NewRequest(http.MethodGet, "/api/trace/"+traceID, nil)
			traceResponse := httptest.NewRecorder()
			h.ServeHTTP(traceResponse, traceRequest)
			if traceResponse.Code != http.StatusNotFound || strings.Contains(traceResponse.Body.String(), traceID) {
				t.Fatalf("anonymous trace lookup exposed data: status=%d body=%q", traceResponse.Code, traceResponse.Body.String())
			}
			if _, tracked := h.cfg.Traces.Snapshot(traceID); tracked {
				t.Fatalf("rejected %s input allocated a business trace", test.name)
			}
			if test.busy {
				for range cap(h.parseAdmission) {
					<-h.parseAdmission
				}
			}
		})
	}
}

func TestDiagnosticMatrixSuccessSingleTerminalAndRetention(t *testing.T) {
	logs := captureHTTPLogs(t)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"code":200,"message":"OK","status":{"id":"12345","url":"https://x.com/alice/status/12345","text":"中文正文无需翻译。","lang":"zh","author":{"name":"Alice","screen_name":"alice"}}}`)
	}))
	defer fake.Close()
	store := trace.NewStore(1, 16)
	svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: fake.URL, VXBase: fake.URL, FXFallback: fake.URL, ArticleMirror: fake.URL,
		HTTPClient: fake.Client(), Timeout: time.Second,
	})})
	h := New(Config{Build: "matrix", Tweets: svc, Traces: store})
	request := func() *httptest.ResponseRecorder {
		return serveObserved(h, httptest.NewRequest(http.MethodGet,
			"/api/tweet?url="+url.QueryEscape("https://x.com/alice/status/12345"), nil))
	}

	first := request()
	firstEvents := readHTTPEvents(t, logs)
	if first.Code != http.StatusOK || len(firstEvents) != 1 {
		t.Fatalf("first request status=%d events=%d logs=%s", first.Code, len(firstEvents), logs.String())
	}
	firstTrace, firstRequest := first.Header().Get(traceIDHeader), first.Header().Get(requestIDHeader)
	assertHTTPReference(t, first, firstEvents[0], http.StatusOK, "parse_full", "responded", "")
	if firstTrace == "" || firstRequest == "" {
		t.Fatalf("success response missing reference headers: %v", first.Header())
	}
	if stored, ok := store.Lookup(firstTrace); !ok || !strings.Contains(string(stored), `"stage":"full"`) {
		t.Fatalf("authorized trace lookup failed before eviction: ok=%v body=%s", ok, stored)
	}
	if strings.Contains(logs.String(), "中文正文无需翻译") || strings.Contains(logs.String(), "x.com/alice") {
		t.Fatalf("success log leaked post input: %s", logs.String())
	}

	logs.Reset()
	second := request()
	secondEvents := readHTTPEvents(t, logs)
	if second.Code != http.StatusOK || len(secondEvents) != 1 {
		t.Fatalf("second request status=%d events=%d logs=%s", second.Code, len(secondEvents), logs.String())
	}
	secondTrace := second.Header().Get(traceIDHeader)
	if secondTrace == "" || secondTrace == firstTrace {
		t.Fatalf("second request trace = %q, first = %q", secondTrace, firstTrace)
	}
	if _, ok := store.Lookup(firstTrace); ok {
		t.Fatal("bounded trace store did not evict the first entry")
	}
	if _, ok := store.Lookup(secondTrace); !ok {
		t.Fatal("bounded trace store lost the current entry")
	}
	// The durable log record, not the in-memory trace, is the authorized fallback
	// after eviction or restart. Check that the UI reference still resolves there.
	if firstEvents[0]["trace_id"] != firstTrace || firstEvents[0]["request_id"] != firstRequest {
		t.Fatalf("authorized log evidence does not match the UI reference: %#v", firstEvents[0])
	}

	restarted := New(Config{Tweets: svc, Traces: trace.NewStore(1, 16)})
	for _, server := range []*server{h, restarted} {
		response := serveObserved(server, httptest.NewRequest(http.MethodGet, "/api/trace/"+firstTrace, nil))
		if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), firstTrace) {
			t.Fatalf("anonymous lookup exposed trace %s after eviction/restart: status=%d body=%q", firstTrace, response.Code, response.Body.String())
		}
	}
}

func TestDiagnosticMatrixUpstreamTimeoutTerminal(t *testing.T) {
	logs := captureHTTPLogs(t)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer fake.Close()
	store := trace.NewStore(4, 32)
	svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: fake.URL, VXBase: fake.URL, FXFallback: fake.URL, ArticleMirror: fake.URL,
		HTTPClient: fake.Client(), Budget: 30 * time.Millisecond, ArticleBudget: 30 * time.Millisecond,
	})})
	h := New(Config{Build: "matrix", Tweets: svc, Traces: store})
	response := serveObserved(h, httptest.NewRequest(http.MethodGet, "/api/tweet?url=12345", nil))
	events := readHTTPEvents(t, logs)
	if len(events) != 1 {
		t.Fatalf("timeout request logged %d HTTP terminals: %s", len(events), logs.String())
	}
	assertHTTPReference(t, response, events[0], http.StatusGatewayTimeout, "parse_full", "timeout", "TWEET_TIMEOUT")
	if !strings.Contains(response.Body.String(), "TWEET_TIMEOUT") {
		t.Fatalf("timeout response lacks controlled code: %s", response.Body)
	}
	traceID := response.Header().Get(traceIDHeader)
	if stored, ok := store.Lookup(traceID); !ok || !strings.Contains(string(stored), "outcome=timeout") {
		t.Fatalf("timeout trace is not terminal: ok=%v body=%s", ok, stored)
	}
}

type matrixLockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *matrixLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *matrixLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type matrixQueueHandler struct {
	mu    sync.Mutex
	seen  map[string]bool
	calls int
}

func (h *matrixQueueHandler) HandleWithOutcome(_ context.Context, update map[string]any) (error, string) {
	message, _ := update["message"].(map[string]any)
	key := fmt.Sprint(message["message_id"])
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if h.seen[key] {
		return nil, "replayed"
	}
	if h.seen == nil {
		h.seen = map[string]bool{}
	}
	h.seen[key] = true
	return nil, "completed"
}

func (h *matrixQueueHandler) Handle(ctx context.Context, update map[string]any) error {
	_, _ = h.HandleWithOutcome(ctx, update)
	return nil
}

func TestDiagnosticMatrixWebhookQueueLifecycleAndReplay(t *testing.T) {
	t.Setenv(logging.LevelEnv, "debug")
	t.Setenv(logging.FormatEnv, "json")
	logs := &matrixLockedBuffer{}
	previous := logging.Default()
	logging.SetDefault(logging.New(logs))
	t.Cleanup(func() { logging.SetDefault(previous) })

	const token = "matrix-telegram-token"
	h := New(Config{TelegramToken: token, Traces: trace.NewStore(8, 32)})
	handler := &matrixQueueHandler{}
	h.updates.handler = handler
	post := func(updateID string, messageID int) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"update_id":%s,"message":{"message_id":%d,"chat":{"id":42,"type":"private"},"from":{"id":42},"text":"private-matrix-body"}}`, updateID, messageID)
		request := httptest.NewRequest(http.MethodPost, "/tg/webhook", strings.NewReader(body))
		request.Header.Set("x-telegram-bot-api-secret-token", h.telegram.Secret())
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		return response
	}
	first := post("101", 501)
	second := post("102", 501)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("webhook statuses = %d/%d, want 200/200", first.Code, second.Code)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.metrics.updatesDone.Load() == 1 && h.metrics.updatesReplayed.Load() == 1 &&
			strings.Count(logs.String(), `"stage":"worker"`) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := h.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	all := logs.String()
	for _, want := range []string{`"outcome":"completed"`, `"outcome":"replayed"`, `"error_code":"UPDATE_REPLAY"`, `"stage":"worker"`, `"queue":"webhook"`, `"queue_wait_ms":`} {
		if !strings.Contains(all, want) {
			t.Fatalf("queue lifecycle log missing %s: %s", want, all)
		}
	}
	for _, forbidden := range []string{"private-matrix-body", token} {
		if strings.Contains(all, forbidden) {
			t.Fatalf("queue lifecycle log leaked %q: %s", forbidden, all)
		}
	}

	var httpRows, enqueues, workers []map[string]any
	decoder := json.NewDecoder(strings.NewReader(all))
	for {
		var row map[string]any
		if err := decoder.Decode(&row); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		if row["event"] == "http_request" && row["path"] == "/tg/webhook" {
			httpRows = append(httpRows, row)
		}
		if row["event"] != "telegram_update" {
			continue
		}
		switch row["stage"] {
		case "enqueue":
			enqueues = append(enqueues, row)
		case "worker":
			workers = append(workers, row)
		}
	}
	if len(httpRows) != 2 || len(enqueues) != 2 || len(workers) != 2 {
		t.Fatalf("lifecycle row counts http=%d enqueue=%d worker=%d: %s", len(httpRows), len(enqueues), len(workers), all)
	}
	httpByTrace := map[string]map[string]any{}
	for _, row := range httpRows {
		httpByTrace[fmt.Sprint(row["trace_id"])] = row
	}
	outcomes := map[string]bool{}
	for _, enqueue := range enqueues {
		traceID, requestID, operation := fmt.Sprint(enqueue["trace_id"]), fmt.Sprint(enqueue["request_id"]), fmt.Sprint(enqueue["operation_id"])
		if traceID == "" || requestID == "" || operation == "" || enqueue["outcome"] != "accepted" {
			t.Fatalf("invalid enqueue record: %#v", enqueue)
		}
		httpRow := httpByTrace[traceID]
		if httpRow == nil || httpRow["request_id"] != requestID {
			t.Fatalf("webhook response is not joined to enqueue %s: http=%#v enqueue=%#v", traceID, httpRow, enqueue)
		}
		var worker map[string]any
		for _, candidate := range workers {
			if candidate["operation_id"] == operation {
				worker = candidate
				break
			}
		}
		if worker == nil || worker["trace_id"] != traceID || worker["request_id"] != requestID ||
			worker["queue"] != "webhook" || worker["kind"] != "message" {
			t.Fatalf("worker terminal is not joined to enqueue %s: worker=%#v", traceID, worker)
		}
		if _, ok := worker["queue_wait_ms"].(float64); !ok {
			t.Fatalf("worker terminal lacks queue wait: %#v", worker)
		}
		outcomes[fmt.Sprint(worker["outcome"])] = true
	}
	if !outcomes["completed"] || !outcomes["replayed"] || len(outcomes) != 2 {
		t.Fatalf("worker outcomes = %v, want completed and replayed", outcomes)
	}
	if h.metrics.updatesQueued.Load() != 2 || h.metrics.updatesDone.Load() != 1 ||
		h.metrics.updatesReplayed.Load() != 1 || h.metrics.updatesFailed.Load() != 0 {
		t.Fatalf("unexpected queue metrics: %+v", h.metrics)
	}
}

func TestDiagnosticMatrixQueueRejectAndTimeoutClassification(t *testing.T) {
	logs := captureHTTPLogs(t)
	ctxStore := trace.NewStore(4, 16)
	traceID := ctxStore.Start()
	ctx := ctxStore.ToContext(context.Background(), traceID)
	metrics := &serverMetrics{}
	queue := &updateQueue{ch: make(chan queuedUpdate, 1), metrics: metrics, name: "webhook"}
	update := map[string]any{"update_id": json.Number("1"), "message": map[string]any{"message_id": json.Number("1"), "text": "private-queue-body"}}
	if !queue.submitContext(ctx, update) {
		t.Fatal("first queue admission was rejected")
	}
	if queue.submitContext(ctx, update) {
		t.Fatal("full queue admitted a second update")
	}
	blocked, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer cancel()
	handleUpdate(blocked, update, matrixBlockingHandler{}, 15*time.Millisecond, metrics)
	if metrics.updatesQueued.Load() != 1 || metrics.updatesDropped.Load() != 1 || metrics.updatesFailed.Load() != 1 {
		t.Fatalf("queue metrics = %+v", metrics)
	}
	all := logs.String()
	for _, want := range []string{`"event":"telegram_update"`, `"error_code":"QUEUE_FULL"`, `"error_code":"UPDATE_TIMEOUT"`, `"trace_id":"` + traceID + `"`} {
		if !strings.Contains(all, want) {
			t.Fatalf("queue rejection/timeout log missing %s: %s", want, all)
		}
	}
	if strings.Contains(all, "private-queue-body") {
		t.Fatalf("queue log leaked update content: %s", all)
	}
}

type matrixBlockingHandler struct{}

func (matrixBlockingHandler) Handle(ctx context.Context, _ map[string]any) error {
	<-ctx.Done()
	return nil
}

func TestDiagnosticMatrixMediaInterruptionKeepsReference(t *testing.T) {
	logs := captureHTTPLogs(t)
	h := New(Config{
		Build:        "matrix",
		AllowedHosts: map[string]struct{}{testutil.MediaHost: {}},
		UpstreamClient: &http.Client{Transport: cardRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusPartialContent,
				ContentLength: 4,
				Body:          io.NopCloser(strings.NewReader("data")),
				Header:        http.Header{"Content-Type": {"video/mp4"}},
			}, nil
		})},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodGet, "/api/video?u="+url.QueryEscape(testutil.MediaOrigin+"/private-matrix-video.mp4"), nil).WithContext(ctx)
	request.Header.Set("Range", "private-matrix-range")
	recorder := httptest.NewRecorder()
	writer := mediaWriteFailure{ResponseWriter: recorder, cancel: cancel}
	var aborted any
	func() {
		defer func() { aborted = recover() }()
		h.ServeHTTP(writer, request)
	}()
	if aborted != http.ErrAbortHandler {
		t.Fatalf("media abort = %v, want http.ErrAbortHandler", aborted)
	}
	events := readHTTPEvents(t, logs)
	if len(events) != 1 {
		t.Fatalf("media interruption logged %d terminals: %s", len(events), logs.String())
	}
	event := events[0]
	if event["media_result"] != "canceled" || event["outcome"] != "canceled" ||
		event["error_code"] != "REQUEST_CANCELED" || event["trace_id"] != recorder.Header().Get(traceIDHeader) {
		t.Fatalf("media interruption terminal = %#v (header trace=%q)", event, recorder.Header().Get(traceIDHeader))
	}
	for _, forbidden := range []string{"private-matrix-video", "private-matrix-range"} {
		if strings.Contains(logs.String(), forbidden) {
			t.Fatalf("media interruption log leaked %q: %s", forbidden, logs.String())
		}
	}
}

func TestDiagnosticMatrixProviderFallbackTraceAndRedaction(t *testing.T) {
	logs := captureHTTPLogs(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload.Model == "first" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"private-provider-body"}`)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"这是 C 的中文译文。"}}]}`)
	}))
	defer server.Close()
	var rawKey [32]byte
	for i := range rawKey {
		rawKey[i] = byte(i + 1)
	}
	store, err := provider.NewFileStore(provider.StoreOptions{
		Path: filepath.Join(t.TempDir(), "providers.json"), Key: base64.StdEncoding.EncodeToString(rawKey[:]), AllowPrivateBase: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	keyA, keyC := "sk-matrix-first", "sk-matrix-second"
	if _, err := store.Save(context.Background(), provider.ConfigInput{
		Providers: []provider.ProviderInput{
			{ID: "a", Name: "First", Enabled: true, BaseURL: server.URL + "/v1", Model: "first", APIKey: &keyA, TimeoutMS: 2000, MaxAttempts: 1, Temperature: 0.4},
			{ID: "c", Name: "Second", Enabled: true, BaseURL: server.URL + "/v1", Model: "second", APIKey: &keyC, TimeoutMS: 2000, MaxAttempts: 1, Temperature: 0.4},
		},
		Groups: []provider.Group{{ID: "g", Name: "Group", Enabled: true, ProviderIDs: []string{"a", "c"}}},
	}, store.Snapshot().Revision()); err != nil {
		t.Fatal(err)
	}
	translator := translate.New(translate.Config{Providers: store})
	traceStore := trace.NewStore(4, 24)
	traceID := traceStore.Start()
	ctx, cancel := context.WithTimeout(traceStore.ToContext(context.Background(), traceID), 3*time.Second)
	defer cancel()
	got, err := translator.Translate(ctx, "Chain order source text.")
	if err != nil || got != "这是 C 的中文译文。" {
		t.Fatalf("Translate = %q, err=%v", got, err)
	}
	metrics := translator.Metrics()
	if metrics.Attempts < 2 || metrics.Fallbacks < 1 || metrics.Successes != 1 {
		t.Fatalf("provider metrics = %+v", metrics)
	}
	all := logs.String()
	for _, want := range []string{`"msg":"translate attempt failed"`, `"provider_id":"a"`, `"error_class":"client_error"`, `"fallback":true`, `"trace_id":"` + traceID + `"`} {
		if !strings.Contains(all, want) {
			t.Fatalf("provider fallback log missing %s: %s", want, all)
		}
	}
	for _, forbidden := range []string{"Chain order source text.", "private-provider-body", "sk-matrix-first", "sk-matrix-second"} {
		if strings.Contains(all, forbidden) {
			t.Fatalf("provider failure log leaked %q: %s", forbidden, all)
		}
	}
	record, ok := traceStore.Lookup(traceID)
	if !ok || !strings.Contains(string(record), "provider_id=a") || !strings.Contains(string(record), "provider_id=c") {
		t.Fatalf("provider fallback trace = %s", record)
	}
}
