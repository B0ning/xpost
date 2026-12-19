package telegram

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"xpost/internal/logging"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/upstream"
)

const (
	progressDeliveryLink   = "https://x.com/alice/status/123456"
	progressDeliveryInline = "inline-progress-test"
	progressDeliveryText   = "Fetched post for progress delivery"
)

// A chosen inline result must never send a separate editMessageReplyMarkup:
// the first post-chosen content edit clears the transport-only keyboard in the
// same request. A cached fast lookup makes that first edit the final rich
// result; a slow lookup lets the progress frame carry the empty keyboard first.
func TestChosenInlineFirstPostEditIsFinalOrProgress(t *testing.T) {
	for _, tc := range []struct {
		name       string
		warmCache  bool
		lookupWait time.Duration
		wantFrames int
	}{
		{"cached fast lookup", true, 0, 0},
		{"slow lookup emits one progress frame", false, 3 * progressInterval / 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, store := progressDeliveryTrace(t)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(ctx, 10*progressInterval)
				defer cancel()
				bot := &roundTripFake{}
				h := newProgressDeliveryHandler(bot, store, func(context.Context) error {
					if tc.lookupWait > 0 {
						time.Sleep(tc.lookupWait)
					}
					return nil
				})
				chosen, footer := chooseProgressDelivery(t, ctx, h, bot)
				if tc.warmCache {
					if _, err := h.svc.Full(ctx, "123456"); err != nil {
						t.Fatalf("warm cache: %v", err)
					}
				}
				if err := h.Handle(ctx, chosen); err != nil {
					t.Fatal(err)
				}
				if keyboard := bot.find("editMessageReplyMarkup"); len(keyboard) != 0 {
					t.Fatalf("chosen inline sent a separate keyboard edit: %#v", keyboard)
				}
				calls := bot.find("editMessageText")
				if len(calls) != tc.wantFrames+1 {
					t.Fatalf("editMessageText calls = %d, want %d", len(calls), tc.wantFrames+1)
				}
				for index, call := range calls[:tc.wantFrames] {
					progress := richHTML(call.payload)
					if !payloadIsProgress(call.payload) || call.payload["inline_message_id"] != progressDeliveryInline {
						t.Fatalf("edit %d is not an inline progress frame: %#v", index, call.payload)
					}
					assertEmptyKeyboard(t, call.payload)
					if pct, ok := botProgress(progress); !ok || pct != 35 {
						t.Fatalf("progress frame %d pct=%d ok=%v, want 35", index, pct, ok)
					}
					if htmlFooter(progress) != footer {
						t.Fatalf("progress frame %d footer changed: %q", index, progress)
					}
				}
				final := calls[len(calls)-1].payload
				if payloadIsProgress(final) {
					t.Fatalf("last edit is still progress: %#v", final)
				}
				checkProgressDeliveryFinal(t, final, footer)
				if tc.wantFrames == 0 {
					checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText")
				} else {
					checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText", "editMessageText")
				}

				events, _ := store.Snapshot(trace.ID(ctx))
				for _, event := range events {
					if event.Bot != nil && event.Bot.Method == "editMessageReplyMarkup" {
						t.Fatalf("chosen inline traced a separate keyboard edit: %+v", event)
					}
				}

				// No update_id: this is deduplication by the chosen message.
				if err := h.Handle(ctx, chosen); err != nil {
					t.Fatalf("replayed chosen: %v", err)
				}
				synctest.Wait()
				if tc.wantFrames == 0 {
					checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText")
				} else {
					checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText", "editMessageText")
				}
			})
		})
	}
}

func TestChosenSlowLookupJoinsSuccessfulProgressEdit(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		releaseLookup := make(chan struct{})
		releaseProgress := make(chan struct{})
		bot := &roundTripFake{handle: func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
			if method == "editMessageText" && payloadIsProgress(payload) {
				select {
				case <-releaseProgress:
				case <-req.Context().Done():
				}
				if err := req.Context().Err(); err != nil {
					t.Errorf("in-flight progress edit was interrupted rather than joined: %v", err)
					return nil, err
				}
			}
			return nil, nil
		}}
		h := newProgressDeliveryHandler(bot, store, func(ctx context.Context) error {
			select {
			case <-releaseLookup:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		chosen, footer := chooseProgressDelivery(t, ctx, h, bot)
		done := make(chan error, 1)
		go func() { done <- h.Handle(ctx, chosen) }()

		synctest.Wait()
		checkProgressDeliveryMethods(t, bot, "answerInlineQuery")

		time.Sleep(progressInterval)
		synctest.Wait()
		checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText")
		progress := richHTML(bot.last("editMessageText"))
		if pct, ok := botProgress(progress); !ok || pct != 35 || htmlFooter(progress) != footer {
			t.Fatalf("want 35%% progress with unchanged footer %q; got %q", footer, progress)
		}
		assertEmptyKeyboard(t, bot.last("editMessageText"))

		close(releaseLookup)
		synctest.Wait()
		events, _ := store.Snapshot(trace.ID(ctx))
		if !slices.ContainsFunc(events, func(event trace.Event) bool {
			return event.Stage == "lookup" && strings.HasPrefix(event.Detail, "ok ")
		}) {
			t.Fatal("lookup has not finished while the Bot API holds the 35% edit")
		}
		checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText")
		select {
		case err := <-done:
			t.Fatalf("chosen returned before the in-flight progress edit completed: %v", err)
		default:
		}

		close(releaseProgress)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		time.Sleep(progressInterval)
		synctest.Wait()
		if keyboard := bot.find("editMessageReplyMarkup"); len(keyboard) != 0 {
			t.Fatalf("chosen inline sent a separate keyboard edit: %#v", keyboard)
		}
		checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText", "editMessageText")
		checkProgressDeliveryFinal(t, bot.last("editMessageText"), footer)
		events, _ = store.Snapshot(trace.ID(ctx))
		var progressFinish, finalStart uint64
		for _, event := range events {
			if event.Bot == nil {
				continue
			}
			if event.Stage == "bot_finish" && event.Bot.Kind == "progress" && event.Bot.Outcome == "ok" {
				progressFinish = event.Seq
			}
			if event.Stage == "bot_start" && event.Bot.Kind == "final_rich" {
				finalStart = event.Seq
			}
		}
		if progressFinish == 0 || finalStart <= progressFinish {
			t.Fatalf("progress must finish successfully before final starts: progress_finish=%d final_start=%d", progressFinish, finalStart)
		}
	})
}

// Create the trace ID and redirect process logging before entering the bubble.
func progressDeliveryTrace(t *testing.T) (context.Context, *trace.Store) {
	t.Helper()
	previous := logging.Default()
	logging.SetDefault(logging.New(io.Discard))
	t.Cleanup(func() { logging.SetDefault(previous) })
	store := trace.NewStore(4, 64)
	return store.ToContext(context.Background(), store.Start()), store
}

type progressDeliveryTransport func(*http.Request) (*http.Response, error)

func (f progressDeliveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newProgressDeliveryHandler(bot *roundTripFake, store *trace.Store, lookup func(context.Context) error) *Handler {
	const base = "https://upstream.test"
	client := &http.Client{Transport: progressDeliveryTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != base+"/2/status/123456" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: req}, nil
		}
		if err := lookup(req.Context()); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(`{"status":{"id":"123456","url":"` + progressDeliveryLink + `",
				"text":"` + progressDeliveryText + `","lang":"en","author":{"name":"Alice","screen_name":"alice"}}}`)),
			Request: req,
		}, nil
	})}
	svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: base, Timeout: 10 * progressInterval, HTTPClient: client,
	})})
	return New(Config{Token: "test-token", APIBase: "https://telegram.test", Client: &http.Client{Transport: bot}, Traces: store}, svc)
}

func chooseProgressDelivery(t *testing.T, ctx context.Context, h *Handler, bot *roundTripFake) (map[string]any, string) {
	t.Helper()
	if err := h.Handle(ctx, map[string]any{"inline_query": map[string]any{
		"id": "query-progress-test", "query": progressDeliveryLink,
	}}); err != nil {
		t.Fatal(err)
	}
	results, _ := bot.last("answerInlineQuery")["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("expected one inline result, got %d", len(results))
	}
	result := objectOf(results[0])
	placeholder := richHTML(objectOf(result["input_message_content"]))
	footer := htmlFooter(placeholder)
	if pct, ok := botProgress(placeholder); !ok || pct != 12 || !strings.Contains(footer, progressDeliveryLink) || !strings.Contains(footer, "#"+trace.ID(ctx)) {
		t.Fatalf("invalid inline placeholder: %q", placeholder)
	}
	return map[string]any{"chosen_inline_result": map[string]any{
		"result_id": result["id"], "inline_message_id": progressDeliveryInline, "query": progressDeliveryLink,
	}}, footer
}

func checkProgressDeliveryMethods(t *testing.T, bot *roundTripFake, want ...string) {
	t.Helper()
	bot.mu.Lock()
	defer bot.mu.Unlock()
	if slices.EqualFunc(bot.calls, want, func(call telegramCall, method string) bool { return call.method == method }) {
		return
	}
	got := make([]string, len(bot.calls))
	for i, call := range bot.calls {
		got[i] = call.method
	}
	t.Fatalf("Bot API methods = %v, want %v", got, want)
}

func checkProgressDeliveryFinal(t *testing.T, payload map[string]any, footer string) {
	t.Helper()
	doc := richHTML(payload)
	rows, ok := objectOf(payload["reply_markup"])["inline_keyboard"].([]any)
	if payload["inline_message_id"] != progressDeliveryInline || !ok || len(rows) != 0 || !strings.Contains(doc, progressDeliveryText) || htmlFooter(doc) != footer {
		t.Fatalf("want fetched rich post with unchanged footer and empty keyboard: %#v", payload)
	}
}
