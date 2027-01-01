package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"xpost/internal/logging"
	"xpost/internal/model"
	"xpost/internal/rich"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/upstream"
)

type telegramCall struct {
	method  string
	payload map[string]any
}

type telegramFake struct {
	mu    sync.Mutex
	calls []telegramCall
	// reject makes the fake answer 400 for a payload, so a test can drive the
	// rich downgrade tiers.
	reject func(method string, payload map[string]any) bool
	// answerGuestQuery normally returns a SentGuestMessage with an inline id;
	// tests can override either field to inject failures or missing ids.
	guestInlineMessageID string
	guestResponse        string
	sendRichResponse     string
}

func (f *telegramFake) handler(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	_ = decoder.Decode(&payload)
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	f.mu.Lock()
	f.calls = append(f.calls, telegramCall{method: method, payload: payload})
	reject := f.reject
	guestInlineID := f.guestInlineMessageID
	guestResponse := f.guestResponse
	sendRichResponse := f.sendRichResponse
	f.mu.Unlock()
	w.Header().Set("content-type", "application/json")
	if reject != nil && reject(method, payload) {
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`))
		return
	}
	if method == "answerGuestQuery" {
		if guestResponse != "" {
			_, _ = w.Write([]byte(guestResponse))
			return
		}
		if guestInlineID == "" {
			guestInlineID = "guest-ms-1"
		}
		response, _ := json.Marshal(map[string]any{
			"ok": true,
			"result": map[string]any{
				"inline_message_id": guestInlineID,
			},
		})
		_, _ = w.Write(response)
		return
	}
	if method == "sendRichMessage" && sendRichResponse != "" {
		_, _ = w.Write([]byte(sendRichResponse))
		return
	}
	if method == "sendMessage" || method == "sendRichMessage" {
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77}}`))
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
}

func (f *telegramFake) find(method string) []telegramCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var result []telegramCall
	for _, call := range f.calls {
		if call.method == method {
			result = append(result, call)
		}
	}
	return result
}

type roundTripFake struct {
	mu            sync.Mutex
	calls         []telegramCall
	messageID     int
	guestInlineID string
	guestResponse string
	// handle may return an error or a response. A nil response means the
	// default success body.
	handle func(req *http.Request, method string, payload map[string]any) (*http.Response, error)
}

func (f *roundTripFake) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	_ = req.Body.Close()
	var payload map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	_ = decoder.Decode(&payload)
	method := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	f.mu.Lock()
	f.calls = append(f.calls, telegramCall{method: method, payload: payload})
	handle := f.handle
	guestInlineID := f.guestInlineID
	guestResponse := f.guestResponse
	f.mu.Unlock()
	if handle != nil {
		resp, err := handle(req, method, payload)
		if resp != nil || err != nil {
			return resp, err
		}
	}
	f.mu.Lock()
	if f.messageID == 0 {
		f.messageID = 76
	}
	f.messageID++
	messageID := f.messageID
	f.mu.Unlock()
	responseBody := `{"ok":true,"result":true}`
	if method == "answerGuestQuery" {
		if guestResponse != "" {
			responseBody = guestResponse
		} else {
			if guestInlineID == "" {
				guestInlineID = "guest-ms-1"
			}
			encoded, _ := json.Marshal(map[string]any{
				"ok": true,
				"result": map[string]any{
					"inline_message_id": guestInlineID,
				},
			})
			responseBody = string(encoded)
		}
	} else if method == "sendMessage" || method == "sendRichMessage" {
		responseBody = fmt.Sprintf(`{"ok":true,"result":{"message_id":%d}}`, messageID)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"content-type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(responseBody)),
		Request:    req,
	}, nil
}

func (f *roundTripFake) find(method string) []telegramCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var result []telegramCall
	for _, call := range f.calls {
		if call.method == method {
			result = append(result, call)
		}
	}
	return result
}

func (f *roundTripFake) last(method string) map[string]any {
	calls := f.find(method)
	if len(calls) == 0 {
		return nil
	}
	return calls[len(calls)-1].payload
}

func newTestHandlerWithClient(t *testing.T, status string, client *http.Client) *Handler {
	t.Helper()
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(status))
	}))
	t.Cleanup(upstreamFake.Close)
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			Timeout: time.Second, HTTPClient: upstreamFake.Client(),
		}),
	})
	return New(Config{
		Token: "abc", APIBase: "https://telegram.test", PublicBase: "https://xpost.test",
		Client: client, Traces: trace.NewStore(200, 20),
	}, svc)
}

func (f *telegramFake) last(method string) map[string]any {
	calls := f.find(method)
	if len(calls) == 0 {
		return nil
	}
	return calls[len(calls)-1].payload
}

func newTestHandler(t *testing.T) (*Handler, *telegramFake) {
	t.Helper()
	return newTestHandlerStatus(t, `{"status":{
		"id":"123456","url":"https://x.com/alice/status/123456","text":"hello world","lang":"en",
		"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":12,"replies":3,"retweets":4,"views":500,
		"author":{"name":"Alice","screen_name":"alice","avatar_url":""}
	}}`)
}

// newTestHandlerStatus serves one fixed upstream payload for every path, so a
// test can shape the cached tweet (for example with media).
func newTestHandlerStatus(t *testing.T, status string) (*Handler, *telegramFake) {
	t.Helper()
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(status))
	}))
	t.Cleanup(upstreamFake.Close)
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			Timeout: time.Second, HTTPClient: upstreamFake.Client(),
		}),
	})
	tgFake := &telegramFake{}
	tgServer := httptest.NewServer(http.HandlerFunc(tgFake.handler))
	t.Cleanup(tgServer.Close)
	handler := New(Config{
		Token: "test-token", APIBase: tgServer.URL, PublicBase: "https://xpost.test",
		Client: tgServer.Client(), Traces: trace.NewStore(200, 20),
	}, svc)
	return handler, tgFake
}

func TestInlineResultAppearsImmediately(t *testing.T) {
	handler, fake := newTestHandler(t)
	err := handler.Handle(context.Background(), map[string]any{
		"inline_query": map[string]any{
			"id": "query-1", "query": "https://x.com/alice/status/123456 这句是评价",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := fake.last("answerInlineQuery")
	if payload == nil {
		t.Fatal("answerInlineQuery was not called")
	}
	results, _ := payload["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %#v", payload["results"])
	}
	result, _ := results[0].(map[string]any)
	resultID, _ := result["id"].(string)
	if !strings.HasPrefix(resultID, "xpost-s123456.") || !tracePattern.MatchString(strings.TrimPrefix(resultID, "xpost-s123456.")) {
		t.Fatalf("result id = %#v, want post id + trace", result["id"])
	}
	if personal, _ := payload["is_personal"].(bool); !personal {
		t.Fatalf("inline answer must be personal: %#v", payload)
	}
	content, _ := result["input_message_content"].(map[string]any)
	if _, plain := content["message_text"]; plain {
		t.Fatalf("inline placeholder must use rich progress, not plain text: %#v", content)
	}
	richContent, _ := content["rich_message"].(map[string]any)
	message, _ := richContent["html"].(string)
	if !strings.HasPrefix(message, `<p>正在解析…</p>`) || strings.Contains(message, "<img") || strings.Contains(message, "%") {
		t.Fatalf("inline placeholder must be media-free: %q", message)
	}
	if result["thumbnail_url"] != "https://xpost.test/api/card/placeholder" {
		t.Fatalf("inline result lost its A2 placeholder thumbnail: %#v", result)
	}
	if !strings.Contains(message, `<footer><a href="https://x.com/alice/status/123456">https://x.com/alice/status/123456</a><br/>#`) ||
		!strings.HasSuffix(message, "</footer>") {
		t.Fatalf("inline placeholder lost its footer: %q", message)
	}
	if !traceIDPattern.MatchString(message) {
		t.Fatalf("placeholder has no trace id: %q", message)
	}
	markup, _ := result["reply_markup"].(map[string]any)
	rows, _ := markup["inline_keyboard"].([]any)
	if len(rows) != 1 {
		t.Fatalf("reply_markup = %#v", markup)
	}
	button, _ := rows[0].([]any)[0].(map[string]any)
	if button["text"] != "查看原帖" || button["url"] != "https://x.com/alice/status/123456" {
		t.Fatalf("button = %#v", button)
	}
	if _, ok := button["callback_data"]; ok {
		t.Fatalf("new candidate must not carry a parse callback: %#v", button)
	}
}

func TestCallbackKeepsInlineComment(t *testing.T) {
	handler, fake := newTestHandler(t)
	err := handler.Handle(context.Background(), map[string]any{
		"inline_query": map[string]any{
			"id": "query-token", "query": "https://x.com/alice/status/123456 这句是评价",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	target := inlineTarget{kind: "status", id: "123456", comment: "这句是评价"}
	token := handler.rememberComment(target)
	if token == "" {
		t.Fatal("missing comment token")
	}
	// This is the legacy keyboard shape; new inline answers use a URL button.
	callbackData := "parse:status:123456:" + token
	err = handler.Handle(context.Background(), map[string]any{
		"callback_query": map[string]any{
			"id": "callback-token", "data": callbackData, "inline_message_id": "inline-token",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	final := edits[len(edits)-1].payload
	richMessage, _ := final["rich_message"].(map[string]any)
	html, _ := richMessage["html"].(string)
	if !strings.Contains(html, "这句是评价") {
		t.Fatalf("callback lost the inline comment: %q", html)
	}
}

func TestInlineChosenSharesTraceLineage(t *testing.T) {
	handler, fake := newTestHandler(t)
	handler.cfg.Traces = trace.NewStore(10, 128)
	query := "https://x.com/alice/status/123456"
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "lineage-query", "query": query, "from": map[string]any{"id": json.Number("41")},
	}}); err != nil {
		t.Fatal(err)
	}
	answer := fake.last("answerInlineQuery")
	results, _ := answer["results"].([]any)
	candidate, _ := results[0].(map[string]any)
	resultID, _ := candidate["id"].(string)
	traceID := strings.TrimPrefix(resultID, "xpost-s123456.")
	if !validTraceID(traceID) {
		t.Fatalf("candidate trace = %q", traceID)
	}
	if err := handler.Handle(context.Background(), map[string]any{"chosen_inline_result": map[string]any{
		"result_id": resultID, "inline_message_id": "lineage-inline", "query": query,
		"from": map[string]any{"id": json.Number("41")},
	}}); err != nil {
		t.Fatal(err)
	}
	events, ok := handler.cfg.Traces.Snapshot(traceID)
	if !ok {
		t.Fatalf("trace %q was not retained", traceID)
	}
	var inlineUpdate, chosenUpdate, chosenDelivery bool
	for _, event := range events {
		if event.Stage != "update" && event.Stage != "chosen" {
			continue
		}
		inlineUpdate = inlineUpdate || strings.Contains(event.Detail, "kind=inline_query")
		chosenUpdate = chosenUpdate || strings.Contains(event.Detail, "kind=chosen_inline_result")
		chosenDelivery = chosenDelivery || event.Stage == "chosen"
	}
	if !inlineUpdate || !chosenUpdate || !chosenDelivery {
		t.Fatalf("lineage events missing: %#v", events)
	}
}

func htmlFooter(html string) string {
	_, after, ok := strings.Cut(html, "<footer>")
	if !ok {
		return ""
	}
	body, _, ok := strings.Cut(after, "</footer>")
	if !ok {
		return ""
	}
	return "<footer>" + body + "</footer>"
}

// The inline result thumbnail prewarms a quick thumb card variant so Telegram
// fetches a lightweight preview, while the final rich message references the
// formal card URL that carries translation. The two URLs must differ so
// Telegram's media cache cannot reuse the preview for the final message.
func TestInlineResultPrewarmsExportCardThumbnail(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		query string
		thumb string
		final string
		photo bool
	}{
		{"default", "https://x.com/alice/status/123456", "https://xpost.test/api/card/123456?telegram=album&thumb=1", "https://xpost.test/api/card/123456?telegram=album", false},
		{"father flag", "https://x.com/alice/status/123456 -f", "https://xpost.test/api/card/123456?noFather=1&telegram=album&thumb=1", "https://xpost.test/api/card/123456?noFather=1&telegram=album", false},
		{"son flag", "https://x.com/alice/status/123456 -s", "https://xpost.test/api/card/123456?noSon=1&telegram=album&thumb=1", "https://xpost.test/api/card/123456?noSon=1&telegram=album", false},
		{"translation flag", "https://x.com/alice/status/123456 -t", "https://xpost.test/api/card/123456?translationOnly=1&telegram=album&thumb=1", "https://xpost.test/api/card/123456?translationOnly=1&telegram=album", false},
		{"no media flag", "https://x.com/alice/status/123456 -n", "https://xpost.test/api/card/123456?noMedia=1&telegram=album&thumb=1", "https://xpost.test/api/card/123456?noMedia=1&telegram=album&noFold=1", false},
		{"refresh flag", "https://x.com/alice/status/123456 -r", "https://xpost.test/api/card/123456?telegram=album&thumb=1", "https://xpost.test/api/card/123456?telegram=album", false},
		{"father and son flags", "https://x.com/alice/status/123456 -fs", "https://xpost.test/api/card/123456?noFather=1&noSon=1&telegram=album&thumb=1", "https://xpost.test/api/card/123456?noFather=1&noSon=1&telegram=album", false},
		{"photo flag", "https://x.com/alice/status/123456 -p", "https://xpost.test/api/card/123456?thumb=1", "https://xpost.test/api/card/123456", true},
		{"photo with view flags", "https://x.com/alice/status/123456 -pfs", "https://xpost.test/api/card/123456?noFather=1&noSon=1&thumb=1", "https://xpost.test/api/card/123456?noFather=1&noSon=1", true},
	} {
		if tc.thumb == tc.final {
			t.Fatalf("%s: thumb URL must differ from the final card URL: %q", tc.name, tc.thumb)
		}
		t.Run(tc.name, func(t *testing.T) {
			rt := &roundTripFake{}
			handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt})
			handler.cfg.InlineReassertDelay = 20 * time.Millisecond
			if err := handler.Handle(ctx, map[string]any{"inline_query": map[string]any{
				"id": "q-thumb", "query": tc.query, "from": map[string]any{"id": json.Number("77")},
			}}); err != nil {
				t.Fatalf("inline query: %v", err)
			}
			payload := rt.last("answerInlineQuery")
			results, _ := payload["results"].([]any)
			if len(results) != 1 {
				t.Fatalf("results = %#v", payload["results"])
			}
			result := objectOf(results[0])
			if result["thumbnail_url"] != "https://xpost.test/api/card/placeholder" {
				t.Fatalf("inline result lost its A2 placeholder thumbnail: %#v", result)
			}
			if result["reply_markup"] == nil {
				t.Fatal("inline result lost its temporary keyboard")
			}
			placeholder := richHTML(objectOf(result["input_message_content"]))
			if !strings.Contains(placeholder, `<p>正在解析…</p>`) || strings.Contains(placeholder, "<img") || strings.Contains(placeholder, "%") {
				t.Fatalf("inline placeholder must be media-free: %q", placeholder)
			}

			const inlineID = "im-thumb"
			if err := handler.Handle(ctx, map[string]any{"chosen_inline_result": map[string]any{
				"result_id": result["id"], "inline_message_id": inlineID, "query": tc.query,
				"from": map[string]any{"id": json.Number("77")},
			}}); err != nil {
				t.Fatalf("chosen inline: %v", err)
			}
			if keyboard := rt.find("editMessageReplyMarkup"); len(keyboard) != 0 {
				t.Fatalf("chosen inline sent a separate keyboard edit: %#v", keyboard)
			}
			time.Sleep(120 * time.Millisecond)
			if tc.photo {
				mediaCalls := rt.find("editMessageMedia")
				if len(mediaCalls) != 1 {
					t.Fatalf("editMessageMedia calls = %d, want the final photo edit only", len(mediaCalls))
				}
				final := mediaCalls[0].payload
				if got := text(objectOf(final["media"])["media"]); got != tc.final {
					t.Fatalf("final photo media = %q, want %q", got, tc.final)
				}
				if final["inline_message_id"] != inlineID {
					t.Fatalf("final photo target = %#v", final)
				}
				assertEmptyKeyboard(t, final)
				if edits := rt.find("editMessageText"); len(edits) != 0 {
					t.Fatalf("photo delivery sent unexpected rich edits: %#v", edits)
				}
				return
			}
			edits := rt.find("editMessageText")
			if len(edits) != 2 {
				t.Fatalf("editMessageText calls = %d, want final plus reassert", len(edits))
			}
			final := edits[0].payload
			if final["inline_message_id"] != inlineID || payloadIsProgress(final) {
				t.Fatalf("final edit = %#v", final)
			}
			assertEmptyKeyboard(t, final)
			doc := richHTML(final)
			if !strings.Contains(html.UnescapeString(doc), `src="`+tc.final+`"`) {
				t.Fatalf("final rich card does not reference the formal card %q: %s", tc.final, doc)
			}
			if strings.Contains(html.UnescapeString(doc), `src="`+tc.thumb+`"`) {
				t.Fatalf("final rich card reused the thumb preview URL %q: %s", tc.thumb, doc)
			}
			if htmlFooter(placeholder) != htmlFooter(doc) {
				t.Fatalf("candidate footer %q changed in final %q", htmlFooter(placeholder), htmlFooter(doc))
			}
			reassert := edits[1].payload
			reassertDoc := richHTML(reassert)
			const marker = "\u2060"
			if reassert["inline_message_id"] != inlineID || payloadIsProgress(reassert) {
				t.Fatalf("reassert edit = %#v", reassert)
			}
			assertEmptyKeyboard(t, reassert)
			if reassertDoc != reassertHTML(doc) {
				t.Fatalf("reassert rich card = %q, want footer marker on %q", reassertDoc, doc)
			}
			if strings.Contains(reassertDoc, "reassert=1") {
				t.Fatalf("reassert rich card changed a media URL: %s", reassertDoc)
			}
			if strings.Replace(reassertDoc, marker, "", 1) != doc {
				t.Fatalf("reassert rich card changed more than the footer marker: %s vs %s", reassertDoc, doc)
			}
			if !strings.Contains(html.UnescapeString(reassertDoc), `src="`+tc.final+`"`) {
				t.Fatalf("reassert rich card does not reference formal card %q: %s", tc.final, reassertDoc)
			}
			if strings.Contains(html.UnescapeString(reassertDoc), `src="`+tc.thumb+`"`) {
				t.Fatalf("reassert rich card reused the thumb preview URL %q: %s", tc.thumb, reassertDoc)
			}
			if strings.Replace(htmlFooter(reassertDoc), marker, "", 1) != htmlFooter(placeholder) {
				t.Fatalf("reassert footer %q changed from candidate %q", htmlFooter(reassertDoc), htmlFooter(placeholder))
			}
			footerAt := strings.Index(reassertDoc, "<footer>")
			markerAt := strings.Index(reassertDoc, marker)
			if footerAt < 0 || markerAt != footerAt+len("<footer>") {
				t.Fatalf("reassert marker is not at the start of the footer: %s", reassertDoc)
			}
			if strings.Contains(reassertDoc, marker+"#") || strings.Contains(reassertDoc, ">"+marker+"#") {
				t.Fatalf("reassert marker polluted the trace id or link: %s", reassertDoc)
			}
			if match := traceRef.FindStringSubmatch(reassertDoc); match == nil {
				t.Fatalf("reassert rich card lost trace ID: %s", reassertDoc)
			}
		})
	}

	t.Run("article", func(t *testing.T) {
		rt := &roundTripFake{}
		handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt})
		if err := handler.Handle(ctx, map[string]any{"inline_query": map[string]any{
			"id": "q-article", "query": "https://x.com/i/article/123456",
		}}); err != nil {
			t.Fatal(err)
		}
		results, _ := rt.last("answerInlineQuery")["results"].([]any)
		if len(results) != 1 || objectOf(results[0])["thumbnail_url"] != "https://xpost.test/api/card/placeholder" {
			t.Fatalf("article inline result lost its A2 placeholder thumbnail: %#v", results)
		}
		if objectOf(results[0])["reply_markup"] == nil {
			t.Fatalf("article inline result lost its temporary keyboard: %#v", results[0])
		}
	})

	t.Run("empty public base", func(t *testing.T) {
		rt := &roundTripFake{}
		handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt})
		handler.cfg.PublicBase = ""
		if err := handler.Handle(ctx, map[string]any{"inline_query": map[string]any{
			"id": "q-thumb", "query": "https://x.com/alice/status/123456",
		}}); err != nil {
			t.Fatal(err)
		}
		results, _ := rt.last("answerInlineQuery")["results"].([]any)
		if len(results) != 1 || objectOf(results[0])["thumbnail_url"] != nil {
			t.Fatalf("empty PublicBase must not emit a relative thumbnail URL: %#v", results)
		}
		if objectOf(results[0])["reply_markup"] == nil {
			t.Fatalf("inline result lost its temporary keyboard: %#v", results[0])
		}
	})
}

func TestInlineNoMediaOmitsPostMediaAndPreviewImages(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, mediaStatus)
	ctx := context.Background()
	query := "https://x.com/alice/status/123456 -fn"
	if err := handler.Handle(ctx, map[string]any{"inline_query": map[string]any{
		"id": "q-no-media", "query": query, "from": map[string]any{"id": "42"},
	}}); err != nil {
		t.Fatalf("inline query: %v", err)
	}
	results, _ := fake.last("answerInlineQuery")["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("inline results = %#v", results)
	}
	result := objectOf(results[0])
	if got := text(result["id"]); !strings.HasPrefix(got, "xpost-s123456-fn.") || !statusResultPattern.MatchString(got) {
		t.Fatalf("result id = %q, want -fn suffix with trace", got)
	}
	if result["thumbnail_url"] != "https://xpost.test/api/card/placeholder" {
		t.Fatalf("no-media inline result lost its A2 placeholder thumbnail: %#v", result)
	}
	if err := handler.Handle(ctx, map[string]any{"chosen_inline_result": map[string]any{
		"result_id": result["id"], "inline_message_id": "im-no-media", "query": query,
	}}); err != nil {
		t.Fatalf("chosen inline: %v", err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("chosen inline did not edit the final rich message")
	}
	final := edits[len(edits)-1].payload
	if payloadIsProgress(final) {
		t.Fatalf("last edit is still progress: %#v", final)
	}
	doc := richHTML(final)
	decoded := html.UnescapeString(doc)
	for _, want := range []string{
		`/api/card/123456?noFather=1&amp;noMedia=1&amp;telegram=album`,
		"gallery post",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("no-media rich HTML lacks %q: %s", want, doc)
		}
	}
	for _, unwanted := range []string{"pbs.twimg.com/media/one.jpg", "/api/img?u=", "/api/video?u=", "panel=link"} {
		if strings.Contains(decoded, unwanted) {
			t.Fatalf("no-media rich HTML kept %q: %s", unwanted, doc)
		}
	}
	if len(fake.find("editMessageMedia")) != 0 {
		t.Fatal("no-media rich delivery used photo delivery")
	}
}

func TestCallbackNoMediaKeepsFlags(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, mediaStatus)
	if err := handler.Handle(context.Background(), map[string]any{
		"callback_query": map[string]any{
			"id": "cb-no-media", "data": "parse:status:123456-n", "inline_message_id": "im-cb-no-media",
		},
	}); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("callback no-media delivery did not edit the message")
	}
	doc := richHTML(edits[len(edits)-1].payload)
	decoded := html.UnescapeString(doc)
	if !strings.Contains(decoded, "/api/card/123456?noMedia=1&telegram=album") {
		t.Fatalf("callback no-media card URL missing: %s", doc)
	}
	for _, unwanted := range []string{"pbs.twimg.com/media/one.jpg", "/api/img?u=", "/api/video?u="} {
		if strings.Contains(decoded, unwanted) {
			t.Fatalf("callback no-media rich HTML kept %q: %s", unwanted, doc)
		}
	}
}

func TestDirectNoMediaOmitsPostMediaAndPreviewImages(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, mediaStatus)
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("9"), "chat": map[string]any{"id": json.Number("42")},
			"from": map[string]any{"is_bot": false},
			"text": "https://x.com/alice/status/123456 -n",
		},
	}); err != nil {
		t.Fatalf("direct -n delivery: %v", err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("direct -n message did not send a final edit")
	}
	final := edits[len(edits)-1].payload
	doc := richHTML(final)
	decoded := html.UnescapeString(doc)
	if payloadIsProgress(final) || !strings.Contains(decoded, "/api/card/123456?noMedia=1&telegram=album") {
		t.Fatalf("direct no-media card URL missing: %s", doc)
	}
	for _, unwanted := range []string{"pbs.twimg.com/media/one.jpg", "/api/img?u=", "/api/video?u=", "panel=link"} {
		if strings.Contains(decoded, unwanted) {
			t.Fatalf("direct no-media rich HTML kept %q: %s", unwanted, doc)
		}
	}
}

// A fast chosen inline lookup clears the transport-only keyboard in the final
// edit itself. A separate editMessageReplyMarkup races the final edit and can
// restore the 12% placeholder after the result has rendered.
func TestChosenInlineClearsKeyboardThenFinal(t *testing.T) {
	t.Run("fast lookup", func(t *testing.T) {
		rt := &roundTripFake{}
		handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt})
		ctx := context.Background()
		const query = "https://x.com/alice/status/123456"
		if err := handler.Handle(ctx, map[string]any{"inline_query": map[string]any{
			"id": "q-final", "query": query, "from": map[string]any{"id": json.Number("77")},
		}}); err != nil {
			t.Fatal(err)
		}
		results := rt.last("answerInlineQuery")["results"].([]any)
		candidate := objectOf(results[0])
		placeholder := richHTML(objectOf(candidate["input_message_content"]))
		if _, err := handler.svc.Full(ctx, "123456"); err != nil {
			t.Fatalf("warm cache: %v", err)
		}
		if err := handler.Handle(ctx, map[string]any{"chosen_inline_result": map[string]any{
			"result_id": candidate["id"], "inline_message_id": "im-final", "query": query,
			"from": map[string]any{"id": json.Number("77")},
		}}); err != nil {
			t.Fatal(err)
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if len(rt.calls) != 2 || rt.calls[0].method != "answerInlineQuery" || rt.calls[1].method != "editMessageText" {
			t.Fatalf("want inline answer then the final edit only, got %#v", rt.calls)
		}
		final := rt.calls[1].payload
		assertEmptyKeyboard(t, final)
		html := richHTML(final)
		if final["inline_message_id"] != "im-final" || payloadIsProgress(final) || !strings.Contains(html, "gallery post") {
			t.Fatalf("want final post in the first post-chosen edit: %#v", final)
		}
		if footer := htmlFooter(placeholder); footer == "" || footer != htmlFooter(html) {
			t.Fatalf("candidate footer %q != final footer %q", footer, htmlFooter(html))
		}
		match := traceRef.FindStringSubmatch(html)
		if match == nil {
			t.Fatalf("final rich HTML lost trace ID: %q", html)
		}
		events, _ := handler.cfg.Traces.Snapshot(match[1])
		var handoffs int
		var handoff, finalStart uint64
		for _, event := range events {
			if event.Bot != nil && event.Bot.Method == "editMessageReplyMarkup" {
				t.Fatalf("chosen inline sent a separate keyboard edit: %+v", event)
			}
			if event.Stage == "progress" && event.Detail == "worker joined; handing off to final delivery" {
				handoffs++
				handoff = event.Seq
			}
			if event.Stage == "bot_start" && event.Bot != nil && event.Bot.Kind == "final_rich" {
				finalStart = event.Seq
			}
		}
		if handoffs != 1 || handoff >= finalStart {
			t.Fatalf("want one joined progress handoff before final edit, got %d (handoff %d, final %d)", handoffs, handoff, finalStart)
		}
	})

	t.Run("lookup failure", func(t *testing.T) {
		rt := &roundTripFake{}
		handler := newTestHandlerWithClient(t, "not-json", &http.Client{Transport: rt})
		ctx := context.Background()
		const query = "https://x.com/alice/status/123456"
		if err := handler.Handle(ctx, map[string]any{"inline_query": map[string]any{
			"id": "q-final", "query": query, "from": map[string]any{"id": json.Number("77")},
		}}); err != nil {
			t.Fatal(err)
		}
		results := rt.last("answerInlineQuery")["results"].([]any)
		candidate := objectOf(results[0])
		_ = handler.Handle(ctx, map[string]any{"chosen_inline_result": map[string]any{
			"result_id": candidate["id"], "inline_message_id": "im-final", "query": query,
			"from": map[string]any{"id": json.Number("77")},
		}})
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if len(rt.calls) != 2 || rt.calls[0].method != "answerInlineQuery" || rt.calls[1].method != "editMessageText" {
			t.Fatalf("want inline answer then the failure edit only, got %#v", rt.calls)
		}
		fail := rt.calls[1].payload
		assertEmptyKeyboard(t, fail)
		if fail["inline_message_id"] != "im-final" || payloadIsProgress(fail) || richHTML(fail) == "" {
			t.Fatalf("want failure edit with empty keyboard in one request: %#v", fail)
		}
	})
}

func assertEmptyKeyboard(t *testing.T, payload map[string]any) {
	t.Helper()
	rows, ok := objectOf(payload["reply_markup"])["inline_keyboard"].([]any)
	if !ok || len(rows) != 0 {
		t.Fatalf("want an empty inline keyboard: %#v", payload["reply_markup"])
	}
}

func TestDuplicateChosenDoesNotRewriteFinal(t *testing.T) {
	handler, fake := newTestHandler(t)
	handler.cfg.InlineReassertDelay = 20 * time.Millisecond
	chosen := map[string]any{"chosen_inline_result": map[string]any{
		"result_id": "xpost-s123456", "inline_message_id": "im-dup",
		"query": "https://x.com/alice/status/123456",
	}}
	if err := handler.Handle(context.Background(), chosen); err != nil {
		t.Fatal(err)
	}
	if keyboardEdits := len(fake.find("editMessageReplyMarkup")); keyboardEdits != 0 {
		t.Fatalf("chosen inline sent %d separate keyboard edits, want none", keyboardEdits)
	}
	time.Sleep(120 * time.Millisecond)
	bodyEdits := len(fake.find("editMessageText"))
	if bodyEdits != 2 {
		t.Fatalf("first chosen editMessageText calls = %d, want final plus reassert", bodyEdits)
	}
	final := fake.last("editMessageText")
	if payloadIsProgress(final) {
		t.Fatalf("first chosen edit is still progress: %#v", final)
	}
	assertEmptyKeyboard(t, final)
	if err := handler.Handle(context.Background(), chosen); err != nil {
		t.Fatal(err)
	}
	if len(fake.find("editMessageText")) != bodyEdits || len(fake.find("editMessageReplyMarkup")) != 0 {
		t.Fatal("duplicate chosen edited the message again")
	}
}

func TestChosenAutoParsesInlineMessage(t *testing.T) {
	handler, fake := newTestHandler(t)
	err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-auto",
			"query": "https://x.com/alice/status/123456 这句是评价",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fake.last("answerInlineQuery") != nil {
		t.Fatal("chosen must not answer another inline query")
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("chosen inline issued no editMessageText")
	}
	final := edits[len(edits)-1].payload
	if payloadIsProgress(final) {
		t.Fatalf("last edit is still progress: %#v", final)
	}
	markup, _ := final["reply_markup"].(map[string]any)
	if markup == nil || len(markup["inline_keyboard"].([]any)) != 0 {
		t.Fatalf("chosen must clear the temporary keyboard: %#v", final["reply_markup"])
	}
	richMessage, _ := final["rich_message"].(map[string]any)
	html, _ := richMessage["html"].(string)
	if !strings.Contains(html, "Alice") || !strings.Contains(html, "hello world") {
		t.Fatalf("final rich html = %q", html)
	}
	// The body sits in the fold; the user's comment stays outside it.
	detailsEnd := strings.Index(html, "</details>")
	commentAt := strings.Index(html, "<blockquote><p>这句是评价</p></blockquote>")
	if detailsEnd < 0 || commentAt < detailsEnd {
		t.Fatalf("comment must directly follow details: %q", html)
	}
}

func TestCallbackClearsButtonsAndFinishesRich(t *testing.T) {
	handler, fake := newTestHandler(t)
	err := handler.Handle(context.Background(), map[string]any{
		"callback_query": map[string]any{
			"id": "callback-1", "data": "parse:status:123456", "inline_message_id": "inline-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fake.last("answerCallbackQuery") == nil {
		t.Fatal("answerCallbackQuery was not called")
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("inline callback issued no editMessageText")
	}
	final := edits[len(edits)-1].payload
	if payloadIsProgress(final) {
		t.Fatalf("last edit is still progress: %#v", final)
	}
	richMessage, _ := final["rich_message"].(map[string]any)
	if richMessage == nil || richMessage["html"] == "" {
		t.Fatalf("final edit missing rich_message: %#v", final)
	}
	markup, _ := final["reply_markup"].(map[string]any)
	rows, _ := markup["inline_keyboard"].([]any)
	if len(rows) != 0 {
		t.Fatalf("final reply_markup must be empty: %#v", markup)
	}
}

func TestDirectMessageEditsPlaceholder(t *testing.T) {
	handler, fake := newTestHandler(t)
	err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("9"),
			"chat":       map[string]any{"id": json.Number("42")},
			"from":       map[string]any{"is_bot": false},
			"text":       "https://x.com/alice/status/123456 这个不错",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sent := fake.last("sendRichMessage")
	if sent == nil {
		t.Fatal("direct message placeholder was not sent")
	}
	if sent["chat_id"] != "42" {
		t.Fatalf("chat_id = %#v", sent["chat_id"])
	}
	placeholderText := richHTML(sent)
	if !strings.Contains(placeholderText, "<p>[") || !strings.Contains(placeholderText, "%</p>") ||
		!strings.Contains(placeholderText, `<a href="https://x.com/alice/status/123456">`) {
		t.Fatalf("direct placeholder must be a bar plus footer: %q", placeholderText)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("direct chat did not send the final edit")
	}
	// A fast lookup intentionally skips progress edits: the 12% placeholder
	// already exists, and the final card follows immediately.
	final := edits[len(edits)-1].payload
	if final["chat_id"] != "42" || final["message_id"] != "77" {
		t.Fatalf("final edit target = %#v", final)
	}
	if final["rich_message"] == nil {
		t.Fatalf("direct message final edit missing rich_message: %#v", final)
	}
	richMessage := final["rich_message"].(map[string]any)
	html, _ := richMessage["html"].(string)
	if !strings.Contains(html, "这个不错") {
		t.Fatalf("comment after link should be included: %q", html)
	}
}

// A webhook retry with a new update_id must not send a second 12% placeholder
// for the same user message after the first delivery already finished.
func TestDuplicateMessageUpdateDoesNotStartSecondProgress(t *testing.T) {
	handler, fake := newTestHandler(t)
	update := func(updateID string) map[string]any {
		return map[string]any{
			"update_id": json.Number(updateID),
			"message": map[string]any{
				"message_id": json.Number("9"),
				"chat":       map[string]any{"id": json.Number("42")},
				"from":       map[string]any{"is_bot": false},
				"text":       "https://x.com/alice/status/123456",
			},
		}
	}
	for _, updateID := range []string{"100", "101"} {
		if err := handler.Handle(context.Background(), update(updateID)); err != nil {
			t.Fatal(err)
		}
	}
	if sends := fake.find("sendRichMessage"); len(sends) != 1 {
		t.Fatalf("duplicate update sent %d placeholders, want 1", len(sends))
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("first delivery never edited the placeholder")
	}
	if richHTML(edits[len(edits)-1].payload) == "" {
		t.Fatalf("last edit is not the final rich message: %#v", edits[len(edits)-1].payload)
	}
}

// A structural tag Telegram rejects (here every blockquote) must fall through
// to the safe tier instead of losing the message; the comment and trace stay.
func TestRichSafeFallbackDropsStructuralTags(t *testing.T) {
	handler, fake := newTestHandler(t)
	fake.reject = func(method string, payload map[string]any) bool {
		if method != "editMessageText" {
			return false
		}
		return strings.Contains(richHTML(payload), "<blockquote>")
	}
	err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("9"),
			"chat":       map[string]any{"id": json.Number("42")},
			"from":       map[string]bool{"is_bot": false},
			"text":       "https://x.com/alice/status/123456 这句是评价",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	final := richHTML(edits[len(edits)-1].payload)
	if strings.Contains(final, "<blockquote>") {
		t.Fatalf("safe tier still carries a blockquote: %s", final)
	}
	for _, want := range []string{"这句是评价", "<details>", "<footer><a href="} {
		if !strings.Contains(final, want) {
			t.Fatalf("safe tier lost %q: %s", want, final)
		}
	}
}

func TestSplitQuery(t *testing.T) {
	query, comment := splitQuery("-p https://x.com/a/status/123456 说得好")
	if !strings.Contains(query, "https://x.com/a/status/123456") {
		t.Fatalf("query = %q", query)
	}
	if comment != "说得好" {
		t.Fatalf("comment = %q", comment)
	}
}

func TestSplitQueryStripsTrackingParams(t *testing.T) {
	query, comment := splitQuery("https://x.com/a/status/123456?s=20&t=abc 说得好")
	if strings.Contains(query, "?") || strings.Contains(query, "s=20") {
		t.Fatalf("tracking parameters survived: %q", query)
	}
	if !strings.HasPrefix(query, "https://x.com/a/status/123456") {
		t.Fatalf("query = %q", query)
	}
	if comment != "说得好" {
		t.Fatalf("comment = %q", comment)
	}
	if got := linkOnly("https://x.com/a/status/123456?s=20&t=abc 说得好"); got != "https://x.com/a/status/123456" {
		t.Fatalf("linkOnly = %q", got)
	}
}

func TestProgressBarsKeepFullWidthAndMatchedCells(t *testing.T) {
	for index, style := range progressStyles {
		for _, pct := range []int{0, 12, 35, 68, 90, 100} {
			doc := progressHTML(style, float64(pct)/100, "", "")
			line := strings.TrimSuffix(strings.TrimPrefix(doc, "<p>["), fmt.Sprintf("] %d%%</p>", pct))
			cells := []rune(line)
			if len(cells) != progressWidth {
				t.Fatalf("style %d pct %d: bar %q has %d cells, want %d", index, pct, line, len(cells), progressWidth)
			}
			filled := (progressWidth*pct + 50) / 100
			if got := strings.Count(string(cells[:filled]), style.fill); got != filled {
				t.Fatalf("style %d pct %d: filled cells %d, want %d in %q", index, pct, got, filled, line)
			}
			for _, cell := range cells[filled:] {
				if string(cell) != style.empty {
					t.Fatalf("style %d pct %d: empty cell %q in %q", index, pct, string(cell), line)
				}
			}
		}
	}
}

func TestProgressHTMLUsesFooter(t *testing.T) {
	link := "https://x.com/alice/status/123456"
	text := progressHTML(progressStyles[0], 0.35, link, "ABC123")
	if !strings.Contains(text, "<p>[########") || !strings.Contains(text, "] 35%</p>") {
		t.Fatalf("progress body = %q", text)
	}
	if strings.Contains(text, "正在读取推文") {
		t.Fatalf("progress must not carry a text hint: %q", text)
	}
	if !strings.Contains(text, `<footer><a href="`+link+`">`+link+`</a><br/>#ABC123</footer>`) {
		t.Fatalf("progress footer = %q", text)
	}
	if strings.Contains(text, "正在封装") || strings.Contains(text, "正在整理") {
		t.Fatalf("progress label must stay fixed: %q", text)
	}
}

// The single worker sends only while a delivery is waiting, advances stages
// monotonically, and cannot write after stop(). synctest advances the timer
// without wall-clock sleeps.
func TestProgressWorkerStagesOnlyWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := &Handler{}
		var edits []string
		runner := handler.newProgress(context.Background(), progressStyles[0],
			"https://x.com/alice/status/1", "ABCDEFGH", func(value string) error {
				edits = append(edits, value)
				return nil
			})
		runner.set(0.35)
		time.Sleep(progressInterval + time.Second)
		runner.set(0.68)
		time.Sleep(progressInterval + time.Second)
		runner.stop()

		if len(edits) != 2 || !strings.Contains(edits[0], "35%") || !strings.Contains(edits[1], "68%") {
			t.Fatalf("progress edits = %#v, want 35%% then 68%%", edits)
		}
		for _, edit := range edits {
			if !strings.Contains(edit, `<footer><a href="https://x.com/alice/status/1">https://x.com/alice/status/1</a><br/>#ABCDEFGH</footer>`) {
				t.Fatalf("progress frame lost its footer: %q", edit)
			}
		}
		before := len(edits)
		runner.set(0.90)
		time.Sleep(progressInterval)
		if len(edits) != before {
			t.Fatalf("progress wrote after stop: %#v", edits[before:])
		}
	})
}

// stop() joins the worker: an edit already in flight must finish before stop
// returns, so the final sender cannot race it.
func TestProgressStopJoinsInflightEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := &Handler{}
		entered := make(chan struct{})
		release := make(chan struct{})
		runner := handler.newProgress(context.Background(), progressStyles[0],
			"https://x.com/alice/status/1", "ABCDEFGH", func(string) error {
				close(entered)
				<-release
				return nil
			})
		runner.set(0.35)
		time.Sleep(progressInterval + time.Second)
		<-entered

		stopped := make(chan struct{})
		go func() {
			runner.stop()
			close(stopped)
		}()
		synctest.Wait()
		select {
		case <-stopped:
			t.Fatal("stop returned before the in-flight edit finished")
		default:
		}
		close(release)
		<-stopped
	})
}

// A newer delivery must invalidate the old generation: its final edit and any
// queued progress edit are rejected instead of overwriting the newer result.
func TestSessionGenerationRejectsOldProgress(t *testing.T) {
	handler := &Handler{gates: map[string]*editGate{}}
	first := handler.newSession("inline:1")
	second := handler.newSession("inline:1")

	calls := 0
	if err := second.final(context.Background(), func(context.Context) error {
		calls++
		return nil
	}); err != nil {
		t.Fatalf("second final: %v", err)
	}
	if err := first.progress(context.Background(), func(context.Context) error {
		calls++
		return nil
	}); !isSessionClosed(err) {
		t.Fatalf("old progress error = %v, want session closed", err)
	}
	if err := first.final(context.Background(), func(context.Context) error {
		calls++
		return nil
	}); !isSessionClosed(err) {
		t.Fatalf("old final error = %v, want session closed", err)
	}
	if calls != 1 {
		t.Fatalf("old generation wrote %d times, want 1", calls)
	}
}

// A quiet in-place delivery skips begin but still owns a gate. Releasing it
// must delete only its own gate; a stale progress pointer is then rejected.
func TestSessionReleaseClosesOwnGate(t *testing.T) {
	handler := &Handler{gates: map[string]*editGate{}}
	session := handler.newSession("quiet:1")
	if len(handler.gates) != 1 {
		t.Fatalf("gates = %d, want 1", len(handler.gates))
	}
	session.release(handler)
	handler.mu.Lock()
	_, exists := handler.gates["quiet:1"]
	handler.mu.Unlock()
	if exists {
		t.Fatal("quiet delivery leaked its gate")
	}
	if err := session.progress(context.Background(), func(context.Context) error {
		t.Fatal("released session wrote progress")
		return nil
	}); !isSessionClosed(err) {
		t.Fatalf("released session error = %v, want session closed", err)
	}
}

// A canceled worker context must not suppress the failure hint: failure uses a
// fresh short context with the same trace values.
func TestFailureUsesFreshContext(t *testing.T) {
	handler, fake := newTestHandler(t)
	session := handler.newSession("inline:fail")
	defer session.release(handler)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	handler.failure(ctx, deliveryTarget{
		inlineMessageID: "inline:fail", kind: "status", id: "123456",
	}, "测试失败", session)
	edits := fake.find("editMessageText")
	if len(edits) != 1 {
		t.Fatalf("failure edits = %d, want 1", len(edits))
	}
	if payloadIsProgress(edits[0].payload) || !strings.Contains(richHTML(edits[0].payload), "测试失败") {
		t.Fatalf("failure payload = %#v", edits[0].payload)
	}
	assertEmptyKeyboard(t, edits[0].payload)
}

// A rate-limit wait must stop when the final budget expires instead of sleeping
// past the worker deadline.
func TestWaitFinalStopsOnBudgetDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if waitFinal(ctx, time.Hour) {
		t.Fatal("waitFinal ignored the final budget")
	}
}

// Two deliveries for the same key are possible (the quiet in-place path skips
// begin), so the gate must install the newest generation, not whichever
// goroutine reaches gate.mu last.
func TestConcurrentSessionsKeepNewestGeneration(t *testing.T) {
	const workers = 64
	handler := &Handler{gates: map[string]*editGate{}}
	start := make(chan struct{})
	sessions := make(chan *deliverySession, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			sessions <- handler.newSession("inline:concurrent")
		}()
	}
	close(start)
	wg.Wait()
	close(sessions)

	var newest, oldest *deliverySession
	for session := range sessions {
		if newest == nil || session.generation > newest.generation {
			newest = session
		}
		if oldest == nil || session.generation < oldest.generation {
			oldest = session
		}
	}
	if newest == nil {
		t.Fatal("no sessions")
	}
	handler.mu.Lock()
	gate := handler.gates["inline:concurrent"]
	handler.mu.Unlock()
	gate.mu.Lock()
	got := gate.generation
	gate.mu.Unlock()
	if got != newest.generation {
		t.Fatalf("gate generation = %d, newest = %d", got, newest.generation)
	}
	if err := newest.final(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("newest final: %v", err)
	}
	if err := oldest.progress(context.Background(), func(context.Context) error {
		t.Fatal("old progress wrote after newest final")
		return nil
	}); !isSessionClosed(err) {
		t.Fatalf("old progress error = %v, want session closed", err)
	}
}

// A late progress edit from the previous delivery must not overwrite a final
// rich message. This is the handler-level regression for the 12/35/90 flash
// users saw after the result had already arrived.
func TestHandlerFinalRejectsOldProgressAfterFinalEdit(t *testing.T) {
	handler, fake := newTestHandler(t)
	old := handler.newSession("inline:race")
	current := handler.newSession("inline:race")
	finalHTML := `<p>FINAL RESULT</p>`
	if err := current.final(context.Background(), func(ctx context.Context) error {
		return handler.editInlineRich(ctx, "inline:race", finalHTML)
	}); err != nil {
		t.Fatalf("final edit: %v", err)
	}
	before := len(fake.find("editMessageText"))
	if err := old.progress(context.Background(), func(ctx context.Context) error {
		return handler.editInlineRich(ctx, "inline:race", `<p>[########] 90%</p>`)
	}); !isSessionClosed(err) {
		t.Fatalf("old progress error = %v, want session closed", err)
	}
	after := len(fake.find("editMessageText"))
	if after != before {
		t.Fatalf("old progress sent %d extra edits", after-before)
	}
	final := fake.last("editMessageText")
	if got := richHTML(final); got != finalHTML {
		t.Fatalf("last edit = %q, want final", got)
	}
}

// The first final edit can consume its attempt budget while Telegram fetches
// the card. The fallback must drop the card but preserve the folded album.
func TestFinalTimeoutFallsBackToCardlessAlbumInline(t *testing.T) {
	var mu sync.Mutex
	failFirst := true
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method == "editMessageText" && !payloadIsProgress(payload) {
			mu.Lock()
			first := failFirst
			if first {
				failFirst = false
			}
			mu.Unlock()
			if first {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 20 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	chosen := func(id string) map[string]any {
		return map[string]any{"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": id,
			"query": "https://x.com/alice/status/123456",
		}}
	}
	if err := handler.Handle(ctx, chosen("im-recover")); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	calls := finalTextEdits(rt)
	if len(calls) < 2 || !strings.Contains(richHTML(calls[0].payload), "/api/card/123456?telegram=album") {
		t.Fatalf("want first attempt with Telegram album card followed by fallback, got %#v", calls)
	}
	last := rt.last("editMessageText")
	assertEmptyKeyboard(t, last)
	cardless := richHTML(last)
	if strings.Contains(cardless, "/api/card/") || !strings.Contains(cardless, "<tg-slideshow>") {
		t.Fatalf("timeout did not fall back to cardless rich with album: %s", cardless)
	}
	lastMedia := -1
	for _, name := range []string{"one.jpg", "two.jpg", "three.jpg"} {
		at := strings.Index(cardless, name)
		if at < 0 || at <= lastMedia {
			t.Fatalf("cardless album lost source order at %s: %s", name, cardless)
		}
		lastMedia = at
	}
	if media := rt.find("editMessageMedia"); len(media) != 0 {
		t.Fatalf("photo-card recovery preempted cardless album: %d calls", len(media))
	}

	// A second inline result for the same tweet uses the warm cache and must
	// send the rich variant normally; the first delivery's timeout must not
	// poison later deliveries.
	if err := handler.Handle(ctx, chosen("im-recover-2")); err != nil {
		t.Fatalf("cached delivery: %v", err)
	}
	if last := rt.last("editMessageText"); last["inline_message_id"] != "im-recover-2" || !strings.Contains(richHTML(last), "/api/card/123456?telegram=album") {
		t.Fatalf("cached edit = %#v, want normal album-card rich result", last)
	}

	// A legacy keyboard is allowed one bounded, silent recovery of the old
	// message. It must not replay progress and a second click must be a no-op.
	before := len(rt.find("editMessageText"))
	legacy := map[string]any{"callback_query": map[string]any{
		"id": "callback-recover", "data": "parse:status:123456",
		"inline_message_id": "im-recover",
	}}
	if err := handler.Handle(ctx, legacy); err != nil {
		t.Fatalf("legacy callback: %v", err)
	}
	after := len(rt.find("editMessageText"))
	if after != before+1 {
		t.Fatalf("legacy callback sent %d edits, want 1", after-before)
	}
	if last := rt.find("editMessageText")[after-1].payload; payloadIsProgress(last) || !strings.Contains(richHTML(last), "已恢复") {
		t.Fatalf("legacy recovery = %#v", last)
	}
	before = after
	if err := handler.Handle(ctx, legacy); err != nil {
		t.Fatalf("duplicate legacy callback: %v", err)
	}
	if after := len(rt.find("editMessageText")); after != before {
		t.Fatalf("duplicate legacy callback sent %d extra edits", after-before)
	}
	// A chosen result for the same message after the silent recovery must be
	// deduplicated; the explicit recovery already owns the final content.
	if err := handler.Handle(ctx, chosen("im-recover")); err != nil {
		t.Fatalf("chosen after recovery: %v", err)
	}
	if after := len(rt.find("editMessageText")); after != before {
		t.Fatalf("chosen after recovery sent %d extra edits", after-before)
	}
}

// Multi-GIF posts keep their fold slideshow on timeout: skipping the card must
// go cardless rich with media instead of a no-fold single card that loses them.
func TestFinalTimeoutMultiGIFFallsBackToCardlessSlideshow(t *testing.T) {
	var mu sync.Mutex
	failFirst := true
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method != "editMessageText" || payloadIsProgress(payload) {
			return nil, nil
		}
		html := richHTML(payload)
		mu.Lock()
		first := failFirst
		if first {
			failFirst = false
		}
		mu.Unlock()
		if first {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		if strings.Contains(html, "/api/card/") {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)),
				Request:    req,
			}, nil
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, multiGIFStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 20 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := handler.Handle(ctx, map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-gif-timeout",
			"query": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if cards := rt.find("editMessageMedia"); len(cards) != 0 {
		t.Fatalf("multi-GIF timeout used no-fold card recovery: %#v", cards)
	}
	calls := finalTextEdits(rt)
	if len(calls) < 2 || !strings.Contains(richHTML(calls[0].payload), "/api/card/123456?telegram=album") {
		t.Fatalf("want first attempt with Telegram album card followed by fallback, got %#v", calls)
	}
	last := rt.last("editMessageText")
	assertEmptyKeyboard(t, last)
	cardless := richHTML(last)
	if strings.Contains(cardless, "/api/card/") || strings.Count(cardless, "<tg-slideshow>") != 1 ||
		strings.Count(cardless, "<video src=") != 4 {
		t.Fatalf("multi-GIF timeout did not fall back to a cardless slideshow: %s", cardless)
	}
	remaining := cardless
	for index := range 4 {
		want := fmt.Sprintf("g%d.mp4", index)
		_, after, ok := strings.Cut(remaining, want)
		if !ok {
			t.Fatalf("GIF %d missing or out of order in fallback: %s", index, cardless)
		}
		remaining = after
	}
}

// Standalone posts over the media cap hide every media item from the card even
// when photos<=1 and gifs<=1 (for example four videos). A timeout must still
// skip the no-fold single card and keep the folded videos in cardless rich.
func TestFinalTimeoutStandaloneVideosFallBackToCardlessRich(t *testing.T) {
	var mu sync.Mutex
	failFirst := true
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method == "editMessageText" && !payloadIsProgress(payload) {
			mu.Lock()
			first := failFirst
			if first {
				failFirst = false
			}
			mu.Unlock()
			if first {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, multiVideoStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 20 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := handler.Handle(ctx, map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-video-timeout",
			"query": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if cards := rt.find("editMessageMedia"); len(cards) != 0 {
		t.Fatalf("standalone video timeout used no-fold card recovery: %#v", cards)
	}
	calls := finalTextEdits(rt)
	if len(calls) < 2 || !strings.Contains(richHTML(calls[0].payload), "/api/card/123456?telegram=album") {
		t.Fatalf("want first attempt with Telegram album card followed by fallback, got %#v", calls)
	}
	last := rt.last("editMessageText")
	assertEmptyKeyboard(t, last)
	cardless := richHTML(last)
	if strings.Contains(cardless, "/api/card/") || strings.Count(cardless, "<video src=") != 4 {
		t.Fatalf("standalone video timeout did not keep folded videos: %s", cardless)
	}
	remaining := cardless
	for index := range 4 {
		want := fmt.Sprintf("v%d.mp4", index)
		_, after, ok := strings.Cut(remaining, want)
		if !ok {
			t.Fatalf("video %d missing or out of order in fallback: %s", index, cardless)
		}
		remaining = after
	}
}

// Single/no-photo messages keep the original timeout recovery path: their
// card can be the whole message without hiding a folded multi-photo album.
func TestFinalTimeoutRecoversWithCardInline(t *testing.T) {
	var mu sync.Mutex
	failFirst := true
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method == "editMessageText" && !payloadIsProgress(payload) {
			mu.Lock()
			first := failFirst
			if first {
				failFirst = false
			}
			mu.Unlock()
			if first {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, singlePhotoStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 20 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	chosen := func(id string) map[string]any {
		return map[string]any{"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": id,
			"query": "https://x.com/alice/status/123456",
		}}
	}
	if err := handler.Handle(ctx, chosen("im-recover")); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if calls := finalTextEdits(rt); len(calls) != 1 || !strings.Contains(richHTML(calls[0].payload), "/api/card/123456?telegram=album") {
		t.Fatalf("want one album-card rich attempt before card recovery, got %#v", calls)
	}
	media := rt.find("editMessageMedia")
	if len(media) != 1 {
		t.Fatalf("card recovery calls = %d, want 1", len(media))
	}
	card, _ := media[0].payload["media"].(map[string]any)
	cardURL, _ := card["media"].(string)
	if !strings.Contains(cardURL, "/api/card/123456?telegram=album&noFold=1") {
		t.Fatalf("recovery card URL = %q, want no-fold Telegram card", cardURL)
	}
	assertEmptyKeyboard(t, media[0].payload)
	rt.mu.Lock()
	lastMethod := rt.calls[len(rt.calls)-1].method
	rt.mu.Unlock()
	if lastMethod != "editMessageMedia" {
		t.Fatalf("card recovery was followed by %s", lastMethod)
	}
	if err := handler.Handle(ctx, chosen("im-recover-2")); err != nil {
		t.Fatalf("cached delivery: %v", err)
	}
	if last := rt.last("editMessageText"); last["inline_message_id"] != "im-recover-2" || !strings.Contains(richHTML(last), "/api/card/123456?telegram=album") {
		t.Fatalf("cached edit = %#v, want normal album-card rich result", last)
	}
	before := len(rt.find("editMessageText"))
	legacy := map[string]any{"callback_query": map[string]any{
		"id": "callback-recover", "data": "parse:status:123456",
		"inline_message_id": "im-recover",
	}}
	if err := handler.Handle(ctx, legacy); err != nil {
		t.Fatalf("legacy callback: %v", err)
	}
	after := len(rt.find("editMessageText"))
	if after != before+1 {
		t.Fatalf("legacy callback sent %d edits, want 1", after-before)
	}
	if last := rt.find("editMessageText")[after-1].payload; payloadIsProgress(last) || !strings.Contains(richHTML(last), "已恢复") {
		t.Fatalf("legacy recovery = %#v", last)
	}
	before = after
	if err := handler.Handle(ctx, legacy); err != nil {
		t.Fatalf("duplicate legacy callback: %v", err)
	}
	if after := len(rt.find("editMessageText")); after != before {
		t.Fatalf("duplicate legacy callback sent %d extra edits", after-before)
	}
	if err := handler.Handle(ctx, chosen("im-recover")); err != nil {
		t.Fatalf("chosen after recovery: %v", err)
	}
	if after := len(rt.find("editMessageText")); after != before {
		t.Fatalf("chosen after recovery sent %d extra edits", after-before)
	}
}

func TestFinalTimeoutRecoversWithCardPrivate(t *testing.T) {
	var mu sync.Mutex
	failFirst := true
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method == "editMessageText" && !payloadIsProgress(payload) {
			mu.Lock()
			first := failFirst
			if first {
				failFirst = false
			}
			mu.Unlock()
			if first {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, singlePhotoStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 20 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	message := func(id string) map[string]any {
		return map[string]any{"message": map[string]any{
			"message_id": json.Number(id), "chat": map[string]any{"id": json.Number("42")},
			"from": map[string]any{"is_bot": false}, "text": "https://x.com/alice/status/123456",
		}}
	}
	if err := handler.Handle(ctx, message("9")); err != nil {
		t.Fatalf("first private delivery: %v", err)
	}
	media := rt.find("editMessageMedia")
	if len(media) != 1 {
		t.Fatalf("card recovery calls = %d, want 1", len(media))
	}
	card, _ := media[0].payload["media"].(map[string]any)
	cardURL, _ := card["media"].(string)
	if !strings.Contains(cardURL, "/api/card/123456?telegram=album&noFold=1") {
		t.Fatalf("private recovery card URL = %q", cardURL)
	}
	if media[0].payload["chat_id"] != "42" || media[0].payload["message_id"] != "77" {
		t.Fatalf("card recovery target = %#v", media[0].payload)
	}
	if hasProgressPayload(rt) {
		t.Fatal("progress edit was sent after private final recovery")
	}
	if err := handler.Handle(ctx, message("10")); err != nil {
		t.Fatalf("cached private delivery: %v", err)
	}
	edits := rt.find("editMessageText")
	if len(edits) != 2 {
		t.Fatalf("private edits = %d, want 2", len(edits))
	}
	if last := edits[len(edits)-1].payload; payloadIsProgress(last) || richHTML(last) == "" {
		t.Fatalf("last private edit = %#v, want rich result", last)
	}
}

func TestPhotosOnlySafeRetryKeepsAllThreadOriginals(t *testing.T) {
	photo := func(name string) model.Media {
		return model.Media{Type: "photo", URL: "https://pbs.twimg.com/media/" + name + ".jpg"}
	}
	main := &model.Tweet{ID: "101", Text: "main", Media: []model.Media{photo("main-a"), photo("main-b")}}
	parent := &model.Tweet{ID: "102", Text: "parent", Media: []model.Media{
		photo("parent-a"), {Type: "video", URL: "https://video.twimg.com/v.mp4", Thumb: "https://pbs.twimg.com/thumb.jpg"}, photo("parent-b"),
	}}
	quote := &model.Tweet{ID: "103", Text: "quote", Media: []model.Media{
		{Type: "video", URL: "https://video.twimg.com/q.mp4", Thumb: "https://pbs.twimg.com/qthumb.jpg"},
		photo("quote-a"), photo("quote-b"),
	}, LinkCard: &model.LinkCard{
		URL: "https://example.com/a?post=103&ref=x", Title: "Example", Description: "Example summary",
		Image: "https://pbs.twimg.com/card_img/103.jpg", Kind: "summary_large_image",
	}}
	main.Parent = parent
	main.Quote = quote
	options := rich.Options{IncludeMedia: true, VideoBase: "https://x.test"}
	if html := rich.BuildWith(main, options); !strings.Contains(html, `/api/card/103?panel=link&amp;root=101`) {
		t.Fatalf("initial fold is missing the ordinary link panel: %s", html)
	}
	options.AllowMedia = photosOnly(main)
	options.Safe = true
	html := rich.BuildWith(main, options)
	if strings.Contains(html, "<tg-slideshow>") || strings.Contains(html, "<video") ||
		strings.Contains(html, "panel=link") || strings.Contains(html, "card_img") {
		t.Fatalf("safe photos-only retry kept a disallowed tag or URL: %s", html)
	}
	if !strings.Contains(html, `<a href="https://example.com/a?post=103&amp;ref=x">Example</a>`) ||
		!strings.Contains(html, "Example summary") {
		t.Fatalf("safe photos-only retry lost the original destination or summary: %s", html)
	}
	for _, name := range []string{"main-a", "main-b", "parent-a", "parent-b", "quote-a", "quote-b"} {
		if strings.Count(html, name) != 1 {
			t.Fatalf("safe photos-only retry lost %s (%d copies): %s", name, strings.Count(html, name), html)
		}
	}
}

func TestPhotosOnlyKeepsAllPhotosAcrossParentAndQuote(t *testing.T) {
	const photo, video = "photo", "video"
	main := &model.Tweet{ID: "m", Media: []model.Media{{Type: photo}, {Type: photo}}}
	parent := &model.Tweet{ID: "p", Media: []model.Media{{Type: photo}, {Type: video}, {Type: photo}}}
	quote := &model.Tweet{ID: "q", Media: []model.Media{{Type: video}, {Type: photo}, {Type: photo}, {Type: "gif"}}}
	main.Parent = parent
	main.Quote = quote
	allow := photosOnly(main)
	for _, tc := range []struct {
		id    string
		index int
		want  bool
	}{
		{"m", 0, true}, {"m", 1, true}, {"m", 2, false},
		{"p", 0, true}, {"p", 1, false}, {"p", 2, true}, {"p", 3, false},
		{"q", 0, false}, {"q", 1, true}, {"q", 2, true}, {"q", 3, false}, {"q", 4, false},
		{"unknown", 0, false},
	} {
		if got := allow(tc.id, tc.index); got != tc.want {
			t.Fatalf("photosOnly(%q,%d) = %v, want %v", tc.id, tc.index, got, tc.want)
		}
	}
}

func finalTextEdits(rt *roundTripFake) []telegramCall {
	edits := rt.find("editMessageText")
	finals := edits[:0]
	for _, edit := range edits {
		if !payloadIsProgress(edit.payload) {
			finals = append(finals, edit)
		}
	}
	return finals
}

func hasProgressPayload(rt *roundTripFake) bool {
	for _, call := range rt.find("editMessageText") {
		if payloadIsProgress(call.payload) {
			return true
		}
	}
	return false
}

func TestFinalTimeoutFallsBackToCardlessAlbumPrivate(t *testing.T) {
	var mu sync.Mutex
	failFirst := true
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method == "editMessageText" && !payloadIsProgress(payload) {
			mu.Lock()
			first := failFirst
			if first {
				failFirst = false
			}
			mu.Unlock()
			if first {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 20 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	message := func(id string) map[string]any {
		return map[string]any{"message": map[string]any{
			"message_id": json.Number(id),
			"chat":       map[string]any{"id": json.Number("42")},
			"from":       map[string]any{"is_bot": false},
			"text":       "https://x.com/alice/status/123456",
		}}
	}
	if err := handler.Handle(ctx, message("9")); err != nil {
		t.Fatalf("first private delivery: %v", err)
	}
	if media := rt.find("editMessageMedia"); len(media) != 0 {
		t.Fatalf("photo-card recovery preempted private album: %d calls", len(media))
	}
	if hasProgressPayload(rt) {
		t.Fatal("progress edit was sent after private final fallback")
	}
	firstEdits := rt.find("editMessageText")
	if len(firstEdits) != 2 {
		t.Fatalf("first private edits = %d, want timed-out card variant then cardless album", len(firstEdits))
	}
	firstCardless := richHTML(firstEdits[1].payload)
	if strings.Contains(firstCardless, "/api/card/") || !strings.Contains(firstCardless, "<tg-slideshow>") {
		t.Fatalf("private timeout did not fall back to cardless album rich: %s", firstCardless)
	}
	if err := handler.Handle(ctx, message("10")); err != nil {
		t.Fatalf("cached private delivery: %v", err)
	}
	edits := rt.find("editMessageText")
	if len(edits) != 3 {
		t.Fatalf("private edits = %d, want 3", len(edits))
	}
	if last := edits[len(edits)-1].payload; payloadIsProgress(last) || !strings.Contains(richHTML(last), "/api/card/123456?telegram=album") {
		t.Fatalf("last private edit = %#v, want album-card rich result", last)
	}
}

// A timed-out rich attempt must not poison the next variant: the cardless
// album HTML gets a fresh context from the remaining final budget.
func TestFinalTimeoutUsesFreshBudgetForNextVariant(t *testing.T) {
	var mu sync.Mutex
	firstEdit := true
	firstCard := true
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		mu.Lock()
		block := false
		switch {
		case method == "editMessageText" && !payloadIsProgress(payload):
			block = firstEdit
			firstEdit = false
		case method == "editMessageMedia":
			block = firstCard
			firstCard = false
		}
		mu.Unlock()
		if block {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 20 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := handler.Handle(ctx, map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-fresh",
			"query": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if attempts := finalTextEdits(rt); len(attempts) < 2 {
		t.Fatalf("want timed-out rich attempt followed by fallback, got %#v", attempts)
	}
	last := rt.last("editMessageText")
	if payloadIsProgress(last) || richHTML(last) == "" || strings.Contains(richHTML(last), "❌") {
		t.Fatalf("last edit = %#v, want a usable rich result", last)
	}
	if strings.Contains(richHTML(last), "/api/card/") || !strings.Contains(richHTML(last), "<tg-slideshow>") {
		t.Fatalf("second variant did not preserve cardless album media: %s", richHTML(last))
	}
	if cards := rt.find("editMessageMedia"); len(cards) != 0 {
		t.Fatalf("photo-card recovery preempted cardless album: %d calls", len(cards))
	}
	match := traceRef.FindStringSubmatch(richHTML(last))
	if len(match) != 2 {
		t.Fatalf("final rich result has no trace: %s", richHTML(last))
	}
	events, ok := handler.cfg.Traces.Snapshot(match[1])
	if !ok {
		t.Fatalf("trace %s missing", match[1])
	}
	terminalFallback := false
	for _, event := range events {
		terminalFallback = terminalFallback || event.Stage == "delivery" && strings.Contains(event.Detail, "fallback_reason=card_timeout")
	}
	if !terminalFallback {
		t.Fatalf("terminal summary missing card timeout fallback reason: %#v", events)
	}
}

// A 429 retries the same HTML once with a fresh attempt context; it must not
// fall through to a failure message when Telegram immediately grants the retry.
func TestRateLimitRetryUsesFreshAttempt(t *testing.T) {
	var mu sync.Mutex
	var limitedCtx context.Context
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method != "editMessageText" || payloadIsProgress(payload) {
			return nil, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if limitedCtx != nil {
			if limitedCtx.Err() == nil || req.Context().Err() != nil {
				t.Errorf("want canceled first attempt and live retry: first=%v retry=%v", limitedCtx.Err(), req.Context().Err())
			}
			return nil, nil
		}
		limitedCtx = req.Context()
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"content-type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 0"}`)),
			Request:    req,
		}, nil
	}
	handler := newTestHandlerWithClient(t, mediaStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	handler.cfg.SendAttemptTimeout = 100 * time.Millisecond
	handler.cfg.FailureReserve = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := handler.Handle(ctx, map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-rate",
			"query": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	attempts := finalTextEdits(rt)
	if len(attempts) != 2 {
		t.Fatalf("want one rate-limited rich attempt and its retry, got %#v", attempts)
	}
	first, retry := richHTML(attempts[0].payload), richHTML(attempts[1].payload)
	if !strings.Contains(first, "/api/card/123456?telegram=album") || retry != first {
		t.Fatalf("429 must retry the same rich variant: first=%q retry=%q", first, retry)
	}
	assertEmptyKeyboard(t, attempts[1].payload)
}

// The final write lock waits for a progress HTTP call that is already in
// flight, then rejects the old generation's next progress write.
func TestSessionFinalWaitsForInflightProgress(t *testing.T) {
	handler := &Handler{gates: map[string]*editGate{}}
	first := handler.newSession("inline:1")
	entered := make(chan struct{})
	release := make(chan struct{})
	var orderMu sync.Mutex
	var order []string
	progressDone := make(chan error, 1)
	go func() {
		progressDone <- first.progress(context.Background(), func(context.Context) error {
			orderMu.Lock()
			order = append(order, "progress-start")
			orderMu.Unlock()
			close(entered)
			<-release
			orderMu.Lock()
			order = append(order, "progress-end")
			orderMu.Unlock()
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("progress did not enter")
	}

	second := handler.newSession("inline:1")
	finalCalled := make(chan struct{})
	finalDone := make(chan error, 1)
	go func() {
		finalDone <- second.final(context.Background(), func(context.Context) error {
			orderMu.Lock()
			order = append(order, "final")
			orderMu.Unlock()
			close(finalCalled)
			return nil
		})
	}()
	select {
	case <-finalCalled:
		t.Fatal("final overtook in-flight progress")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-progressDone; err != nil {
		t.Fatalf("progress: %v", err)
	}
	if err := <-finalDone; err != nil {
		t.Fatalf("final: %v", err)
	}
	orderMu.Lock()
	got := strings.Join(order, ",")
	orderMu.Unlock()
	if got != "progress-start,progress-end,final" {
		t.Fatalf("write order = %s", got)
	}
	if err := first.progress(context.Background(), func(context.Context) error {
		t.Fatal("old progress wrote after final")
		return nil
	}); !isSessionClosed(err) {
		t.Fatalf("post-final progress error = %v, want session closed", err)
	}
}

func TestWebhookSecretIsSHA256(t *testing.T) {
	handler := New(Config{Token: "abc"}, service.New(service.Config{}))
	if len(handler.Secret()) != 64 {
		t.Fatalf("secret = %q", handler.Secret())
	}
}

const rp6hsmmmeStatus = `{"status":{
	"id":"123456","url":"https://x.com/alice/status/123456","text":"JEPA 正文","lang":"zh",
	"created_at":"Tue, 15 Dec 2026 01:51:16 GMT","likes":900,"replies":171,"retweets":27,"views":280300,
	"author":{"name":"凯尔希是猫猫","screen_name":"2196F3","avatar_url":""},
	"media":{"all":[
		{"type":"photo","url":"https://pbs.twimg.com/media/HZi2Iu3aAAAxfWh.jpg?name=orig","width":724,"height":1376},
		{"type":"photo","url":"https://pbs.twimg.com/media/HZi2I6Ma8AAfOaj.jpg?name=orig","width":720,"height":1372},
		{"type":"photo","url":"https://pbs.twimg.com/media/HZi2JFtbsAAjVm7.jpg?name=orig","width":1324,"height":2294}
	]},
	"quote":{"id":"2132651801791082654","url":"https://x.com/LJL06019/status/2132651801791082654",
		"text":"补一句今天早上这条。","author":{"name":"JL","screen_name":"LJL06019","avatar_url":""}}
}}`

func TestChosenMultiPhotoRichUsesAlbumCardAndKeepsFoldOrder(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, rp6hsmmmeStatus)
	query := "https://x.com/alice/status/123456"
	err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-gallery", "query": query,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("chosen delivery sent no editMessageText")
	}
	last := edits[len(edits)-1].payload
	if payloadIsProgress(last) {
		t.Fatalf("last edit is still progress: %#v", last)
	}
	html := richHTML(last)
	const cardPrefix = `<figure><img src="`
	if !strings.HasPrefix(html, cardPrefix) {
		t.Fatalf("rich card image missing: %s", html)
	}
	rest := html[len(cardPrefix):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		t.Fatalf("rich card image malformed: %s", html)
	}
	cardURL := rest[:end]
	if !strings.Contains(cardURL, "/api/card/123456?") || !strings.Contains(cardURL, "telegram=album") {
		t.Fatalf("rich card URL = %q, want dedicated Telegram album key", cardURL)
	}
	detailsAt := strings.Index(html, "<details>")
	if detailsAt < 0 {
		t.Fatalf("missing fold: %s", html)
	}
	outside, fold := html[:detailsAt], html[detailsAt:]
	if strings.Count(outside, `<img `) != 1 {
		t.Fatalf("only the export card image may sit outside the fold: %s", outside)
	}
	if strings.Count(fold, "<tg-slideshow>") != 1 || strings.Contains(html, "page=") {
		t.Fatalf("fold album shape wrong: %s", fold)
	}
	previous := -1
	for _, name := range []string{"HZi2Iu3aAAAxfWh", "HZi2I6Ma8AAfOaj", "HZi2JFtbsAAjVm7"} {
		if strings.Count(html, name) != 1 {
			t.Fatalf("main photo %s appears %d times in rich message", name, strings.Count(html, name))
		}
		if strings.Contains(outside, name) {
			t.Fatalf("main photo %s leaked outside the fold", name)
		}
		at := strings.Index(fold, name)
		if at <= previous {
			t.Fatalf("main photo %s is out of source order", name)
		}
		previous = at
	}
}

func TestMultiPhotoRichFallbackRowsKeepTelegramCardPolicy(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, rp6hsmmmeStatus)
	fake.reject = func(method string, payload map[string]any) bool {
		if method != "editMessageText" || payloadIsProgress(payload) {
			return false
		}
		// Reject every rich card until the cover variant: exercise media,
		// no-media and cover downgrade paths in one run.
		return !strings.Contains(richHTML(payload), "cover=1")
	}
	err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-fallback", "query": "https://x.com/alice/status/123456",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var finals []string
	sawAlbumCard, sawCardlessAlbum := false, false
	for _, call := range fake.find("editMessageText") {
		if payloadIsProgress(call.payload) {
			continue
		}
		html := richHTML(call.payload)
		finals = append(finals, html)
		if strings.Contains(html, "telegram=fallback") {
			t.Fatalf("removed fallback card mode reappeared: %s", html)
		}
		if strings.Contains(html, "/api/card/123456") {
			if !strings.Contains(html, "/api/card/123456?telegram=album") {
				t.Fatalf("card-bearing rich attempt bypassed the Telegram album key: %s", html)
			}
			sawAlbumCard = true
		}
		if !strings.Contains(html, "/api/card/") && strings.Contains(html, "<tg-slideshow>") {
			sawCardlessAlbum = true
		}
	}
	if !sawAlbumCard || !sawCardlessAlbum || len(finals) < 2 {
		t.Fatalf("fallback attempts = %d, albumCard=%v cardlessAlbum=%v", len(finals), sawAlbumCard, sawCardlessAlbum)
	}
	accepted := finals[len(finals)-1]
	if !strings.Contains(accepted, "cover=1") || !strings.Contains(accepted, "telegram=album") ||
		!strings.Contains(accepted, "noFold=1") || strings.Contains(accepted, "/api/img") {
		t.Fatalf("accepted no-media cover must use the no-fold card: %s", accepted)
	}
}

// A rejected 720p direct video URL must not cost a short post its export card:
// the ladder degrades the rendition while keeping the card, and never enters
// the cardless branch when the 480p direct URL is accepted.
func TestVideoDirectFallbackKeepsExportCard(t *testing.T) {
	const (
		highURL = "https://video.twimg.com/tweet_video/clip/vid/avc1/1280x720/clip.mp4"
		lowURL  = "https://video.twimg.com/tweet_video/clip/vid/avc1/854x480/clip.mp4"
	)
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method != "editMessageText" || payloadIsProgress(payload) {
			return nil, nil
		}
		html := richHTML(payload)
		if strings.Contains(html, highURL) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)),
				Request:    req,
			}, nil
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, videoFallbackStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	if err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-video", "query": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	finals := finalTextEdits(rt)
	if len(finals) != 2 {
		t.Fatalf("final edits = %d, want 720p rejection then 480p card success: %#v", len(finals), finals)
	}
	first, second := richHTML(finals[0].payload), richHTML(finals[1].payload)
	if !strings.Contains(first, "/api/card/123456?telegram=album") || !strings.Contains(first, highURL) {
		t.Fatalf("first attempt missing album card or 720p video: %s", first)
	}
	if !strings.Contains(second, "/api/card/123456?telegram=album") || !strings.Contains(second, lowURL) ||
		strings.Contains(second, highURL) {
		t.Fatalf("second attempt missing album card or 480p video: %s", second)
	}
	if !strings.Contains(second, "<video src=") {
		t.Fatalf("final message lost its video block: %s", second)
	}
	for index, call := range finals {
		if !strings.Contains(richHTML(call.payload), "/api/card/123456?telegram=album") {
			t.Fatalf("attempt %d entered the cardless branch: %s", index, richHTML(call.payload))
		}
	}
	if media := rt.find("editMessageMedia"); len(media) != 0 {
		t.Fatalf("photo-card recovery preempted rich media: %d calls", len(media))
	}
	match := traceRef.FindStringSubmatch(second)
	if match == nil {
		t.Fatalf("accepted HTML lost trace id: %s", second)
	}
	events, ok := handler.cfg.Traces.Snapshot(match[1])
	if !ok {
		t.Fatal("missing video delivery trace")
	}
	var sawRejected bool
	for _, event := range events {
		if strings.Contains(event.Detail, "variant 0 rejected") {
			sawRejected = strings.Contains(event.Detail, "video_blocks=") && strings.Contains(event.Detail, "video_max_height=") && strings.Contains(event.Detail, "error_class=http_url_content")
		}
		if strings.Contains(event.Detail, "failed to get HTTP URL") || strings.Contains(event.Detail, "video.twimg.com") {
			t.Fatalf("rich trace leaked raw error or media URL: %s", event.Detail)
		}
	}
	if !sawRejected {
		t.Fatalf("video rejection diagnostics missing: %#v", events)
	}
}

// Photo-only posts render identical HTML for every video option, so the new
// card-bearing video downgrades must be skipped as duplicates: one card
// attempt, then the existing cardless album.
func TestVideo360FallbackKeepsPlayableRichMedia(t *testing.T) {
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method != "editMessageText" || payloadIsProgress(payload) {
			return nil, nil
		}
		html := richHTML(payload)
		if strings.Contains(html, "1280x720") || strings.Contains(html, "854x480") {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)),
				Request:    req,
			}, nil
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, videoFallbackStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	if err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-video-360", "query": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	finals := finalTextEdits(rt)
	if len(finals) != 4 {
		t.Fatalf("final edits = %d, want 720p, 480p direct/proxy, then 360p: %#v", len(finals), finals)
	}
	accepted := richHTML(finals[len(finals)-1].payload)
	if !strings.Contains(accepted, "640x360") || !strings.Contains(accepted, "<video src=") || strings.Contains(accepted, "/api/img") {
		t.Fatalf("360p playable variant was not accepted before cover: %s", accepted)
	}
}

func TestVideoCoverFallbackRecordsSafeDiagnostic(t *testing.T) {
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method != "editMessageText" || payloadIsProgress(payload) || !strings.Contains(richHTML(payload), "<video src=") {
			return nil, nil
		}
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"content-type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)),
			Request:    req,
		}, nil
	}
	handler := newTestHandlerWithClient(t, videoFallbackStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	if err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456", "inline_message_id": "im-video-cover", "query": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	finals := finalTextEdits(rt)
	accepted := richHTML(finals[len(finals)-1].payload)
	match := traceRef.FindStringSubmatch(accepted)
	if match == nil || strings.Contains(accepted, "<video src=") {
		t.Fatalf("cover fallback final HTML = %s", accepted)
	}
	events, ok := handler.cfg.Traces.Snapshot(match[1])
	if !ok {
		t.Fatal("missing cover fallback trace")
	}
	found := false
	terminalFallback := false
	for _, event := range events {
		if strings.Contains(event.Detail, "cover_fallback reason=playable_media_rejected") && strings.Contains(event.Detail, "error_class=http_url_content") {
			found = true
		}
		terminalFallback = terminalFallback || event.Stage == "delivery" && strings.Contains(event.Detail, "terminal outcome=accepted") && strings.Contains(event.Detail, "fallback_reason=playable_media_rejected")
		if strings.Contains(event.Detail, "failed to get HTTP URL") || strings.Contains(event.Detail, "video.twimg.com") {
			t.Fatalf("trace leaked raw video failure: %s", event.Detail)
		}
	}
	if !found {
		t.Fatalf("cover fallback diagnostic missing: %#v", events)
	}
	if !terminalFallback {
		t.Fatalf("delivery terminal missing bounded fallback reason: %#v", events)
	}
}

func TestPhotoOnlyFallbackSkipsVideoVariants(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		media  string
	}{
		{name: "single photo", status: singlePhotoStatus, media: "one.jpg"},
		{name: "album", status: mediaStatus, media: "<tg-slideshow>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &roundTripFake{}
			rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
				if method != "editMessageText" || payloadIsProgress(payload) {
					return nil, nil
				}
				if strings.Contains(richHTML(payload), "/api/card/") {
					return &http.Response{
						StatusCode: http.StatusBadRequest,
						Header:     http.Header{"content-type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)),
						Request:    req,
					}, nil
				}
				return nil, nil
			}
			handler := newTestHandlerWithClient(t, tc.status, &http.Client{Transport: rt, Timeout: 5 * time.Second})
			if err := handler.Handle(context.Background(), map[string]any{
				"chosen_inline_result": map[string]any{
					"result_id": "xpost-s123456", "inline_message_id": "im-photo-fallback", "query": "https://x.com/alice/status/123456",
				},
			}); err != nil {
				t.Fatalf("delivery: %v", err)
			}
			finals := finalTextEdits(rt)
			if len(finals) != 2 {
				t.Fatalf("final edits = %d, want one card attempt then cardless album: %#v", len(finals), finals)
			}
			first, second := richHTML(finals[0].payload), richHTML(finals[1].payload)
			if !strings.Contains(first, "/api/card/123456?telegram=album") {
				t.Fatalf("first attempt lost the album card: %s", first)
			}
			if strings.Contains(second, "/api/card/") || !strings.Contains(second, tc.media) {
				t.Fatalf("second attempt is not the cardless album: %s", second)
			}
		})
	}
}

// The direct-send fallback must keep the export card when only a video
// rendition is rejected, mirroring the edit ladder.
func TestDirectSendFallbackKeepsExportCardOnVideoRejection(t *testing.T) {
	rt := &roundTripFake{}
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method != "sendRichMessage" {
			return nil, nil
		}
		// Direct-send proxies videos through /api/video, so match the encoded
		// rendition path rather than the raw CDN URL.
		if payloadIsProgress(payload) || strings.Contains(richHTML(payload), "1280x720") {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)),
				Request:    req,
			}, nil
		}
		return nil, nil
	}
	handler := newTestHandlerWithClient(t, videoFallbackStatus, &http.Client{Transport: rt, Timeout: 5 * time.Second})
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("9"), "chat": map[string]any{"id": json.Number("42")},
			"from": map[string]any{"is_bot": false}, "text": "https://x.com/alice/status/123456",
		},
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	sends := rt.find("sendRichMessage")
	// Progress placeholder rejected, card + 720p proxy rejected, card + 480p accepted.
	if len(sends) != 3 {
		t.Fatalf("sendRichMessage calls = %d, want placeholder then 720p and 480p card tiers", len(sends))
	}
	accepted := richHTML(sends[2].payload)
	if !strings.Contains(accepted, "/api/card/123456?telegram=album") || !strings.Contains(accepted, "854x480") ||
		strings.Contains(accepted, "1280x720") {
		t.Fatalf("direct-send fallback dropped the card or kept 720p: %s", accepted)
	}
}

func TestExplicitPhotoCardKeepsDefaultKey(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, rp6hsmmmeStatus)
	err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s123456-p", "inline_message_id": "im-photo", "query": "https://x.com/alice/status/123456 -p",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	media := fake.find("editMessageMedia")
	if len(media) != 1 {
		t.Fatalf("explicit -p editMessageMedia calls = %d, want 1", len(media))
	}
	card, _ := media[0].payload["media"].(map[string]any)
	cardURL, _ := card["media"].(string)
	if !strings.HasPrefix(cardURL, "https://xpost.test/api/card/123456") || strings.Contains(cardURL, "telegram=") {
		t.Fatalf("explicit -p card URL = %q, want default independent card", cardURL)
	}
}

func TestDirectSendFallbackUsesTelegramAlbumCard(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, rp6hsmmmeStatus)
	var mu sync.Mutex
	firstSend := true
	fake.reject = func(method string, payload map[string]any) bool {
		if method != "sendRichMessage" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		if firstSend {
			firstSend = false
			return true
		}
		return false
	}
	err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("9"), "chat": map[string]any{"id": json.Number("42")},
			"from": map[string]any{"is_bot": false}, "text": "https://x.com/alice/status/123456",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sends := fake.find("sendRichMessage")
	if len(sends) < 2 {
		t.Fatalf("direct fallback sendRichMessage calls = %d, want placeholder failure then rich fallback", len(sends))
	}
	html := richHTML(sends[len(sends)-1].payload)
	if !strings.Contains(html, "/api/card/123456?telegram=album") || !strings.Contains(html, "<tg-slideshow>") {
		t.Fatalf("direct-send fallback bypassed Telegram album card or fold: %s", html)
	}
	for _, name := range []string{"HZi2Iu3aAAAxfWh", "HZi2I6Ma8AAfOaj", "HZi2JFtbsAAjVm7"} {
		if !strings.Contains(html, name) {
			t.Fatalf("direct-send fallback lost main photo %s", name)
		}
	}
}

func TestDirectSendFallbackUsesNoMediaRich(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, mediaStatus)
	var mu sync.Mutex
	firstSend := true
	fake.reject = func(method string, payload map[string]any) bool {
		if method != "sendRichMessage" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		if firstSend {
			firstSend = false
			return true
		}
		return false
	}
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("9"), "chat": map[string]any{"id": json.Number("42")},
			"from": map[string]any{"is_bot": false}, "text": "https://x.com/alice/status/123456 -n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	sends := fake.find("sendRichMessage")
	if len(sends) < 2 {
		t.Fatalf("direct no-media fallback sends = %d, want placeholder failure then rich fallback", len(sends))
	}
	doc := richHTML(sends[len(sends)-1].payload)
	decoded := html.UnescapeString(doc)
	if !strings.Contains(decoded, "/api/card/123456?noMedia=1&telegram=album") {
		t.Fatalf("direct no-media fallback card URL missing: %s", doc)
	}
	for _, unwanted := range []string{"pbs.twimg.com/media/one.jpg", "/api/img?u=", "/api/video?u=", "<tg-slideshow>"} {
		if strings.Contains(decoded, unwanted) {
			t.Fatalf("direct no-media fallback kept %q: %s", unwanted, doc)
		}
	}
}

const singlePhotoStatus = `{"status":{
	"id":"123456","url":"https://x.com/alice/status/123456","text":"single photo","lang":"en",
	"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":9,"replies":1,"retweets":2,"views":300,
	"author":{"name":"Alice","screen_name":"alice","avatar_url":""},
	"media":{"all":[{"type":"photo","url":"https://pbs.twimg.com/media/one.jpg","width":1200,"height":800}]}
}}`

const mediaStatus = `{"status":{
	"id":"123456","url":"https://x.com/alice/status/123456","text":"gallery post","lang":"en",
	"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":9,"replies":1,"retweets":2,"views":300,
	"author":{"name":"Alice","screen_name":"alice","avatar_url":""},
	"media":{"all":[
		{"type":"photo","url":"https://pbs.twimg.com/media/one.jpg","width":1200,"height":800},
		{"type":"photo","url":"https://pbs.twimg.com/media/two.jpg","width":1200,"height":800},
		{"type":"photo","url":"https://pbs.twimg.com/media/three.jpg","width":1200,"height":800}
	]}
}}`

const multiGIFStatus = `{"status":{
	"id":"123456","url":"https://x.com/alice/status/123456","text":"four gifs","lang":"en",
	"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":9,"replies":1,"retweets":2,"views":300,
	"author":{"name":"Alice","screen_name":"alice","avatar_url":""},
	"media":{"all":[
		{"type":"gif","url":"https://video.twimg.com/tweet_video/g0.mp4","thumbnail_url":"https://pbs.twimg.com/g0.jpg","width":1280,"height":720,"duration":4},
		{"type":"gif","url":"https://video.twimg.com/tweet_video/g1.mp4","thumbnail_url":"https://pbs.twimg.com/g1.jpg","width":1280,"height":720,"duration":4},
		{"type":"gif","url":"https://video.twimg.com/tweet_video/g2.mp4","thumbnail_url":"https://pbs.twimg.com/g2.jpg","width":1280,"height":720,"duration":4},
		{"type":"gif","url":"https://video.twimg.com/tweet_video/g3.mp4","thumbnail_url":"https://pbs.twimg.com/g3.jpg","width":1280,"height":720,"duration":4}
	]}
}}`

const multiVideoStatus = `{"status":{
	"id":"123456","url":"https://x.com/alice/status/123456","text":"four videos","lang":"en",
	"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":9,"replies":1,"retweets":2,"views":300,
	"author":{"name":"Alice","screen_name":"alice","avatar_url":""},
	"media":{"all":[
		{"type":"video","url":"https://video.twimg.com/video/v0.mp4","thumbnail_url":"https://pbs.twimg.com/v0.jpg","width":1280,"height":720,"duration":5},
		{"type":"video","url":"https://video.twimg.com/video/v1.mp4","thumbnail_url":"https://pbs.twimg.com/v1.jpg","width":1280,"height":720,"duration":5},
		{"type":"video","url":"https://video.twimg.com/video/v2.mp4","thumbnail_url":"https://pbs.twimg.com/v2.jpg","width":1280,"height":720,"duration":5},
		{"type":"video","url":"https://video.twimg.com/video/v3.mp4","thumbnail_url":"https://pbs.twimg.com/v3.jpg","width":1280,"height":720,"duration":5}
	]}
}}`

const videoFallbackStatus = `{"status":{
	"id":"123456","url":"https://x.com/alice/status/123456",
	"text":"lights hit the old station at midnight while the last train waits.",
	"lang":"en",
	"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":9,"replies":1,"retweets":2,"views":300,
	"author":{"name":"Alice","screen_name":"alice","avatar_url":""},
	"media":{"all":[{
		"type":"gif","url":"https://video.twimg.com/tweet_video/clip/vid/avc1/1280x720/clip.mp4",
		"thumbnail_url":"https://pbs.twimg.com/tweet_video_thumb/clip.jpg",
		"width":1280,"height":720,"duration":4,
		"formats":[
			{"container":"mp4","url":"https://video.twimg.com/tweet_video/clip/vid/avc1/640x360/clip.mp4","bitrate":512000,"width":640,"height":360},
			{"container":"mp4","url":"https://video.twimg.com/tweet_video/clip/vid/avc1/854x480/clip.mp4","bitrate":832000,"width":854,"height":480},
			{"container":"mp4","url":"https://video.twimg.com/tweet_video/clip/vid/avc1/1280x720/clip.mp4","bitrate":2176000,"width":1280,"height":720}
		]
	}]}
}}`

// A warm cache must not answer an inline query with the media-less preview that
// was built for speed: doing so silently dropped every photo inside the cache
// TTL. The post has to stay a placeholder until chosen, where the normal rich
// path delivers the media.
func TestInlineCachedMediaFallsBackToPlaceholder(t *testing.T) {
	handler, fake := newTestHandlerStatus(t, mediaStatus)
	ctx := context.Background()
	// Warm the same cache entry a prior parse would have left behind.
	if _, err := handler.svc.Full(ctx, "123456"); err != nil {
		t.Fatalf("warm cache: %v", err)
	}
	if cached := handler.svc.CachedFull("123456"); cached == nil || len(cached.Media) != 3 {
		t.Fatalf("cache precondition: %#v", cached)
	}

	query := "https://x.com/alice/status/123456"
	if err := handler.Handle(ctx, map[string]any{
		"inline_query": map[string]any{"id": "q-media", "query": query},
	}); err != nil {
		t.Fatal(err)
	}
	payload := fake.last("answerInlineQuery")
	if payload == nil {
		t.Fatal("answerInlineQuery was not called")
	}
	results, _ := payload["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %#v", payload["results"])
	}
	result, _ := results[0].(map[string]any)
	content, _ := result["input_message_content"].(map[string]any)
	message := richHTML(map[string]any{"rich_message": content["rich_message"]})
	if !strings.Contains(message, `<footer><a href="`+query+`">`+query+`</a><br/>#`) {
		t.Fatalf("placeholder = %#v", content)
	}
	if result["reply_markup"] == nil {
		t.Fatal("placeholder needs the temporary URL keyboard")
	}
	resultID, _ := result["id"].(string)
	if resultID == "" {
		t.Fatal("placeholder has no result id")
	}

	if err := handler.Handle(ctx, map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": resultID, "inline_message_id": "im-media", "query": query,
		},
	}); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("chosen media post issued no editMessageText")
	}
	html := richHTML(edits[len(edits)-1].payload)
	if payloadIsProgress(edits[len(edits)-1].payload) {
		t.Fatalf("last edit is still progress: %#v", edits[len(edits)-1].payload)
	}
	for _, name := range []string{"one.jpg", "two.jpg", "three.jpg"} {
		if !strings.Contains(html, name) {
			t.Fatalf("chosen delivery dropped %s: %s", name, html)
		}
	}
}

func TestInlineAlwaysAnswersMediaFreePlaceholder(t *testing.T) {
	handler, fake := newTestHandler(t)
	query := "https://x.com/alice/status/123456"
	// Parse the post so the cache is warm; the inline answer must still be a
	// placeholder because Telegram rejects remote media in inline results.
	if err := handler.Handle(context.Background(), map[string]any{
		"callback_query": map[string]any{"id": "cb", "data": "parse:status:123456", "inline_message_id": "im"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{"id": "q2", "query": query}}); err != nil {
		t.Fatal(err)
	}
	second := fake.last("answerInlineQuery")
	results, _ := second["results"].([]any)
	result, _ := results[0].(map[string]any)
	if _, ok := result["reply_markup"]; !ok {
		t.Fatalf("placeholder must keep its keyboard: %#v", result)
	}
	content, _ := result["input_message_content"].(map[string]any)
	message := richHTML(map[string]any{"rich_message": content["rich_message"]})
	if strings.Contains(message, "<video") || strings.Contains(message, "<img") {
		t.Fatalf("inline placeholder must not contain remote media: %q", message)
	}
	if result["thumbnail_url"] != "https://xpost.test/api/card/placeholder" {
		t.Fatalf("inline result lost its A2 placeholder thumbnail: %#v", result)
	}
	if !strings.Contains(message, `<footer><a href="`+query+`">`+query+`</a><br/>#`) {
		t.Fatalf("inline placeholder = %q", message)
	}
	markup, _ := result["reply_markup"].(map[string]any)
	rows, _ := markup["inline_keyboard"].([]any)
	button, _ := rows[0].([]any)[0].(map[string]any)
	if button["url"] != query {
		t.Fatalf("temporary keyboard = %#v", button)
	}
}

func TestInlineTraceUniqueAndChosenReusesIt(t *testing.T) {
	handler, fake := newTestHandler(t)
	handler.cfg.Traces = trace.NewStore(50, 20)
	query := "https://x.com/alice/status/123456"
	for index, id := range []string{"q-one", "q-two"} {
		if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
			"id": id, "query": query, "from": map[string]any{"id": json.Number(strconv.Itoa(index + 1))},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	answers := fake.find("answerInlineQuery")
	if len(answers) != 2 {
		t.Fatalf("inline answers = %d, want 2", len(answers))
	}
	ids := make([]string, 0, 2)
	for _, answer := range answers {
		if personal, _ := answer.payload["is_personal"].(bool); !personal {
			t.Fatalf("answer must be personal: %#v", answer.payload)
		}
		results, _ := answer.payload["results"].([]any)
		result, _ := results[0].(map[string]any)
		id, _ := result["id"].(string)
		ids = append(ids, id)
		parts := strings.Split(id, ".")
		if len(parts) != 2 || !tracePattern.MatchString(parts[1]) {
			t.Fatalf("result id = %q, want .trace", id)
		}
		content, _ := result["input_message_content"].(map[string]any)
		message := richHTML(map[string]any{"rich_message": content["rich_message"]})
		if !strings.Contains(message, "<br/>#"+parts[1]+"</footer>") {
			t.Fatalf("placeholder lost trace: %q", message)
		}
	}
	if ids[0] == ids[1] {
		t.Fatalf("same result id reused: %q", ids[0])
	}
	chosenTrace := strings.Split(ids[1], ".")[1]
	handler.traceMu.Lock()
	binding, bound := handler.traceBindings[chosenTrace]
	handler.traceMu.Unlock()
	target, targetOK := chosenTarget(map[string]any{"result_id": ids[1], "query": query})
	if !bound || !targetOK {
		t.Fatalf("binding=%#v bound=%v target=%#v ok=%v", binding, bound, target, targetOK)
	}
	if binding.kind != target.kind || binding.id != target.id || binding.flags != target.flagSuffix() {
		t.Fatalf("binding mismatch: %#v vs %#v", binding, target)
	}
	if err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": ids[1], "inline_message_id": "im-trace", "query": query,
			"from": map[string]any{"id": json.Number("2")},
		},
	}); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("chosen delivery sent no edit")
	}
	if html := richHTML(edits[len(edits)-1].payload); !strings.Contains(html, "#"+chosenTrace) {
		t.Fatalf("final trace did not follow result id %q: %s", chosenTrace, html)
	}
	if _, ok := handler.cfg.Traces.Lookup(chosenTrace); !ok {
		t.Fatalf("chosen trace %q is not live", chosenTrace)
	}
}

func TestInlineChosenDifferentActorStartsFreshTrace(t *testing.T) {
	handler, fake := newTestHandler(t)
	store := trace.NewStore(10, 128)
	handler.cfg.Traces = store
	query := "https://x.com/alice/status/123456"
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "owner-query", "query": query, "from": map[string]any{"id": json.Number("41")},
	}}); err != nil {
		t.Fatal(err)
	}
	answer := fake.last("answerInlineQuery")
	results, _ := answer["results"].([]any)
	candidate, _ := results[0].(map[string]any)
	resultID, _ := candidate["id"].(string)
	originalID := strings.TrimPrefix(resultID, "xpost-s123456.")
	if err := handler.Handle(context.Background(), map[string]any{"chosen_inline_result": map[string]any{
		"result_id": resultID, "inline_message_id": "owner-inline", "query": query,
		"from": map[string]any{"id": json.Number("42")},
	}}); err != nil {
		t.Fatal(err)
	}
	edit := fake.last("editMessageText")
	if edit == nil {
		t.Fatal("cross-actor chosen did not produce a fresh delivery")
	}
	chosenID := traceRef.FindStringSubmatch(richHTML(edit))
	if len(chosenID) != 2 || chosenID[1] == originalID {
		t.Fatalf("cross-actor chosen trace = %v, original=%s", chosenID, originalID)
	}
	originalEvents, ok := store.Snapshot(originalID)
	if !ok {
		t.Fatalf("original trace %s missing", originalID)
	}
	for _, event := range originalEvents {
		if event.Stage == "chosen" || event.Stage == "delivery" {
			t.Fatalf("cross-actor chosen contaminated original trace: %#v", event)
		}
	}
	freshEvents, ok := store.Snapshot(chosenID[1])
	if !ok {
		t.Fatalf("fresh trace %s missing", chosenID[1])
	}
	foundReason := false
	for _, event := range freshEvents {
		foundReason = foundReason || event.Stage == "chosen" && strings.Contains(event.Detail, "reason=actor_mismatch")
	}
	if !foundReason {
		t.Fatalf("fresh trace missing bounded actor mismatch reason: %#v", freshEvents)
	}
}

func TestTraceBindingDoesNotMutateOnOwnerMismatch(t *testing.T) {
	handler := New(Config{Traces: trace.NewStore(10, 20)}, nil)
	id := handler.cfg.Traces.Start()
	ctx := handler.cfg.Traces.ToContext(context.Background(), id)
	handler.bindTrace(ctx, inlineTarget{kind: "status", id: "123456", actor: "actor/A"})
	if _, _, ok, reason := handler.resolveTrace(context.Background(), id, inlineTarget{kind: "status", id: "123456", actor: "actor/B"}, "", "inline/B"); ok || reason != "actor_mismatch" {
		t.Fatalf("owner mismatch resolution = ok:%v reason:%q", ok, reason)
	}
	handler.traceMu.Lock()
	binding := handler.traceBindings[id]
	handler.traceMu.Unlock()
	if binding.messageID != "" {
		t.Fatalf("owner mismatch mutated message binding: %#v", binding)
	}
	if _, _, ok, reason := handler.resolveTrace(context.Background(), id, inlineTarget{kind: "status", id: "123456", actor: "actor/A"}, "", "inline/A"); !ok || reason != "" {
		t.Fatalf("matching owner resolution = ok:%v reason:%q", ok, reason)
	}
	handler.traceMu.Lock()
	binding = handler.traceBindings[id]
	handler.traceMu.Unlock()
	if binding.messageID != "inline/A" {
		t.Fatalf("matching owner did not bind message: %#v", binding)
	}
}

func TestInlineTraceNotReusedAcrossInlineMessages(t *testing.T) {
	handler, fake := newTestHandler(t)
	handler.cfg.Traces = trace.NewStore(50, 20)
	query := "https://x.com/alice/status/123456"
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "q-shared", "query": query, "from": map[string]any{"id": json.Number("31")},
	}}); err != nil {
		t.Fatal(err)
	}
	answer := fake.last("answerInlineQuery")
	results, _ := answer["results"].([]any)
	result, _ := results[0].(map[string]any)
	id, _ := result["id"].(string)
	parts := strings.Split(id, ".")
	original := parts[len(parts)-1]
	for _, inlineID := range []string{"im-one", "im-two"} {
		if err := handler.Handle(context.Background(), map[string]any{
			"chosen_inline_result": map[string]any{
				"result_id": id, "inline_message_id": inlineID, "query": query,
				"from": map[string]any{"id": json.Number("31")},
			},
		}); err != nil {
			t.Fatalf("%s: %v", inlineID, err)
		}
	}
	finals := map[string]string{}
	for _, edit := range fake.find("editMessageText") {
		if payloadIsProgress(edit.payload) {
			continue
		}
		inlineID, _ := edit.payload["inline_message_id"].(string)
		finals[inlineID] = richHTML(edit.payload)
	}
	first := traceRef.FindStringSubmatch(finals["im-one"])
	second := traceRef.FindStringSubmatch(finals["im-two"])
	if first == nil || first[1] != original || second == nil || second[1] == original {
		var firstEvents []trace.Event
		if first != nil {
			firstEvents, _ = handler.cfg.Traces.Snapshot(first[1])
		}
		t.Fatalf("want first final to inherit candidate trace and second to get a new trace: %#v %#v (original %s, fresh events %#v)", first, second, original, firstEvents)
	}
}

func TestInlineTraceEventsDoNotLeakLinkOrComment(t *testing.T) {
	handler, fake := newTestHandler(t)
	handler.cfg.Traces = trace.NewStore(50, 20)
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "q-leak", "query": "https://x.com/alice/status/123456 这句是评价",
	}}); err != nil {
		t.Fatal(err)
	}
	answer := fake.last("answerInlineQuery")
	results, _ := answer["results"].([]any)
	result, _ := results[0].(map[string]any)
	id, _ := result["id"].(string)
	parts := strings.Split(id, ".")
	events, ok := handler.cfg.Traces.Snapshot(parts[len(parts)-1])
	if !ok {
		t.Fatal("trace missing")
	}
	for _, event := range events {
		if strings.Contains(event.Detail, "这句是评价") || strings.Contains(event.Detail, "x.com") {
			t.Fatalf("trace leaked link/comment: %q", event.Detail)
		}
	}
}

func TestInlineUppercaseRefreshInvalidatesCachedTweet(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":{"id":"123456","url":"https://x.com/alice/status/123456","text":"hello world","lang":"en","author":{"name":"Alice","screen_name":"alice","avatar_url":""}}}`))
	}))
	t.Cleanup(upstreamServer.Close)
	serviceUnderTest := service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
		Timeout: time.Second, HTTPClient: upstreamServer.Client(),
	})})
	fake := &telegramFake{}
	telegramServer := httptest.NewServer(http.HandlerFunc(fake.handler))
	t.Cleanup(telegramServer.Close)
	handler := New(Config{
		Token: "abc", APIBase: telegramServer.URL, PublicBase: "https://xpost.test",
		Client: telegramServer.Client(), Traces: trace.NewStore(20, 20),
	}, serviceUnderTest)

	query := "https://x.com/alice/status/123456"
	resultIDs := make([]string, 0, 2)
	for index, rawQuery := range []string{query, query + " -R"} {
		queryID := fmt.Sprintf("q-refresh-%d", index)
		if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
			"id": queryID, "query": rawQuery,
		}}); err != nil {
			t.Fatal(err)
		}
		results, _ := fake.last("answerInlineQuery")["results"].([]any)
		resultID := text(objectOf(results[0])["id"])
		resultIDs = append(resultIDs, resultID)
		if index == 1 && !strings.Contains(resultID, "-r.") {
			t.Fatalf("uppercase -R result id = %q, want refresh suffix", resultID)
		}
		if err := handler.Handle(context.Background(), map[string]any{"chosen_inline_result": map[string]any{
			"result_id": resultID, "query": rawQuery, "inline_message_id": fmt.Sprintf("im-refresh-%d", index),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if resultIDs[0] == resultIDs[1] {
		t.Fatalf("refresh and default result ids collided: %#v", resultIDs)
	}
	if got := upstreamCalls.Load(); got != 2 {
		t.Fatalf("upstream requests = %d, want 2 after -R invalidates the cached tweet", got)
	}
}

func TestInlineResultAndCallbackFitTelegramLimits(t *testing.T) {
	flags := queryFlags{noFather: true, noSon: true, translationOnly: true, noMedia: true, photo: true, refresh: true}
	target := inlineTarget{kind: "status", id: strings.Repeat("9", 20), trace: "ABCDEFGH",
		noFather: flags.noFather, noSon: flags.noSon, translationOnly: flags.translationOnly,
		noMedia: flags.noMedia, photo: flags.photo, refresh: flags.refresh}
	if got := len(target.resultID()); got > 64 {
		t.Fatalf("result id length = %d: %q", got, target.resultID())
	}
	if got := len(target.callbackData() + ":123456789abc"); got > 64 {
		t.Fatalf("callback data length = %d", got)
	}
	target.kind = "article"
	if got := len(target.resultID()); got > 64 {
		t.Fatalf("article result id length = %d", got)
	}
}

func TestExpiredCommentTokenDoesNotOverwriteFinal(t *testing.T) {
	handler, fake := newTestHandler(t)
	if err := handler.Handle(context.Background(), map[string]any{
		"callback_query": map[string]any{
			"id": "cb-expired", "data": "parse:status:123456:aaaaaaaaaaaa",
			"inline_message_id": "im-expired",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if edits := fake.find("editMessageText"); len(edits) != 0 {
		t.Fatalf("expired token rebuilt the message: %#v", edits)
	}
}

func TestSplitQueryFlags(t *testing.T) {
	query, comment, flags := splitQueryFlags("https://x.com/a/status/123456 很好 -F")
	if !flags.noFather || flags.noSon {
		t.Fatalf("flags = %#v", flags)
	}
	// The query keeps the trailing comment, same as splitQuery always has; only
	// the flags are stripped so link and bare-id matching stay unaffected.
	if !strings.HasPrefix(query, "https://x.com/a/status/123456") || strings.Contains(strings.ToLower(query), "-f") {
		t.Fatalf("query = %q", query)
	}
	if comment != "很好" {
		t.Fatalf("comment = %q", comment)
	}

	target, ok := parseInlineTarget("-fS 123456")
	if !ok {
		t.Fatal("inline target not parsed")
	}
	if !target.noFather || !target.noSon || target.translationOnly {
		t.Fatalf("-fS should set both thread flags: %#v", target)
	}
	if !strings.HasSuffix(target.callbackData(), "-fs") {
		t.Fatalf("callback data must carry the view: %q", target.callbackData())
	}
	if got := parseFlagSuffix(target.flagSuffix()); got != (queryFlags{noFather: true, noSon: true}) {
		t.Fatalf("suffix round-trip = %#v", got)
	}

	translated, ok := parseInlineTarget("123456 -FT")
	if !ok || !translated.noFather || translated.noSon || !translated.translationOnly {
		t.Fatalf("-FT flags = %#v", translated)
	}
	if got := translated.flagSuffix(); got != "-ft" {
		t.Fatalf("combined suffix = %q", got)
	}
	if got := parseFlagSuffix("-ft"); !got.noFather || got.noSon || !got.translationOnly {
		t.Fatalf("combined suffix parse = %#v", got)
	}

	photo, ok := parseInlineTarget("-P 123456")
	if !ok || !photo.photo {
		t.Fatalf("-P photo flag = %#v", photo)
	}
	if got := photo.flagSuffix(); got != "-p" {
		t.Fatalf("photo suffix = %q", got)
	}
	noMedia, ok := parseInlineTarget("-fSn 123456")
	if !ok || !noMedia.noFather || !noMedia.noSon || !noMedia.noMedia {
		t.Fatalf("-fSn flags = %#v", noMedia)
	}
	if got := noMedia.flagSuffix(); got != "-fsn" {
		t.Fatalf("no-media suffix = %q", got)
	}
	if got := parseFlagSuffix("-fsn"); !got.noFather || !got.noSon || !got.noMedia || got.translationOnly {
		t.Fatalf("no-media suffix parse = %#v", got)
	}
	chosen, ok := chosenTarget(map[string]any{
		"query":     "https://x.com/a/status/123456 -tp",
		"result_id": "xpost-s123456-tp",
	})
	if !ok || !chosen.translationOnly || !chosen.photo {
		t.Fatalf("chosen flags lost: %#v", chosen)
	}
	chosen, ok = chosenTarget(map[string]any{
		"query":     "https://x.com/a/status/123456 -n",
		"result_id": "xpost-s123456-n",
	})
	if !ok || !chosen.noMedia {
		t.Fatalf("chosen no-media flag lost: %#v", chosen)
	}
}

// The card URL must differ per view, otherwise Telegram's preview cache serves
// the full-thread card for a "-f" post.
func TestCardURLTracksView(t *testing.T) {
	h := &Handler{cfg: Config{PublicBase: "https://x.test/"}}
	full := h.cardURL("1", model.View{})
	noFather := h.cardURL("1", model.View{NoFather: true})
	if full == noFather {
		t.Fatalf("card URL must vary: %q", full)
	}
	if !strings.Contains(noFather, "noFather=1") {
		t.Fatalf("card URL = %q", noFather)
	}
	translated := h.cardURL("1", model.View{TranslationOnly: true})
	if translated == full || !strings.Contains(translated, "translationOnly=1") {
		t.Fatalf("translation-only card URL = %q", translated)
	}
	noMedia := h.cardURL("1", model.View{NoMedia: true})
	if noMedia == full || !strings.Contains(noMedia, "noMedia=1") {
		t.Fatalf("no-media card URL = %q", noMedia)
	}
}

func TestTelegramCardURLUsesDedicatedPolicyAndPreservesViewFlags(t *testing.T) {
	h := &Handler{cfg: Config{PublicBase: "https://x.test"}}
	album := h.telegramCardURL("1", model.View{NoFather: true})
	if !strings.Contains(album, "/api/card/1?noFather=1&telegram=album") {
		t.Fatalf("album card URL = %q", album)
	}
	cover := withQuery(album, "cover=1")
	if !strings.Contains(cover, "telegram=album") || !strings.Contains(cover, "cover=1") || strings.Count(cover, "?") != 1 {
		t.Fatalf("album cover URL = %q", cover)
	}
	translated := h.telegramCardURL("1", model.View{TranslationOnly: true})
	if !strings.Contains(translated, "translationOnly=1&telegram=album") {
		t.Fatalf("translated album card URL = %q", translated)
	}
}

func TestCoverURLKeepsViewFlags(t *testing.T) {
	h := &Handler{cfg: Config{PublicBase: "https://x.test"}}
	card := h.cardURL("1", model.View{NoFather: true, NoSon: true, TranslationOnly: true})
	cover := withQuery(card, "cover=1")
	for _, want := range []string{"noFather=1", "noSon=1", "translationOnly=1"} {
		if !strings.Contains(cover, want) {
			t.Fatalf("cover URL lost %q: %q", want, cover)
		}
	}
	if strings.Count(cover, "?") != 1 {
		t.Fatalf("cover URL has a malformed query: %q", cover)
	}
}

const testArticleID = "2129742444761862144"

// newArticleHandler serves the mirror page, its search (always unavailable) and
// the post that carries the article.
func newArticleHandler(t *testing.T, mirrorPage string) (*Handler, *telegramFake, *trace.Store) {
	t.Helper()
	return newArticleHandlerBody(t, mirrorPage, strings.Repeat("正文", 200))
}

func newArticleHandlerBody(t *testing.T, mirrorPage, body string) (*Handler, *telegramFake, *trace.Store) {
	t.Helper()
	blockParts := make([]string, 0, 8)
	for _, part := range strings.Split(body, "\n\n") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		quoted, _ := json.Marshal(part)
		blockParts = append(blockParts, `{"type":"p","text":`+string(quoted)+`}`)
	}
	articleBlocks := strings.Join(blockParts, ",")
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			_, _ = w.Write([]byte(mirrorPage))
		case r.URL.Path == "/2/search":
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/2/status/2129747980282737127":
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"status":{
				"id":"2129747980282737127","url":"https://x.com/alice/status/2129747980282737127","text":"article carrier",
				"author":{"name":"Alice","screen_name":"alice"},
				"article":{"id":"` + testArticleID + `","title":"年末总结","content":{"blocks":[
					` + articleBlocks + `,
					{"type":"p","text":"结尾"}
				]}}
			}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstreamFake.Close)
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			ArticleMirror: upstreamFake.URL + "/", Timeout: time.Second,
			HTTPClient: upstreamFake.Client(),
		}),
	})
	tgFake := &telegramFake{}
	tgServer := httptest.NewServer(http.HandlerFunc(tgFake.handler))
	t.Cleanup(tgServer.Close)
	traces := trace.NewStore(20, 20)
	handler := New(Config{
		Token: "token", APIBase: tgServer.URL, PublicBase: "https://xpost.test",
		Client: tgServer.Client(), Traces: traces,
	}, svc)
	return handler, tgFake, traces
}

func richHTML(payload map[string]any) string {
	rich, _ := payload["rich_message"].(map[string]any)
	html, _ := rich["html"].(string)
	return html
}

var traceIDPattern = regexp.MustCompile(`#[0-9A-HJKMNP-TV-Z]{8}`)

func TestDirectArticleLinkRendersArticleOnly(t *testing.T) {
	handler, fake, traces := newArticleHandler(t,
		`<a href="https://x.com/alice/status/2129747980282737127">the post</a>`)
	err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("5"), "text": "https://x.com/i/article/" + testArticleID,
			"chat": map[string]any{"id": json.Number("42")}, "from": map[string]any{"is_bot": false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	edit := fake.last("editMessageText")
	if edit == nil {
		t.Fatal("article link was not delivered")
	}
	html := richHTML(edit)
	if !strings.HasPrefix(html, `<h2>年末总结</h2><a name="via"></a><footer id="via"><a href="https://x.com/i/article/`+testArticleID+`">https://x.com/i/article/`+testArticleID+`</a><br/>#`) {
		t.Fatalf("article title/fold wrong: %s", html)
	}
	if !strings.Contains(html, "结尾") {
		t.Fatalf("article body was not rendered in full: %s", html)
	}
	for _, unwanted := range []string{"<figure", "<img", "/api/card", "<video"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("article-only message carries %q: %s", unwanted, html)
		}
	}
	if !strings.Contains(html, `<a name="via"></a><footer id="via"><a href="https://x.com/i/article/`+testArticleID+`">https://x.com/i/article/`+testArticleID+`</a><br/>#`) {
		t.Fatalf("footer missing the post link: %s", html)
	}
	if footerAt, foldAt := strings.Index(html, "</footer>"), strings.Index(html, "<details>"); footerAt < 0 || foldAt < 0 || footerAt > foldAt {
		t.Fatalf("footer must sit between title and fold: footer=%d fold=%d %s", footerAt, foldAt, html)
	}
	code := regexp.MustCompile(`#([0-9A-Z]{8})</footer>`).FindStringSubmatch(html)
	if len(code) != 2 {
		t.Fatalf("footer has no trace id: %s", html)
	}
	if _, ok := traces.Lookup(code[1]); !ok {
		t.Fatalf("trace %q is not queryable", code[1])
	}
}

// A long article becomes an inline teaser: title, via, a 400-rune summary
// inside the fold, and the full x.com article link. No Telegraph call exists.
func TestLongArticleUsesInlineTeaser(t *testing.T) {
	first := strings.Repeat("首", 46)
	body := first + "\n\n" + strings.Repeat(strings.Repeat("字", 80)+"\n\n", 222) + strings.Repeat("字", 40)
	handler, fake, traces := newArticleHandlerBody(t,
		`<a href="https://x.com/alice/status/2129747980282737127">the post</a>`, body)
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("5"), "text": "https://x.com/i/article/" + testArticleID,
			"chat": map[string]any{"id": json.Number("42")}, "from": map[string]any{"is_bot": false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	edit := fake.last("editMessageText")
	if edit == nil {
		t.Fatal("article was not delivered")
	}
	html := richHTML(edit)
	link := "https://x.com/i/article/" + testArticleID
	for _, want := range []string{
		`<h2>年末总结</h2>`,
		`<a name="via"></a><footer id="via"><a href="` + link + `">` + link + `</a><br/>#`,
		`<details><summary>展开阅读文章全文</summary>`,
		`全文：<a href="` + link + `">` + link + `</a>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in %s", want, html)
		}
	}
	if strings.Contains(html, "文章过长，已截断") {
		t.Fatalf("teaser carries the truncation notice: %s", html)
	}
	if !strings.Contains(html, "<p>"+first+"</p>") {
		t.Fatalf("teaser lost the first block: %s", html)
	}
	second := strings.Repeat("字", 80)
	firstAt := strings.Index(html, "<p>"+first+"</p>")
	secondAt := strings.Index(html, "<p>"+second+"</p>")
	if firstAt < 0 || secondAt < firstAt {
		t.Fatalf("teaser block order wrong: first=%d second=%d", firstAt, secondAt)
	}
	if strings.Contains(html, body) {
		t.Fatalf("full article leaked into the message: %d runes", len([]rune(html)))
	}
	if runes := len([]rune(html)); runes < 690 || runes >= 1000 {
		t.Fatalf("inline teaser is %d runes, want 690–999", runes)
	}
	if len(fake.find("sendRichMessage")) != 1 {
		t.Fatal("teaser should use one rich placeholder and edit it")
	}
	code := regexp.MustCompile(`#([0-9A-Z]{8})</footer>`).FindStringSubmatch(html)
	if len(code) != 2 {
		t.Fatalf("footer has no trace id: %s", html)
	}
	if _, ok := traces.Lookup(code[1]); !ok {
		t.Fatalf("trace %q is not queryable", code[1])
	}
}

// A short article still renders its full body inline, with no teaser link.
func TestShortArticleStaysInline(t *testing.T) {
	body := strings.Repeat("短", 800)
	handler, fake, _ := newArticleHandlerBody(t,
		`<a href="https://x.com/alice/status/2129747980282737127">the post</a>`, body)
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("5"), "text": "https://x.com/i/article/" + testArticleID,
			"chat": map[string]any{"id": json.Number("42")}, "from": map[string]any{"is_bot": false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	edit := fake.last("editMessageText")
	if edit == nil {
		t.Fatal("article was not delivered")
	}
	html := richHTML(edit)
	if !strings.Contains(html, body) || !strings.Contains(html, "结尾") {
		t.Fatalf("short article body missing: %s", html)
	}
	if strings.Contains(html, "全文：") || strings.Contains(html, "文章过长，已截断") {
		t.Fatalf("short article grew a teaser or notice: %s", html)
	}
}
func TestArticleLinkFailureNamesThePostLink(t *testing.T) {
	t.Setenv(logging.LevelEnv, "info")
	previousLogger := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previousLogger) })
	handler, fake, traces := newArticleHandler(t, `<p>no results</p>`)
	link := "https://x.com/i/article/" + testArticleID
	err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": json.Number("5"), "text": link,
			"chat": map[string]any{"id": json.Number("42")}, "from": map[string]any{"is_bot": false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fake.last("editMessageText") != nil {
		t.Fatal("unresolvable article must not edit a rich message")
	}
	sent := fake.last("sendRichMessage")
	if sent == nil {
		t.Fatal("no failure message was sent")
	}
	text := richHTML(sent)
	if !strings.Contains(text, "<p>❌ 文章链接无法解析，请发送文章所在帖子的链接（错误码：PARSE_FAILED）</p>") ||
		!strings.Contains(text, `<footer><a href="`+link+`">`) {
		t.Fatalf("failure text wrong: %s", text)
	}
	if strings.Contains(text, "解析失败") || strings.Contains(text, "链接</b>") ||
		strings.Contains(text, "日志编号") || strings.Contains(text, "可复制") {
		t.Fatalf("failure kept a label: %s", text)
	}
	code := regexp.MustCompile(`#([0-9A-Z]{8})`).FindStringSubmatch(text)
	if len(code) != 2 {
		t.Fatalf("failure has no #trace id: %s", text)
	}
	if _, ok := traces.Lookup(code[1]); !ok {
		t.Fatalf("trace %q is not queryable", code[1])
	}
	output := logs.String()
	if !strings.Contains(output, `"event":"telegram_delivery"`) ||
		!strings.Contains(output, `"stage":"terminal"`) || !strings.Contains(output, `"outcome":"error_notified"`) ||
		!strings.Contains(output, `"trace_id":"`+code[1]+`"`) {
		t.Fatalf("visible error reference has no correlated terminal log: %s", output)
	}
}

func TestChosenArticleResultRendersArticleOnly(t *testing.T) {
	handler, fake, _ := newArticleHandler(t,
		`<a href="https://x.com/alice/status/2129747980282737127">the post</a>`)
	handler.cfg.InlineReassertDelay = 20 * time.Millisecond
	err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"inline_message_id": "inline-1", "result_id": "xpost-a" + testArticleID,
			"query": "https://x.com/i/article/" + testArticleID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	edits := fake.find("editMessageText")
	if len(edits) != 2 {
		t.Fatalf("inline article editMessageText calls = %d, want final plus reassert", len(edits))
	}
	for _, call := range edits {
		if call.payload["inline_message_id"] != "inline-1" || payloadIsProgress(call.payload) {
			t.Fatalf("inline article edit = %#v", call.payload)
		}
	}
	doc := richHTML(edits[0].payload)
	if !strings.Contains(doc, "<summary>展开阅读文章全文</summary>") || strings.Contains(doc, "<figure") {
		t.Fatalf("inline article is not article-only: %s", doc)
	}
	const marker = "\u2060"
	reassertDoc := richHTML(edits[1].payload)
	if reassertDoc != reassertHTML(doc) {
		t.Fatalf("inline article reassert = %q, want footer marker on %q", reassertDoc, doc)
	}
	if strings.Replace(reassertDoc, marker, "", 1) != doc {
		t.Fatalf("inline article reassert changed content: %q vs %q", reassertDoc, doc)
	}
	if !strings.Contains(reassertDoc, `<footer id="via">`+marker+`<a href="`) {
		t.Fatalf("inline article marker is not at the start of the footer: %s", reassertDoc)
	}
	if strings.Contains(reassertDoc, marker+"#") || strings.Contains(reassertDoc, ">"+marker+"#") {
		t.Fatalf("inline article marker polluted trace or link: %s", reassertDoc)
	}
	if strings.Count(reassertDoc, marker) != 1 {
		t.Fatalf("inline article marker count = %d: %s", strings.Count(reassertDoc, marker), reassertDoc)
	}
}

func objectOf(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func payloadIsProgress(payload map[string]any) bool {
	if rich, _ := payload["rich_message"].(map[string]any); rich != nil {
		return strings.Contains(text(rich["html"]), "%</p>")
	}
	if content, _ := payload["input_message_content"].(map[string]any); content != nil {
		if rich, _ := content["rich_message"].(map[string]any); rich != nil {
			return strings.Contains(text(rich["html"]), "%</p>")
		}
		return strings.Contains(text(content["message_text"]), "%</p>")
	}
	if results, _ := payload["results"].([]any); len(results) > 0 {
		for _, item := range results {
			if payloadIsProgress(objectOf(item)) {
				return true
			}
		}
	}
	return false
}
