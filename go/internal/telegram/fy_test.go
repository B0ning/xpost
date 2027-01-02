package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"xpost/internal/logging"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/translate"
)

type textTranslateProvider struct {
	calls   atomic.Int64
	mu      sync.Mutex
	sources []string

	reply func(source string) (int, string)
	delay func(context.Context)
}

func newTextTranslateProvider(t *testing.T, timeout time.Duration) (*translate.Translator, *textTranslateProvider) {
	t.Helper()
	t.Setenv("ALLOW_PRIVATE_AI_BASE", "1")
	provider := &textTranslateProvider{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provider.calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &payload)
		source := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				source = message.Content
			}
		}
		if start := strings.Index(source, "<<<XPOST_SOURCE_DATA>>>"); start >= 0 {
			source = source[start+len("<<<XPOST_SOURCE_DATA>>>"):]
			if end := strings.Index(source, "<<<END_XPOST_SOURCE_DATA>>>"); end >= 0 {
				source = source[:end]
			}
			source = strings.TrimPrefix(source, "\n")
			source = strings.TrimSuffix(source, "\n")
		}
		provider.mu.Lock()
		provider.sources = append(provider.sources, source)
		reply := provider.reply
		delay := provider.delay
		provider.mu.Unlock()
		if delay != nil {
			delay(r.Context())
		}
		if reply == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		status, output := reply(source)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": output}}},
		})
	}))
	t.Cleanup(server.Close)
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	translator := translate.New(translate.Config{
		Base: server.URL + "/v1", Key: "test-provider-secret", Model: "test-model",
		Timeout: timeout, Client: server.Client(),
	})
	return translator, provider
}

func (p *textTranslateProvider) sourceSnapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sources...)
}

func newFYHandlerWithClient(t *testing.T, translator *translate.Translator, perMin int, client *http.Client) *Handler {
	t.Helper()
	svc := service.New(service.Config{Translator: translator})
	return New(Config{
		Token: "fy-test-token", APIBase: "https://telegram.test", PublicBase: "https://xpost.test",
		Client: client, Traces: trace.NewStore(200, 20), TextTranslatePerMin: perMin,
	}, svc)
}

func newFYHandler(t *testing.T, translator *translate.Translator, perMin int) (*Handler, *telegramFake) {
	t.Helper()
	fake := &telegramFake{}
	server := httptest.NewServer(http.HandlerFunc(fake.handler))
	t.Cleanup(server.Close)
	svc := service.New(service.Config{Translator: translator})
	return New(Config{
		Token: "fy-test-token", APIBase: server.URL, PublicBase: "https://xpost.test",
		Client: server.Client(), Traces: trace.NewStore(200, 20),
		TextTranslatePerMin: perMin,
	}, svc), fake
}

func inlineFY(t *testing.T, handler *Handler, fake *telegramFake, query, user string) map[string]any {
	t.Helper()
	inline := map[string]any{"id": "q-" + textTranslateHash(query)[:8], "query": query}
	if user != "" {
		inline["from"] = map[string]any{"id": user}
	}
	before := len(fake.find("answerInlineQuery"))
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": inline}); err != nil {
		t.Fatal(err)
	}
	answers := fake.find("answerInlineQuery")
	if len(answers) != before+1 {
		t.Fatalf("answerInlineQuery calls = %d, want %d", len(answers), before+1)
	}
	payload := answers[len(answers)-1].payload
	results, _ := payload["results"].([]any)
	if len(results) == 0 {
		return nil
	}
	return objectOf(results[0])
}

func chooseFYCandidate(handler *Handler, candidate map[string]any, query, user, inlineMessageID string) error {
	chosen := map[string]any{
		"result_id": candidate["id"], "inline_message_id": inlineMessageID, "query": query,
	}
	if user != "" {
		chosen["from"] = map[string]any{"id": user}
	}
	return handler.Handle(context.Background(), map[string]any{"chosen_inline_result": chosen})
}

func TestParseTextTranslateQuery(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		source string
		want   bool
	}{
		{"fy hello world", "hello world", true},
		{"FY Hello", "Hello", true},
		{"fy\nline1\nline2", "line1\nline2", true},
		{"fy  a   b  ", "a   b", true},
		{"fy", "", true},
		{"fy   ", "", true},
		{"fy\ttext", "text", true},
		{"fy -f 123456", "-f 123456", true},
		{"fy https://x.com/alice/status/123", "https://x.com/alice/status/123", true},
		{"fyodor", "", false},
		{"fylight", "", false},
		{"hello fy world", "", false},
		{"", "", false},
	} {
		source, ok := parseTextTranslateQuery(tc.raw)
		if ok != tc.want || source != tc.source {
			t.Fatalf("parseTextTranslateQuery(%q) = (%q, %v), want (%q, %v)", tc.raw, source, ok, tc.source, tc.want)
		}
	}
}

func TestTextTranslateInlinePlaceholderAndSyntax(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
	handler, fake := newFYHandler(t, translator, 6)

	candidate := inlineFY(t, handler, fake, "fy Hello world", "42")
	if candidate == nil {
		t.Fatal("fy inline returned no candidate")
	}
	if provider.calls.Load() != 0 {
		t.Fatalf("inline_answer called provider %d times, want 0", provider.calls.Load())
	}
	payload := fake.last("answerInlineQuery")
	if text(payload["cache_time"]) != "0" || payload["is_personal"] != true {
		t.Fatalf("inline answer flags = %#v", payload)
	}
	if id, _ := candidate["id"].(string); !strings.HasPrefix(id, "xpost-t") {
		t.Fatalf("fy result id = %q, want xpost-t prefix", id)
	}
	if candidate["title"] != "翻译为中文" || candidate["description"] != "发送后自动翻译为中文" {
		t.Fatalf("fy result copy = %#v", candidate)
	}
	if _, ok := candidate["thumbnail_url"]; ok {
		t.Fatalf("fy candidate must not prewarm or carry a card: %#v", candidate)
	}
	content := objectOf(candidate["input_message_content"])
	placeholder := text(objectOf(content["rich_message"])["html"])
	if !strings.Contains(placeholder, "<p>正在解析…</p>") || strings.Contains(placeholder, "Hello world") ||
		strings.Contains(placeholder, "/api/card") || strings.Contains(placeholder, "via:") {
		t.Fatalf("invalid fy placeholder: %q", placeholder)
	}
	rows := objectOf(candidate["reply_markup"])["inline_keyboard"].([]any)
	button := objectOf(rows[0].([]any)[0])
	if button["callback_data"] != "fy:noop" {
		t.Fatalf("fy placeholder keyboard = %#v", button)
	}

	// Empty directives are static usage hints, never translation tasks.
	for _, query := range []string{"", "   ", "fy", "fy   "} {
		hint := inlineFY(t, handler, fake, query, "42")
		if hint == nil {
			t.Fatalf("%q returned no usage hint", query)
		}
		textBody := text(objectOf(hint["input_message_content"])["message_text"])
		if !strings.Contains(textBody, "用法：@bot <文本> 直接翻译") ||
			!strings.Contains(textBody, "-T/-P") || !strings.Contains(textBody, "/fy") {
			t.Fatalf("%q hint = %#v", query, hint)
		}
		if _, keyboard := hint["reply_markup"]; keyboard {
			t.Fatalf("%q hint must not carry a keyboard: %#v", query, hint)
		}
	}

	// Words that merely start with "fy" are now plain text translation inputs.
	for _, query := range []string{"fyodor", "fylight"} {
		before := len(fake.find("answerInlineQuery"))
		inline := map[string]any{"id": "q-" + query, "query": query}
		if err := handler.Handle(context.Background(), map[string]any{"inline_query": inline}); err != nil {
			t.Fatal(err)
		}
		payload := fake.last("answerInlineQuery")
		if len(fake.find("answerInlineQuery")) != before+1 {
			t.Fatalf("%q did not answer", query)
		}
		results, _ := payload["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("%q results = %#v, want one translation candidate", query, results)
		}
		candidate := objectOf(results[0])
		if candidate["title"] != "翻译为中文" || candidate["input_message_content"] == nil {
			t.Fatalf("%q candidate = %#v", query, candidate)
		}
	}
	if provider.calls.Load() != 0 {
		t.Fatalf("static inline paths called provider %d times", provider.calls.Load())
	}
}

func TestTextTranslateInlineLengthBoundaries(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
	handler, fake := newFYHandler(t, translator, 6)

	queryOfLen := func(length int) string {
		prefix := "fy "
		return prefix + strings.Repeat("a", length-len(prefix))
	}
	at255 := inlineFY(t, handler, fake, queryOfLen(255), "42")
	if at255 == nil || strings.Contains(text(objectOf(at255["input_message_content"])["message_text"]), "256") {
		t.Fatalf("255-char query should still be a candidate: %#v", at255)
	}
	for _, length := range []int{256, 257} {
		hint := inlineFY(t, handler, fake, queryOfLen(length), "42")
		if hint == nil {
			t.Fatalf("%d-char query returned no hint", length)
		}
		body := text(objectOf(hint["input_message_content"])["message_text"])
		if !strings.Contains(body, "文本超过 Telegram inline 256 字符上限") ||
			!strings.Contains(body, "私聊") || !strings.Contains(body, "转发") ||
			!strings.Contains(body, "/fy") {
			t.Fatalf("%d-char hint = %#v", length, hint)
		}
		if _, keyboard := hint["reply_markup"]; keyboard {
			t.Fatalf("%d-char hint must not carry a keyboard: %#v", length, hint)
		}
	}
	if provider.calls.Load() != 0 {
		t.Fatalf("length-hint paths called provider %d times", provider.calls.Load())
	}
}

func TestTextTranslateExplicitFyWinsOverFlagsAndLinks(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(source string) (int, string) {
		switch source {
		case "-f 123456":
			return http.StatusOK, "参数文本"
		case "[[XPOST_URL_0]]":
			return http.StatusOK, "链接文本 [[XPOST_URL_0]]"
		default:
			return http.StatusOK, "译文内容"
		}
	}
	handler, fake := newFYHandler(t, translator, 20)

	for index, query := range []string{"fy -f 123456", "fy https://x.com/alice/status/123456"} {
		candidate := inlineFY(t, handler, fake, query, "42")
		if candidate == nil {
			t.Fatalf("%q returned no candidate", query)
		}
		if _, ok := candidate["thumbnail_url"]; ok {
			t.Fatalf("%q was treated as an X card result: %#v", query, candidate)
		}
		placeholder := text(objectOf(objectOf(candidate["input_message_content"])["rich_message"])["html"])
		if placeholder == "" {
			t.Fatalf("%q placeholder missing", query)
		}
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-priority-"+string(rune('a'+index))); err != nil {
			t.Fatalf("%q chosen: %v", query, err)
		}
	}
	// The URL-only query is non-prose: it returns the original URL without
	// calling a provider, while the flag-like text still translates.
	sources := provider.sourceSnapshot()
	if len(sources) != 1 || sources[0] != "-f 123456" {
		t.Fatalf("provider sources = %#v", sources)
	}
	foundURL := false
	for _, call := range fake.find("editMessageText") {
		html := text(objectOf(call.payload["rich_message"])["html"])
		if strings.Contains(html, "/api/card") {
			t.Fatalf("fy edit invoked the export card: %#v", call.payload)
		}
		if strings.Contains(html, "XPOST_URL") {
			t.Fatalf("fy edit leaked URL placeholder: %#v", call.payload)
		}
		if strings.Contains(html, "https://x.com/alice/status/123456") {
			foundURL = true
		}
	}
	if !foundURL {
		t.Fatalf("URL-only fy query did not display the original URL: %#v", fake.find("editMessageText"))
	}
}

func TestTextTranslatePreservesInternalWhitespace(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "译文内容" }
	handler, fake := newFYHandler(t, translator, 20)
	queries := []string{"fy  a   b  ", "fy\nline1\nline2"}
	for index, query := range queries {
		candidate := inlineFY(t, handler, fake, query, "42")
		if candidate == nil {
			t.Fatalf("%q returned no candidate", query)
		}
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-space-"+string(rune('a'+index))); err != nil {
			t.Fatalf("%q chosen: %v", query, err)
		}
	}
	sources := provider.sourceSnapshot()
	if len(sources) != 2 || sources[0] != "a   b" || sources[1] != "line1\nline2" {
		t.Fatalf("provider sources = %#v", sources)
	}
	edits := fake.find("editMessageText")
	last := richHTML(edits[len(edits)-1].payload)
	if !strings.Contains(last, "<p>line1</p><p>line2</p>") {
		t.Fatalf("newlines were not preserved in the folded source: %q", last)
	}
}

func TestTextTranslateChosenRichOutputAndDedup(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
	handler, fake := newFYHandler(t, translator, 20)
	const query = "fy Hello world"

	candidate := inlineFY(t, handler, fake, query, "42")
	if candidate == nil {
		t.Fatal("missing candidate")
	}
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-rich"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1", provider.calls.Load())
	}
	if calls := fake.find("editMessageReplyMarkup"); len(calls) != 0 {
		t.Fatalf("fy sent separate keyboard edits: %#v", calls)
	}
	edits := fake.find("editMessageText")
	if len(edits) != 1 {
		t.Fatalf("editMessageText calls = %d, want 1", len(edits))
	}
	final := edits[0].payload
	if final["inline_message_id"] != "im-fy-rich" || payloadIsProgress(final) {
		t.Fatalf("final payload = %#v", final)
	}
	assertEmptyKeyboard(t, final)
	html := richHTML(final)
	labelAt := strings.Index(html, "<p><b>译文</b></p>")
	translatedAt := strings.Index(html, "<p>你好，世界</p>")
	ruleAt := strings.Index(html, "<hr/>")
	originalAt := strings.Index(html, "<p><b>原文</b></p>")
	sourceAt := strings.Index(html, "<p>Hello world</p>")
	if labelAt < 0 || translatedAt < labelAt || ruleAt < translatedAt ||
		originalAt < ruleAt || sourceAt < originalAt || strings.Contains(html, "<details") {
		t.Fatalf("fy rich structure = %q", html)
	}
	for _, forbidden := range []string{"via:", "#", "/api/card", "<img"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("successful fy rich output contains %q: %q", forbidden, html)
		}
	}

	// Replayed chosen updates must not call the Provider or edit twice.
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-rich"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 1 || len(fake.find("editMessageText")) != 1 {
		t.Fatalf("duplicate chosen retranslated or re-edited: provider=%d edits=%d",
			provider.calls.Load(), len(fake.find("editMessageText")))
	}
}

func TestTextTranslateChosenIdenticalSourceAndTranslationShowsOnce(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(source string) (int, string) { return http.StatusOK, source }
	handler, fake := newFYHandler(t, translator, 20)
	const query = "fy 你好"

	candidate := inlineFY(t, handler, fake, query, "42")
	if candidate == nil {
		t.Fatal("missing candidate")
	}
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-same"); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("no final edit")
	}
	html := richHTML(edits[len(edits)-1].payload)
	if strings.Count(html, "你好") != 1 || strings.Contains(html, "<details") ||
		strings.Contains(html, "<p><b>") || strings.Contains(html, "原文") {
		t.Fatalf("identical source/translation must render once: %q", html)
	}
}

func TestTextTranslateChosenIntegrityValidation(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
	handler, fake := newFYHandler(t, translator, 20)

	candidate := inlineFY(t, handler, fake, "fy Hello world", "42")
	if candidate == nil {
		t.Fatal("missing candidate")
	}
	editsBefore := len(fake.find("editMessageText"))
	// Same result id, altered source: hash mismatch.
	if err := chooseFYCandidate(handler, candidate, "fy Goodbye world", "42", "im-fy-tamper"); err != nil {
		t.Fatal(err)
	}
	// Malformed hash and over-cap chosen query are ignored as well.
	tampered := map[string]any{"id": strings.TrimSuffix(text(candidate["id"]), textTranslateHash("Hello world")) + "00000000"}
	if err := chooseFYCandidate(handler, tampered, "fy Hello world", "42", "im-fy-hash"); err != nil {
		t.Fatal(err)
	}
	overCap := strings.Repeat("x", maxInlineQuery)
	if err := chooseFYCandidate(handler, candidate, "fy "+overCap, "42", "im-fy-over"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 0 || len(fake.find("editMessageText")) != editsBefore {
		t.Fatalf("invalid chosen reached provider/telegram: provider=%d edits=%d",
			provider.calls.Load(), len(fake.find("editMessageText"))-editsBefore)
	}
}

func TestTextTranslateChosenRichRejectedFallsBackPlain(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
	handler, fake := newFYHandler(t, translator, 20)
	fake.reject = func(method string, payload map[string]any) bool {
		return method == "editMessageText" && richHTML(payload) != ""
	}
	const query = "fy Hello world"
	candidate := inlineFY(t, handler, fake, query, "42")
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-plain"); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) < 2 {
		t.Fatalf("want rich attempt then plain fallback, got %d edits", len(edits))
	}
	last := edits[len(edits)-1].payload
	if richHTML(last) != "" {
		t.Fatalf("fallback is still rich: %#v", last)
	}
	plain, _ := last["text"].(string)
	if plain != "译文：你好，世界\n\n原文：Hello world" {
		t.Fatalf("plain fallback = %q", plain)
	}
	if strings.Contains(plain, "#") || strings.Contains(plain, "via:") {
		t.Fatalf("plain fallback leaked footer: %q", plain)
	}
	assertEmptyKeyboard(t, last)
}

func TestTextTranslateChosenFailureIsFixedAndPrivate(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusInternalServerError, "" }
	handler, fake := newFYHandler(t, translator, 20)
	const query = "fy PRIVATE-SOURCE-TEXT"
	candidate := inlineFY(t, handler, fake, query, "42")
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-fail"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1", provider.calls.Load())
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("failure produced no edit")
	}
	final := edits[len(edits)-1].payload
	if payloadIsProgress(final) {
		t.Fatalf("failure left progress placeholder: %#v", final)
	}
	assertEmptyKeyboard(t, final)
	html := richHTML(final)
	if !strings.Contains(html, "翻译失败，请稍后重试。") || !traceIDPattern.MatchString(html) {
		t.Fatalf("failure message = %q", html)
	}
	if strings.Contains(html, "PRIVATE-SOURCE-TEXT") || strings.Contains(html, "via:") {
		t.Fatalf("failure leaked source/link: %q", html)
	}
	raw, _ := json.Marshal(final)
	for _, secret := range []string{"PRIVATE-SOURCE-TEXT", "test-provider-secret", strings.TrimRight(handler.cfg.APIBase, "/")} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("failure payload leaked %q: %s", secret, raw)
		}
	}
	match := traceIDPattern.FindString(html)
	if match == "" {
		t.Fatal("failure missing trace id")
	}
	events, ok := handler.cfg.Traces.Snapshot(strings.TrimPrefix(match, "#"))
	if !ok {
		t.Fatalf("failure trace %q is not live", match)
	}
	encoded, _ := json.Marshal(events)
	if strings.Contains(string(encoded), "PRIVATE-SOURCE-TEXT") || strings.Contains(string(encoded), "test-provider-secret") {
		t.Fatalf("trace leaked private content: %s", encoded)
	}
}

func TestTextTranslateChosenFailurePlainFallback(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusInternalServerError, "" }
	handler, fake := newFYHandler(t, translator, 20)
	fake.reject = func(method string, payload map[string]any) bool {
		return method == "editMessageText" && richHTML(payload) != ""
	}
	const query = "fy Private source"
	candidate := inlineFY(t, handler, fake, query, "42")
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-fail-plain"); err != nil {
		t.Fatal(err)
	}
	last := fake.last("editMessageText")
	plain, _ := last["text"].(string)
	if richHTML(last) != "" || !strings.Contains(plain, "翻译失败，请稍后重试。") || !traceIDPattern.MatchString(plain) {
		t.Fatalf("plain failure = %#v", last)
	}
	if strings.Contains(plain, "Private source") {
		t.Fatalf("plain failure leaked source: %q", plain)
	}
	assertEmptyKeyboard(t, last)
}

func TestTextTranslateFinalEditRetriesTelegramRateLimit(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
	rt := &roundTripFake{}
	var richEdits atomic.Int64
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method == "editMessageText" && richHTML(payload) != "" && richEdits.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 0"}`)),
				Request:    req,
			}, nil
		}
		return nil, nil
	}
	handler := newFYHandlerWithClient(t, translator, 20, &http.Client{Transport: rt})
	const query = "fy Hello world"
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "q-rate", "query": query, "from": map[string]any{"id": "42"},
	}}); err != nil {
		t.Fatal(err)
	}
	results, _ := rt.last("answerInlineQuery")["results"].([]any)
	candidate := objectOf(results[0])
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-429"); err != nil {
		t.Fatal(err)
	}
	if richEdits.Load() != 2 {
		t.Fatalf("rich edit attempts = %d, want 2 (429 then retry)", richEdits.Load())
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("Telegram 429 caused Provider retry: calls=%d", provider.calls.Load())
	}
	final := rt.last("editMessageText")
	if html := richHTML(final); !strings.Contains(html, "你好，世界") || payloadIsProgress(final) {
		t.Fatalf("final after 429 retry = %q", html)
	}
	assertEmptyKeyboard(t, final)
}

func TestTextTranslateFinalNotModifiedIsSuccess(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
	rt := &roundTripFake{}
	var richEdits atomic.Int64
	rt.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method == "editMessageText" && richHTML(payload) != "" {
			richEdits.Add(1)
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: message is not modified"}`)),
				Request:    req,
			}, nil
		}
		return nil, nil
	}
	handler := newFYHandlerWithClient(t, translator, 20, &http.Client{Transport: rt})
	const query = "fy Hello world"
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "q-same", "query": query, "from": map[string]any{"id": "42"},
	}}); err != nil {
		t.Fatal(err)
	}
	results, _ := rt.last("answerInlineQuery")["results"].([]any)
	candidate := objectOf(results[0])
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-same-edit"); err != nil {
		t.Fatal(err)
	}
	if richEdits.Load() != 1 {
		t.Fatalf("not-modified success triggered extra edits: %d", richEdits.Load())
	}
	calls := rt.find("editMessageText")
	if len(calls) != 1 || strings.Contains(richHTML(calls[0].payload), "翻译失败") {
		t.Fatalf("not-modified was treated as failure: %#v", calls)
	}
}

func TestTextTranslateProgressEditUsesProgressTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		providerTransport := &roundTripFake{handle: func(req *http.Request, _ string, _ map[string]any) (*http.Response, error) {
			time.Sleep(progressInterval + time.Second)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"你好，世界"}}]}`)),
				Request:    req,
			}, nil
		}}
		translator := translate.New(translate.Config{
			Base: "https://provider.test/v1", Key: "test-key", Model: "test-model",
			Timeout: 30 * time.Second, Client: &http.Client{Transport: providerTransport},
		})
		telegramTransport := &roundTripFake{}
		progressErr := make(chan error, 1)
		telegramTransport.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
			if method == "editMessageText" && payloadIsProgress(payload) {
				<-req.Context().Done()
				err := req.Context().Err()
				progressErr <- err
				return nil, err
			}
			return nil, nil
		}
		handler := newFYHandlerWithClient(t, translator, 20, &http.Client{Transport: telegramTransport})
		const query = "fy Hello world"
		if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
			"id": "q-progress-timeout", "query": query, "from": map[string]any{"id": "42"},
		}}); err != nil {
			t.Fatal(err)
		}
		results, _ := telegramTransport.last("answerInlineQuery")["results"].([]any)
		candidate := objectOf(results[0])
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-progress-timeout"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-progressErr:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("progress edit context error = %v, want deadline exceeded", err)
			}
		default:
			t.Fatal("chosen translation never issued a progress edit")
		}
		final := telegramTransport.last("editMessageText")
		if html := richHTML(final); !strings.Contains(html, "你好，世界") || payloadIsProgress(final) {
			t.Fatalf("final edit after bounded progress = %q", html)
		}
		assertEmptyKeyboard(t, final)
		// The abandoned edit may still be applied, so the final one is repeated.
		time.Sleep(time.Minute)
		if last := richHTML(telegramTransport.last("editMessageText")); last != richHTML(final) {
			t.Fatalf("repair edit = %q, want the same final document", last)
		}
	})
}

func TestTextTranslateChosenTimeoutShowsFailure(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 30*time.Millisecond)
	provider.delay = func(ctx context.Context) {
		<-ctx.Done()
	}
	handler, fake := newFYHandler(t, translator, 20)
	const query = "fy timeout source"
	candidate := inlineFY(t, handler, fake, query, "42")
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-timeout"); err != nil {
		t.Fatal(err)
	}
	final := fake.last("editMessageText")
	if final == nil || payloadIsProgress(final) {
		t.Fatalf("timeout left placeholder: %#v", final)
	}
	html := richHTML(final)
	if !strings.Contains(html, "翻译失败，请稍后重试。") || !traceIDPattern.MatchString(html) {
		t.Fatalf("timeout failure = %q", html)
	}
	assertEmptyKeyboard(t, final)
}

func TestTextTranslatePerUserRateLimit(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(source string) (int, string) {
		switch source {
		case "one":
			return http.StatusOK, "译文一"
		case "two":
			return http.StatusOK, "译文二"
		case "three":
			return http.StatusOK, "译文三"
		case "four":
			return http.StatusOK, "译文四"
		default:
			return http.StatusOK, "译文五"
		}
	}
	handler, fake := newFYHandler(t, translator, 2)
	now := time.Unix(1000, 0)
	handler.fyLimiter.now = func() time.Time { return now }

	queries := []string{"fy one", "fy two", "fy three"}
	candidates := make([]map[string]any, len(queries))
	for i, query := range queries {
		candidates[i] = inlineFY(t, handler, fake, query, "user-1")
		if candidates[i] == nil {
			t.Fatalf("%q returned no candidate before limit", query)
		}
	}
	for i := range 2 {
		if err := chooseFYCandidate(handler, candidates[i], queries[i], "user-1", "im-limit-"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	if provider.calls.Load() != 2 {
		t.Fatalf("provider calls after two choices = %d, want 2", provider.calls.Load())
	}
	// Third chosen candidate exceeds the shared bucket: no Provider call.
	if err := chooseFYCandidate(handler, candidates[2], queries[2], "user-1", "im-limit-c"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 2 {
		t.Fatalf("rate-limited chosen called provider: %d", provider.calls.Load())
	}
	last := fake.last("editMessageText")
	if html := richHTML(last); !strings.Contains(html, "翻译请求过于频繁，请稍后再试。") || !traceIDPattern.MatchString(html) {
		t.Fatalf("rate-limited chosen error = %q", html)
	}
	assertEmptyKeyboard(t, last)
	// The inline preview now sees the exhausted bucket and returns a static hint.
	beforeAnswers := len(fake.find("answerInlineQuery"))
	hint := inlineFY(t, handler, fake, "fy next", "user-1")
	if hint == nil || len(fake.find("answerInlineQuery")) != beforeAnswers+1 {
		t.Fatal("rate-limited inline did not produce a hint")
	}
	if body := text(objectOf(hint["input_message_content"])["message_text"]); !strings.Contains(body, "翻译请求过于频繁") {
		t.Fatalf("inline rate hint = %#v", hint)
	}
	if _, keyboard := hint["reply_markup"]; keyboard {
		t.Fatalf("rate-limit hint must not carry a keyboard: %#v", hint)
	}
	// A different user has an independent bucket.
	other := inlineFY(t, handler, fake, "fy four", "user-2")
	if other == nil {
		t.Fatal("second user was limited by the first user's bucket")
	}
	if err := chooseFYCandidate(handler, other, "fy four", "user-2", "im-limit-other"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 3 {
		t.Fatalf("second user provider calls = %d, want 3", provider.calls.Load())
	}
	// After one minute the first user's bucket recovers.
	now = now.Add(time.Minute + time.Second)
	recovered := inlineFY(t, handler, fake, "fy five", "user-1")
	if recovered == nil {
		t.Fatal("user bucket did not recover after window")
	}
	if body := text(objectOf(objectOf(recovered["input_message_content"])["rich_message"])["html"]); body == "" {
		t.Fatalf("recovered candidate = %#v", recovered)
	}
	// A restarted handler starts with an empty limiter.
	restarted, _ := newFYHandler(t, translator, 2)
	if restarted.fyLimiter.Allowed("user-1") != true {
		t.Fatal("fresh handler must start with an empty bucket")
	}
}

func TestTextTranslateDefaultLimit(t *testing.T) {
	translator, _ := newTextTranslateProvider(t, 0)
	handler, _ := newFYHandler(t, translator, 0)
	if handler.fyLimiter.limit != 6 {
		t.Fatalf("default per-minute limit = %d, want 6", handler.fyLimiter.limit)
	}
}

func TestTextTranslateCallbackNoopHasNoEffect(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
	handler, fake := newFYHandler(t, translator, 20)
	if err := handler.Handle(context.Background(), map[string]any{
		"callback_query": map[string]any{
			"id": "cb-fy-noop", "data": "fy:noop", "inline_message_id": "im-fy-noop",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if fake.last("answerCallbackQuery") == nil {
		t.Fatal("noop callback was not acknowledged")
	}
	if len(fake.find("editMessageText")) != 0 || len(fake.find("editMessageReplyMarkup")) != 0 || provider.calls.Load() != 0 {
		t.Fatal("noop callback had unintended side effects")
	}
}

// Ensure logging stays silent about the user's source text and the translation.
func TestTextTranslateLogsExcludeContent(t *testing.T) {
	// The helper uses the shared logger; capture it for this test.
	t.Setenv("LOG_LEVEL", "debug")
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "秘密译文内容" }
	handler, fake := newFYHandler(t, translator, 20)
	var logs bytes.Buffer
	previous := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	const query = "fy SECRET-SOURCE-TOKEN"
	candidate := inlineFY(t, handler, fake, query, "42")
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-log"); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, forbidden := range []string{"SECRET-SOURCE-TOKEN", "秘密译文内容", "test-provider-secret"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("logs leaked %q:\n%s", forbidden, out)
		}
	}
}

func captureFyLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	t.Setenv(logging.LevelEnv, "debug")
	t.Setenv(logging.FormatEnv, "json")
	var logs bytes.Buffer
	previous := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	return &logs
}

func traceDetails(t *testing.T, store *trace.Store, id string) []string {
	t.Helper()
	events, ok := store.Snapshot(id)
	if !ok {
		t.Fatalf("trace %q not recorded", id)
	}
	details := make([]string, 0, len(events))
	for _, event := range events {
		details = append(details, event.Detail)
	}
	return details
}

func assertDetailsContain(t *testing.T, details []string, want string) {
	t.Helper()
	for _, detail := range details {
		if strings.Contains(detail, want) {
			return
		}
	}
	t.Fatalf("trace missing %q: %#v", want, details)
}

func TestTranslateFailureFields(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		output     string
		wantReason string
		wantClass  string
	}{
		{"empty output", nil, "  ", "empty_output", "empty_output"},
		{"completed", nil, "你好", "completed", "none"},
		{"deadline", context.DeadlineExceeded, "", "translate_failed", "timeout"},
		{"canceled", context.Canceled, "", "translate_failed", "canceled"},
		{"all providers last class", &translate.AllProvidersFailedError{
			Summary: "providers=2 attempts=3 group=g/g provider=a/A attempts=2 error_class=server_error; group=g/g provider=b/B attempts=1 error_class=auth",
		}, "", "translate_failed", "auth"},
		{"all providers timeout", &translate.AllProvidersFailedError{
			Summary: "providers=1 attempts=1 group=g/g provider=a/A attempts=1 error_class=timeout",
		}, "", "translate_failed", "timeout"},
		{"all providers unknown class", &translate.AllProvidersFailedError{
			Summary: "providers=1 attempts=1 group=g/g provider=a/A attempts=1 error_class=SECRET-RAW",
		}, "", "translate_failed", "all_providers_failed"},
		{"other error", errors.New("SECRET-RAW error text"), "", "translate_failed", "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, class := translateFailureFields(tc.err, tc.output)
			if reason != tc.wantReason || class != tc.wantClass {
				t.Fatalf("translateFailureFields = (%q, %q), want (%q, %q)", reason, class, tc.wantReason, tc.wantClass)
			}
			if strings.Contains(reason, "SECRET") || strings.Contains(class, "SECRET") {
				t.Fatalf("fields leaked raw error: reason=%q class=%q", reason, class)
			}
		})
	}
}

func TestTextTranslateTranslationFailureLogsAndTrace(t *testing.T) {
	t.Run("chosen provider error", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusInternalServerError, "" }
		handler, fake := newFYHandler(t, translator, 20)
		const query = "fy SECRET-CHOSEN-SOURCE"
		candidate := inlineFY(t, handler, fake, query, "42")
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-fail-log"); err != nil {
			t.Fatal(err)
		}
		html := richHTML(fake.last("editMessageText"))
		match := traceIDPattern.FindString(html)
		if match == "" {
			t.Fatalf("failure missing trace id: %q", html)
		}
		details := traceDetails(t, handler.cfg.Traces, strings.TrimPrefix(match, "#"))
		assertDetailsContain(t, details, "translate failed reason=translate_failed error_class=server_error")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate failed"`,
			`"lane":"chosen"`,
			`"reason":"translate_failed"`,
			`"error_class":"server_error"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		for _, forbidden := range []string{"SECRET-CHOSEN-SOURCE", "test-provider-secret"} {
			if strings.Contains(logText, forbidden) {
				t.Fatalf("logs leaked %q: %s", forbidden, logText)
			}
		}
	})

	t.Run("chosen rate limited", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
		handler, fake := newFYHandler(t, translator, 1)
		const query = "fy SECRET-RATE-SOURCE"
		candidate := inlineFY(t, handler, fake, query, "42")
		handler.fyLimiter = newTextTranslateLimiter(1)
		if !handler.fyLimiter.Allow("42") {
			t.Fatal("failed to consume rate limit slot")
		}
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-rate-log"); err != nil {
			t.Fatal(err)
		}
		html := richHTML(fake.last("editMessageText"))
		match := traceIDPattern.FindString(html)
		if match == "" {
			t.Fatalf("rate limit missing trace id: %q", html)
		}
		details := traceDetails(t, handler.cfg.Traces, strings.TrimPrefix(match, "#"))
		assertDetailsContain(t, details, "chosen rate limited reason=rate_limited")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate rate limited"`,
			`"lane":"chosen"`,
			`"reason":"rate_limited"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		if strings.Contains(logText, "SECRET-RATE-SOURCE") {
			t.Fatalf("logs leaked source: %s", logText)
		}
	})

	t.Run("inline rate limited", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, _ := newTextTranslateProvider(t, 0)
		handler, _ := newFYHandler(t, translator, 1)
		handler.fyLimiter = newTextTranslateLimiter(1)
		handler.fyLimiter.Allow("42")
		store := trace.NewStore(10, 20)
		traceID := store.Start()
		ctx := store.ToContext(context.Background(), traceID)
		if err := handler.answerTextTranslateInline(ctx, map[string]any{
			"from": map[string]any{"id": "42"},
		}, "q-rate", "fy SECRET-INLINE-SOURCE", "SECRET-INLINE-SOURCE"); err != nil {
			t.Fatal(err)
		}
		details := traceDetails(t, store, traceID)
		assertDetailsContain(t, details, "inline rate limited reason=rate_limited")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate rate limited"`,
			`"lane":"inline"`,
			`"reason":"rate_limited"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		if strings.Contains(logText, "SECRET-INLINE-SOURCE") {
			t.Fatalf("logs leaked source: %s", logText)
		}
	})

	t.Run("chosen translator unavailable", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
		handler, fake := newFYHandler(t, translator, 20)
		const query = "fy SECRET-UNAVAILABLE-SOURCE"
		candidate := inlineFY(t, handler, fake, query, "42")
		handler.svc = service.New(service.Config{})
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-unavailable-log"); err != nil {
			t.Fatal(err)
		}
		html := richHTML(fake.last("editMessageText"))
		match := traceIDPattern.FindString(html)
		if match == "" {
			t.Fatalf("unavailable missing trace id: %q", html)
		}
		details := traceDetails(t, handler.cfg.Traces, strings.TrimPrefix(match, "#"))
		assertDetailsContain(t, details, "translator unavailable reason=translator_unavailable")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate unavailable"`,
			`"lane":"chosen"`,
			`"reason":"translator_unavailable"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		if strings.Contains(logText, "SECRET-UNAVAILABLE-SOURCE") {
			t.Fatalf("logs leaked source: %s", logText)
		}
	})

	t.Run("chosen edit failed", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
		rt := &roundTripFake{handle: func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
			if method != "editMessageText" {
				return nil, nil
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"content-type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"Bad Request: SECRET-RAW-API-DESCRIPTION"}`)),
				Request:    req,
			}, nil
		}}
		handler := newFYHandlerWithClient(t, translator, 20, &http.Client{Transport: rt})
		store := trace.NewStore(10, 20)
		traceID := store.Start()
		ctx := store.ToContext(context.Background(), traceID)
		const source = "SECRET-EDIT-SOURCE"
		chosen := map[string]any{
			"result_id": textTranslateResultID("", textTranslateHash(source)),
			"query":     "fy " + source,
			"from":      map[string]any{"id": "42"},
		}
		if err := handler.handleChosenTextTranslate(ctx, chosen, "im-fy-edit-fail"); err == nil {
			t.Fatal("edit failure returned nil")
		}
		details := traceDetails(t, store, traceID)
		assertDetailsContain(t, details, "edit failed reason=edit_failed error_class=bad_request")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate edit failed"`,
			`"lane":"chosen"`,
			`"reason":"edit_failed"`,
			`"error_class":"bad_request"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		for _, forbidden := range []string{"SECRET-EDIT-SOURCE", "SECRET-RAW-API-DESCRIPTION", "test-provider-secret"} {
			if strings.Contains(logText, forbidden) {
				t.Fatalf("logs leaked %q: %s", forbidden, logText)
			}
		}
	})
}

func TestTextTranslateChatFailureLogsAndTrace(t *testing.T) {
	t.Run("chat provider error", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusInternalServerError, "" }
		handler, fake := newFYHandler(t, translator, 20)
		store := trace.NewStore(10, 20)
		traceID := store.Start()
		ctx := store.ToContext(context.Background(), traceID)
		const source = "SECRET-CHAT-SOURCE"
		if err := handler.handleMessageTranslate(ctx, "42", "42", "42", source); err != nil {
			t.Fatal(err)
		}
		details := traceDetails(t, store, traceID)
		assertDetailsContain(t, details, "translate failed reason=translate_failed error_class=server_error")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate failed"`,
			`"lane":"chat"`,
			`"reason":"translate_failed"`,
			`"error_class":"server_error"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		if strings.Contains(logText, source) || strings.Contains(logText, "test-provider-secret") {
			t.Fatalf("logs leaked content/key: %s", logText)
		}
		if len(fake.find("sendRichMessage")) == 0 {
			t.Fatal("chat translation did not attempt placeholder")
		}
	})

	t.Run("chat rate limited", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
		handler, _ := newFYHandler(t, translator, 1)
		handler.fyLimiter.Allow("42")
		store := trace.NewStore(10, 20)
		traceID := store.Start()
		ctx := store.ToContext(context.Background(), traceID)
		if err := handler.handleMessageTranslate(ctx, "42", "42", "42", "SECRET-CHAT-RATE"); err != nil {
			t.Fatal(err)
		}
		details := traceDetails(t, store, traceID)
		assertDetailsContain(t, details, "chat rate limited reason=rate_limited")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate rate limited"`,
			`"lane":"chat"`,
			`"reason":"rate_limited"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		if strings.Contains(logText, "SECRET-CHAT-RATE") {
			t.Fatalf("logs leaked source: %s", logText)
		}
	})

	t.Run("chat translator unavailable", func(t *testing.T) {
		logs := captureFyLogs(t)
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
		handler, _ := newFYHandler(t, translator, 20)
		handler.svc = service.New(service.Config{})
		store := trace.NewStore(10, 20)
		traceID := store.Start()
		ctx := store.ToContext(context.Background(), traceID)
		if err := handler.handleMessageTranslate(ctx, "42", "42", "42", "SECRET-CHAT-UNAVAILABLE"); err != nil {
			t.Fatal(err)
		}
		details := traceDetails(t, store, traceID)
		assertDetailsContain(t, details, "translator unavailable reason=translator_unavailable")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate unavailable"`,
			`"lane":"chat"`,
			`"reason":"translator_unavailable"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		if strings.Contains(logText, "SECRET-CHAT-UNAVAILABLE") {
			t.Fatalf("logs leaked source: %s", logText)
		}
	})

	t.Run("chat rich over budget", func(t *testing.T) {
		logs := captureFyLogs(t)
		store := trace.NewStore(10, 20)
		traceID := store.Start()
		ctx := store.ToContext(context.Background(), traceID)
		document := "<p>" + strings.Repeat("中", 11000) + " SECRET-DOC</p>"
		logRichOverBudget(ctx, "chat", document)
		details := traceDetails(t, store, traceID)
		assertDetailsContain(t, details, "rich output over budget reason=rich_over_budget lane=chat")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"text translate rich over budget"`,
			`"lane":"chat"`,
			`"reason":"rich_over_budget"`,
			`"bytes":` + fmt.Sprint(len(document)),
			`"runes":` + fmt.Sprint(len([]rune(document))),
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %q: %s", want, logText)
			}
		}
		for _, forbidden := range []string{"SECRET-DOC", "中中中中中中"} {
			if strings.Contains(logText, forbidden) {
				t.Fatalf("logs leaked %q: %s", forbidden, logText)
			}
		}
	})
}
func TestTranslateSourceFromMessageBoundaries(t *testing.T) {
	cases := []struct {
		name   string
		msg    map[string]any
		want   string
		status int
	}{
		{"nil message", nil, "", translateSourceEmpty},
		{"empty text", map[string]any{"text": "   \n\t"}, "", translateSourceEmpty},
		{"text at limit", map[string]any{"text": strings.Repeat("a", maxTextTranslateSourceRunes)}, strings.Repeat("a", maxTextTranslateSourceRunes), translateSourceOK},
		{"text over limit", map[string]any{"text": strings.Repeat("a", maxTextTranslateSourceRunes+1)}, "", translateSourceTooLong},
		{"caption at limit", map[string]any{"caption": strings.Repeat("c", maxCaptionTranslateSourceRunes)}, strings.Repeat("c", maxCaptionTranslateSourceRunes), translateSourceOK},
		{"caption over limit", map[string]any{"caption": strings.Repeat("c", maxCaptionTranslateSourceRunes+1)}, "", translateSourceTooLong},
		{"text preferred over caption", map[string]any{"text": "  text  ", "caption": "caption"}, "text", translateSourceOK},
		{"empty text falls back to caption", map[string]any{"text": "  ", "caption": " caption\n "}, "caption", translateSourceOK},
		{"outer whitespace trimmed internal kept", map[string]any{"text": "  line1\n  line2  "}, "line1\n  line2", translateSourceOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, status := translateSourceFromMessage(tc.msg)
			if got != tc.want || status != tc.status {
				t.Fatalf("translateSourceFromMessage = (%q, %d), want (%q, %d)", got, status, tc.want, tc.status)
			}
		})
	}
}
