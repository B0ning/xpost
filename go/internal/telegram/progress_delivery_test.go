package telegram

import (
	"context"
	"html"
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
		{"slow lookup shows one frame", false, progressInterval + progressInterval/4, 1},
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
					t.Fatalf("editMessageText calls = %d, want %d frames and 1 final", len(calls), tc.wantFrames)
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

// A successful inline final edit gets one delayed distinct copy. Telegram can
// acknowledge the first edit while a client still shows the original inline
// placeholder; an identical retry is rejected as "not modified", so the
// second copy adds an invisible marker at the start of the footer without
// changing any media or card URL.
func TestChosenInlineFinalReassertsWithInvisibleFooterMarker(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 10*progressInterval)
		defer cancel()
		bot := &roundTripFake{}
		h := newProgressDeliveryHandler(bot, store, func(context.Context) error { return nil })
		if _, err := h.svc.Full(ctx, "123456"); err != nil {
			t.Fatalf("warm cache: %v", err)
		}
		h.cfg.InlineReassertDelay = 50 * time.Millisecond
		chosen, footer := chooseProgressDelivery(t, ctx, h, bot)
		if err := h.Handle(ctx, chosen); err != nil {
			t.Fatal(err)
		}
		time.Sleep(120 * time.Millisecond)
		synctest.Wait()
		checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText", "editMessageText")
		calls := bot.find("editMessageText")
		first := richHTML(calls[0].payload)
		second := richHTML(calls[1].payload)
		const marker = "\u2060"
		if strings.Contains(first, marker) || strings.Contains(first, "reassert=1") {
			t.Fatalf("first final edit already carried the reassert marker: %q", first)
		}
		if second == first || second != reassertHTML(first) {
			t.Fatalf("second edit = %q, want footer marker on %q", second, first)
		}
		if strings.Contains(second, "reassert=1") {
			t.Fatalf("reassert changed a media URL: %q", second)
		}
		if !strings.Contains(html.UnescapeString(second), `src="https://xpost.test/api/card/123456?telegram=album"`) {
			t.Fatalf("second edit lost the formal card URL: %q", second)
		}
		if strings.Replace(second, marker, "", 1) != first {
			t.Fatalf("second edit changed more than the footer marker: %q vs %q", second, first)
		}
		if strings.Count(second, marker) != 1 {
			t.Fatalf("reassert marker count = %d: %q", strings.Count(second, marker), second)
		}
		if strings.Replace(htmlFooter(second), marker, "", 1) != footer {
			t.Fatalf("reassert footer = %q, want %q", htmlFooter(second), footer)
		}
		footerAt := strings.Index(second, "<footer>")
		markerAt := strings.Index(second, marker)
		linkAt := strings.Index(second, `<a href="`+progressDeliveryLink+`"`)
		if footerAt < 0 || markerAt != footerAt+len("<footer>") {
			t.Fatalf("reassert marker is not at the start of the footer: %q", second)
		}
		match := traceRef.FindStringSubmatch(second)
		if match == nil {
			t.Fatalf("reassert rich HTML lost trace ID: %q", second)
		}
		traceAt := strings.Index(second, "#"+match[1])
		if linkAt < 0 || markerAt >= linkAt || markerAt >= traceAt {
			t.Fatalf("reassert marker is inside the link or trace id: %q", second)
		}
		for _, call := range calls {
			if call.payload["inline_message_id"] != progressDeliveryInline || payloadIsProgress(call.payload) {
				t.Fatalf("reassert used wrong target or progress: %#v", call.payload)
			}
			assertEmptyKeyboard(t, call.payload)
		}
		if keyboard := bot.find("editMessageReplyMarkup"); len(keyboard) != 0 {
			t.Fatalf("reassert sent a separate keyboard edit: %#v", keyboard)
		}
		events, _ := store.Snapshot(match[1])
		found := false
		for _, event := range events {
			if event.Stage == "reassert" && event.Detail == "inline final reasserted" {
				found = true
			}
		}
		if !found {
			t.Fatalf("reassert event missing for trace %s: %#v", match[1], events)
		}
		h.mu.Lock()
		left := len(h.gates)
		h.mu.Unlock()
		if left != 0 {
			t.Fatalf("gates left open after reassert: %d", left)
		}
	})
}

func TestReassertHTMLMarksFooterWithoutChangingMediaURLs(t *testing.T) {
	const marker = "\u2060"
	const card = `<figure><img src="https://x.test/api/card/123?telegram=album&amp;noFold=1"/></figure>`
	const doc = card +
		`<p>final</p><footer><a href="https://x.com/a/status/1">https://x.com/a/status/1</a><br/>#ABCD1234</footer>`
	got := reassertHTML(doc)
	if got != strings.Replace(doc, "<footer>", "<footer>"+marker, 1) {
		t.Fatalf("reassertHTML = %q, want marker only at footer start", got)
	}
	if strings.Contains(got, "reassert=1") {
		t.Fatalf("reassertHTML changed a card URL: %q", got)
	}
	if !strings.Contains(got, card) {
		t.Fatalf("reassertHTML changed the export card: %q", got)
	}
	if !strings.Contains(got, `<a href="https://x.com/a/status/1">https://x.com/a/status/1</a><br/>#ABCD1234</footer>`) {
		t.Fatalf("reassertHTML changed footer link or trace text: %q", got)
	}
	if markerAt, footerAt := strings.Index(got, marker), strings.Index(got, "<footer>"); markerAt != footerAt+len("<footer>") {
		t.Fatalf("reassert marker is not at the start of the footer: %q", got)
	}
	if strings.Contains(got, marker+"#ABCD1234") || strings.Contains(got, "<a href=\"https://x.com/a/status/1\">"+marker) {
		t.Fatalf("reassert marker polluted copyable link or trace text: %q", got)
	}
	if again := reassertHTML(got); again != got {
		t.Fatalf("reassertHTML is not idempotent: %q -> %q", got, again)
	}
	if strings.Count(got, marker) != 1 {
		t.Fatalf("reassert marker count = %d: %q", strings.Count(got, marker), got)
	}

	const article = `<h2>T</h2><a name="via"></a><footer id="via"><a href="https://x.test/a">https://x.test/a</a><br/>#TRACE123</footer><details><summary>x</summary>y</details>`
	gotArticle := reassertHTML(article)
	if gotArticle != strings.Replace(article, `<footer id="via">`, `<footer id="via">`+marker, 1) {
		t.Fatalf("article reassertHTML = %q", gotArticle)
	}
	if again := reassertHTML(gotArticle); again != gotArticle {
		t.Fatalf("article reassertHTML is not idempotent: %q -> %q", gotArticle, again)
	}

	const multi = `<footer>one <a href="u">u</a></footer><p>x</p>` +
		`<footer data-x="a>b">two <a href="v">v</a><br/>#ABCD1234</footer>`
	gotMulti := reassertHTML(multi)
	if gotMulti != strings.Replace(multi, `<footer data-x="a>b">`, `<footer data-x="a>b">`+marker, 1) {
		t.Fatalf("multi-footer reassertHTML = %q", gotMulti)
	}
	if again := reassertHTML(gotMulti); again != gotMulti {
		t.Fatalf("multi-footer reassertHTML is not idempotent: %q -> %q", gotMulti, again)
	}

	for _, unchanged := range []string{
		`<p>article</p>`,
		`<img src="https://x.test/api/card/123"/>`,
		`<p>text</p><footer/>`,
		"",
	} {
		if got := reassertHTML(unchanged); got != unchanged {
			t.Fatalf("reassertHTML changed footerless content %q -> %q", unchanged, got)
		}
	}
}

func TestSessionReassertRequiresCurrentGeneration(t *testing.T) {
	handler := &Handler{gates: map[string]*editGate{}}
	old := handler.newSession("inline:reassert-race")
	current := handler.newSession("inline:reassert-race")
	called := false
	err := old.reassert(context.Background(), func(context.Context) error {
		called = true
		return nil
	})
	if !isSessionClosed(err) || called {
		t.Fatalf("old session reassert: err=%v called=%v, want session closed", err, called)
	}
	if err := current.final(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := current.reassert(context.Background(), func(context.Context) error {
		called = true
		return nil
	}); err != nil || !called {
		t.Fatalf("current session reassert: err=%v called=%v", err, called)
	}
	current.release(handler)
	old.release(handler)
}

// Quiet and non-inline deliveries never schedule the inline reassert.
func TestInlineReassertSkipsQuietAndChatDeliveries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target deliveryTarget
	}{
		{"quiet inline", deliveryTarget{inlineMessageID: "inline-quiet", kind: "status", id: "123456", quiet: true}},
		{"direct chat", deliveryTarget{chatID: "42", messageID: "77", kind: "status", id: "123456"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, store := progressDeliveryTrace(t)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(ctx, 10*progressInterval)
				defer cancel()
				bot := &roundTripFake{}
				h := newProgressDeliveryHandler(bot, store, func(context.Context) error { return nil })
				if _, err := h.svc.Full(ctx, "123456"); err != nil {
					t.Fatalf("warm cache: %v", err)
				}
				h.cfg.InlineReassertDelay = 50 * time.Millisecond
				if err := h.deliver(ctx, tc.target); err != nil {
					t.Fatal(err)
				}
				time.Sleep(120 * time.Millisecond)
				synctest.Wait()
				checkProgressDeliveryMethods(t, bot, "editMessageText")
				if payloadIsProgress(bot.last("editMessageText")) {
					t.Fatalf("final edit is progress: %#v", bot.last("editMessageText"))
				}
				h.mu.Lock()
				left := len(h.gates)
				h.mu.Unlock()
				if left != 0 {
					t.Fatalf("gates left open: %d", left)
				}
			})
		})
	}
}

// A newer delivery for the same inline message supersedes the old session, so
// its pending reassert must be rejected instead of overwriting the new result.
func TestOldInlineReassertDoesNotOverwriteNewDelivery(t *testing.T) {
	ctx, store := progressDeliveryTrace(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 10*progressInterval)
		defer cancel()
		bot := &roundTripFake{}
		h := newProgressDeliveryHandler(bot, store, func(context.Context) error { return nil })
		if _, err := h.svc.Full(ctx, "123456"); err != nil {
			t.Fatalf("warm cache: %v", err)
		}
		h.cfg.InlineReassertDelay = 50 * time.Millisecond
		chosen, _ := chooseProgressDelivery(t, ctx, h, bot)
		if err := h.Handle(ctx, chosen); err != nil {
			t.Fatal(err)
		}
		if err := h.deliver(ctx, deliveryTarget{
			inlineMessageID: progressDeliveryInline, kind: "status", id: "123456",
			comment: "后续交付", quiet: true,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(120 * time.Millisecond)
		synctest.Wait()
		checkProgressDeliveryMethods(t, bot, "answerInlineQuery", "editMessageText", "editMessageText")
		last := richHTML(bot.last("editMessageText"))
		if !strings.Contains(last, "后续交付") || strings.ContainsAny(last, "\u2060") || strings.Contains(last, "reassert=1") {
			t.Fatalf("stale reassert overwrote the new delivery: %q", last)
		}
		events, _ := store.Snapshot(trace.ID(ctx))
		superseded := false
		for _, event := range events {
			if event.Stage == "reassert" && event.Detail == "superseded" {
				superseded = true
			}
		}
		if !superseded {
			t.Fatalf("stale reassert was not traced as superseded: %#v", events)
		}
		h.mu.Lock()
		left := len(h.gates)
		h.mu.Unlock()
		if left != 0 {
			t.Fatalf("gates left open after superseded reassert: %d", left)
		}
	})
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
		FXBase: base, Timeout: 10 * progressInterval, Budget: 30 * progressInterval, HTTPClient: client,
	})})
	return New(Config{Token: "test-token", PublicBase: "https://xpost.test", APIBase: "https://telegram.test", Client: &http.Client{Transport: bot}, Traces: store}, svc)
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
	if _, progress := botProgress(placeholder); progress ||
		!strings.Contains(placeholder, `<p>正在解析…</p>`) || strings.Contains(placeholder, "<img") ||
		result["thumbnail_url"] != "https://xpost.test/api/card/placeholder" ||
		!strings.Contains(footer, progressDeliveryLink) || !strings.Contains(footer, "#"+trace.ID(ctx)) {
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
