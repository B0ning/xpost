package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/upstream"
)

const guestTestUsername = replyTestBotUsername

func guestUpdate(updateID, queryID string, message map[string]any) map[string]any {
	if queryID != "" {
		message["guest_query_id"] = queryID
	}
	update := map[string]any{"guest_message": message}
	if updateID != "" {
		update["update_id"] = json.Number(updateID)
	}
	return update
}

func guestTriggerMessage(id, chatID, chatType, text string, target map[string]any) map[string]any {
	message := replyMessage(id, chatID, chatType, "1001", text)
	if target != nil {
		message["reply_to_message"] = target
	}
	return message
}

func guestMentionTrigger(id, chatID, chatType, text string, target map[string]any) map[string]any {
	message := guestTriggerMessage(id, chatID, chatType, text, target)
	if token := "@" + guestTestUsername; strings.Contains(text, token) {
		message["entities"] = []any{entitySpan(text, token, "mention")}
	}
	return message
}

func guestValidTrigger(id, chatID, chatType, queryID string) map[string]any {
	message := guestMentionTrigger(id, chatID, chatType, "@"+guestTestUsername,
		replyTarget("1001", chatID, "https://x.com/alice/status/123456"))
	message["guest_query_id"] = queryID
	return message
}

func guestCalls(fake *telegramFake) []telegramCall {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return append([]telegramCall(nil), fake.calls...)
}

func guestResultObject(t *testing.T, payload map[string]any) map[string]any {
	t.Helper()
	if _, isArray := payload["result"].([]any); isArray {
		t.Fatalf("answerGuestQuery payload has results array, not single result: %#v", payload)
	}
	result, ok := payload["result"].(map[string]any)
	if !ok {
		t.Fatalf("answerGuestQuery payload missing result object: %#v", payload)
	}
	if result["type"] != "article" {
		t.Fatalf("guest result is not an article: %#v", result)
	}
	if _, ok := result["reply_markup"]; ok {
		t.Fatalf("guest result must not carry reply_markup: %#v", result)
	}
	content, ok := result["input_message_content"].(map[string]any)
	if !ok {
		t.Fatalf("guest result missing input_message_content: %#v", result)
	}
	if _, ok := content["rich_message"]; ok {
		t.Fatalf("guest placeholder must stay plain text: %#v", content)
	}
	preview, _ := content["link_preview_options"].(map[string]any)
	if preview == nil || preview["is_disabled"] != true {
		t.Fatalf("guest result must disable link preview: %#v", content)
	}
	return result
}

func guestAnswerPayload(t *testing.T, calls []telegramCall, queryID string) map[string]any {
	t.Helper()
	if len(calls) == 0 || calls[0].method != "answerGuestQuery" {
		t.Fatalf("first guest API call is not answerGuestQuery: %#v", calls)
	}
	payload := calls[0].payload
	if payload["guest_query_id"] != queryID {
		t.Fatalf("guest_query_id = %#v, want %q", payload["guest_query_id"], queryID)
	}
	for _, key := range []string{"chat_id", "reply_parameters", "reply_markup"} {
		if _, ok := payload[key]; ok {
			t.Fatalf("answerGuestQuery payload contains %s: %#v", key, payload)
		}
	}
	return payload
}

func assertGuestFixedError(t *testing.T, env *replyTestEnv, update map[string]any, queryID string, forbidden ...string) {
	t.Helper()
	err, events := handleWithTraceCount(env, update)
	if err != nil {
		t.Fatalf("guest rejection returned error: %v", err)
	}
	if events != 0 {
		t.Fatalf("guest rejection wrote %d trace event(s)", events)
	}
	calls := guestCalls(env.fake)
	if len(calls) != 1 {
		t.Fatalf("guest rejection calls = %#v, want answerGuestQuery only", calls)
	}
	payload := guestAnswerPayload(t, calls, queryID)
	result := guestResultObject(t, payload)
	content := result["input_message_content"].(map[string]any)
	if content["message_text"] != unsupportedReplyText {
		t.Fatalf("fixed guest error = %#v, want %q", content["message_text"], unsupportedReplyText)
	}
	rawResult, _ := json.Marshal(result)
	for _, term := range append([]string{"http", "x.com", "twitter.com", "via", "#", "123456"}, forbidden...) {
		if term != "" && strings.Contains(string(rawResult), term) {
			t.Fatalf("guest fixed error leaked %q: %s", term, rawResult)
		}
	}
	if got := env.upstreamHits.Load(); got != 0 {
		t.Fatalf("guest rejection upstream calls = %d, want 0", got)
	}
	if got := env.translatorProvider.calls.Load(); got != 0 {
		t.Fatalf("guest rejection translator calls = %d, want 0", got)
	}
}

func assertGuestIgnored(t *testing.T, env *replyTestEnv, update map[string]any) {
	t.Helper()
	err, events := handleWithTraceCount(env, update)
	if err != nil {
		t.Fatalf("ignored guest update returned error: %v", err)
	}
	if events != 0 {
		t.Fatalf("ignored guest update wrote %d trace event(s)", events)
	}
	if calls := guestCalls(env.fake); len(calls) != 0 {
		t.Fatalf("ignored guest update called API: %#v", calls)
	}
	if got := env.upstreamHits.Load(); got != 0 {
		t.Fatalf("ignored guest update upstream calls = %d", got)
	}
}

func assertGuestPlaceholderAnswer(t *testing.T, env *replyTestEnv, queryID string) map[string]any {
	t.Helper()
	calls := guestCalls(env.fake)
	if len(calls) == 0 || calls[0].method != "answerGuestQuery" {
		t.Fatalf("guest success did not start with answerGuestQuery: %#v", calls)
	}
	payload := guestAnswerPayload(t, calls, queryID)
	result := guestResultObject(t, payload)
	content := result["input_message_content"].(map[string]any)
	if content["message_text"] != guestPlaceholderText {
		t.Fatalf("guest placeholder text = %#v, want %q", content["message_text"], guestPlaceholderText)
	}
	rawResult, _ := json.Marshal(result)
	for _, forbidden := range []string{"http", "x.com", "twitter.com", "status/", "123456", "#", "via", "rich_message", "chat_id"} {
		if strings.Contains(string(rawResult), forbidden) {
			t.Fatalf("guest placeholder leaked %q: %s", forbidden, rawResult)
		}
	}
	if calls[0].method != "answerGuestQuery" {
		t.Fatalf("guest first call = %s", calls[0].method)
	}
	return result
}

func assertGuestApiCalls(t *testing.T, env *replyTestEnv, inlineMessageID string) []telegramCall {
	t.Helper()
	calls := guestCalls(env.fake)
	if len(calls) == 0 {
		t.Fatal("guest success made no API calls")
	}
	answerCount := 0
	editCount := 0
	for index, call := range calls {
		switch call.method {
		case "answerGuestQuery":
			answerCount++
			if index != 0 {
				t.Fatalf("answerGuestQuery must be the first and only answer: %#v", calls)
			}
		case "editMessageText", "editMessageMedia":
			editCount++
			if call.payload["inline_message_id"] != inlineMessageID {
				t.Fatalf("guest edit %s missing inline_message_id: %#v", call.method, call.payload)
			}
			if _, ok := call.payload["chat_id"]; ok {
				t.Fatalf("guest edit %s targeted chat.id: %#v", call.method, call.payload)
			}
			if _, ok := call.payload["message_id"]; ok {
				t.Fatalf("guest edit %s targeted chat message_id: %#v", call.method, call.payload)
			}
			markup, _ := call.payload["reply_markup"].(map[string]any)
			keyboard, _ := markup["inline_keyboard"].([]any)
			if len(keyboard) != 0 {
				t.Fatalf("guest edit %s carried a keyboard: %#v", call.method, call.payload)
			}
		default:
			t.Fatalf("unexpected guest API method %s: %#v", call.method, call.payload)
		}
	}
	if answerCount != 1 {
		t.Fatalf("answerGuestQuery calls = %d, want exactly 1", answerCount)
	}
	if editCount == 0 {
		t.Fatal("guest success never edited the inline placeholder")
	}
	return calls
}

func TestGuestStatusSuccessAndSharedDedup(t *testing.T) {
	env := newReplyTestEnv(t)
	queryID := "guest-query-status-1"
	trigger := guestValidTrigger("2001", "-1001", "supergroup", queryID)
	update := guestUpdate("1000", "", trigger)
	err, events := handleWithTraceCount(env, update)
	if err != nil {
		t.Fatalf("guest handle: %v", err)
	}
	if events == 0 {
		t.Fatal("guest success did not create trace events")
	}
	assertGuestPlaceholderAnswer(t, env, queryID)
	calls := assertGuestApiCalls(t, env, "guest-ms-1")
	if len(calls) < 2 {
		t.Fatalf("guest calls = %#v", calls)
	}
	final := env.fake.last("editMessageText")
	if final == nil {
		t.Fatal("guest never wrote final rich message")
	}
	html := richHTML(final)
	if !strings.Contains(html, "hello world") || !strings.Contains(html, "你好，世界") {
		t.Fatalf("guest final rich missing content/translation: %q", html)
	}
	if !strings.Contains(html, `<a href="https://x.com/alice/status/123456">`) {
		t.Fatalf("guest final rich lost source link: %q", html)
	}
	match := traceRef.FindStringSubmatch(html)
	if match == nil {
		t.Fatalf("guest final rich missing trace id: %q", html)
	}
	rawTrace, ok := env.store.Lookup(match[1])
	if !ok {
		t.Fatalf("guest trace %q not found", match[1])
	}
	traceText := string(rawTrace)
	if !strings.Contains(traceText, "kind=guest_message") || !strings.Contains(traceText, "answerGuestQuery") ||
		!strings.Contains(traceText, "terminal outcome=accepted") {
		t.Fatalf("guest trace missing placeholder or delivery terminal: %s", traceText)
	}
	for _, forbidden := range []string{queryID, "hello world", "https://x.com/alice/status/123456", "-1001"} {
		if strings.Contains(traceText, forbidden) {
			t.Fatalf("guest trace leaked %q: %s", forbidden, traceText)
		}
	}
	if env.upstreamHits.Load() == 0 || env.translatorProvider.calls.Load() == 0 {
		t.Fatalf("guest success did not reuse upstream/translator: hits=%d translate=%d",
			env.upstreamHits.Load(), env.translatorProvider.calls.Load())
	}

	// update_id retry: no second answer or edit.
	before := len(guestCalls(env.fake))
	if err := env.handler.Handle(context.Background(), update); err != nil {
		t.Fatal(err)
	}
	if got := len(guestCalls(env.fake)); got != before {
		t.Fatalf("duplicate update made calls: before=%d after=%d", before, got)
	}

	// Same trigger message with a different guest_query_id is suppressed by the
	// shared message:<chat.id>:<message_id> key.
	next := guestUpdate("1001", "", trigger)
	next["guest_message"].(map[string]any)["guest_query_id"] = "guest-query-status-2"
	if err := env.handler.Handle(context.Background(), next); err != nil {
		t.Fatalf("duplicate trigger message: %v", err)
	}
	if got := len(guestCalls(env.fake)); got != before {
		t.Fatalf("shared trigger dedup made calls: before=%d after=%d", before, got)
	}

	// Same guest_query_id with a different trigger message is suppressed too.
	other := guestValidTrigger("2002", "-1001", "supergroup", queryID)
	otherUpdate := guestUpdate("1002", "", other)
	if err := env.handler.Handle(context.Background(), otherUpdate); err != nil {
		t.Fatalf("duplicate guest query: %v", err)
	}
	if got := len(guestCalls(env.fake)); got != before {
		t.Fatalf("guest_query_id dedup made calls: before=%d after=%d", before, got)
	}
}

func TestGuestPrivateMentionOnlyAndMentionVariants(t *testing.T) {
	t.Run("private mention only", func(t *testing.T) {
		env := newReplyTestEnv(t)
		queryID := "guest-private-1"
		trigger := guestValidTrigger("2001", "42", "private", queryID)
		if err := env.handler.Handle(context.Background(), guestUpdate("1100", "", trigger)); err != nil {
			t.Fatal(err)
		}
		assertGuestPlaceholderAnswer(t, env, queryID)
		assertGuestApiCalls(t, env, "guest-ms-1")
		if env.fake.last("editMessageText") == nil {
			t.Fatal("private guest trigger did not deliver")
		}
	})

	t.Run("text_mention", func(t *testing.T) {
		env := newReplyTestEnv(t)
		queryID := "guest-text-mention-1"
		text := "Xpost Bot"
		trigger := guestTriggerMessage("2001", "-1001", "supergroup", text,
			replyTarget("1001", "-1001", "https://x.com/alice/status/123456"))
		trigger["entities"] = []any{spanEntityWithOptions(text, text, "text_mention", map[string]any{
			"user": map[string]any{"id": json.Number("777"), "username": guestTestUsername, "is_bot": true},
		})}
		if err := env.handler.Handle(context.Background(), guestUpdate("1101", queryID, trigger)); err != nil {
			t.Fatal(err)
		}
		assertGuestPlaceholderAnswer(t, env, queryID)
		assertGuestApiCalls(t, env, "guest-ms-1")
	})

	t.Run("bot_command suffix", func(t *testing.T) {
		env := newReplyTestEnv(t)
		queryID := "guest-command-1"
		text := "/parse@" + guestTestUsername
		trigger := guestTriggerMessage("2001", "-1001", "supergroup", text,
			replyTarget("1001", "-1001", "https://x.com/alice/status/123456"))
		trigger["entities"] = []any{entitySpan(text, text, "bot_command")}
		if err := env.handler.Handle(context.Background(), guestUpdate("1102", queryID, trigger)); err != nil {
			t.Fatal(err)
		}
		assertGuestPlaceholderAnswer(t, env, queryID)
		assertGuestApiCalls(t, env, "guest-ms-1")
	})

	t.Run("raw mention without entities", func(t *testing.T) {
		env := newReplyTestEnv(t)
		queryID := "guest-raw-mention-1"
		trigger := guestTriggerMessage("2001", "-1001", "supergroup", "@"+guestTestUsername,
			replyTarget("1001", "-1001", "https://x.com/alice/status/123456"))
		if err := env.handler.Handle(context.Background(), guestUpdate("1103", queryID, trigger)); err != nil {
			t.Fatal(err)
		}
		assertGuestPlaceholderAnswer(t, env, queryID)
		assertGuestApiCalls(t, env, "guest-ms-1")
	})
}

func TestGuestArticleSuccess(t *testing.T) {
	handler, fake, traces := newArticleHandler(t,
		`<a href="https://x.com/alice/status/2129747980282737127">the post</a>`)
	handler.cfg.BotUsername = guestTestUsername
	link := "https://x.com/i/article/" + testArticleID
	trigger := guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
		replyTarget("1001", "-1001", link))
	queryID := "guest-article-1"
	if err := handler.Handle(context.Background(), guestUpdate("1200", queryID, trigger)); err != nil {
		t.Fatal(err)
	}
	ans := fake.find("answerGuestQuery")
	if len(ans) != 1 || ans[0].payload["guest_query_id"] != queryID {
		t.Fatalf("article answerGuestQuery = %#v", ans)
	}
	if _, ok := ans[0].payload["chat_id"]; ok {
		t.Fatalf("article answerGuestQuery carried chat_id: %#v", ans[0].payload)
	}
	final := fake.last("editMessageText")
	if final == nil || final["inline_message_id"] != "guest-ms-1" {
		t.Fatalf("article final edit = %#v", final)
	}
	html := richHTML(final)
	if !strings.Contains(html, "年末总结") || !strings.Contains(html, "<a href=\""+link+"\">") {
		t.Fatalf("article guest final wrong: %q", html)
	}
	if !traceIDPattern.MatchString(html) {
		t.Fatalf("article guest final missing trace: %q", html)
	}
	for _, call := range guestCalls(fake) {
		switch call.method {
		case "answerGuestQuery", "editMessageText", "editMessageMedia":
		default:
			t.Fatalf("unexpected article guest call %s: %#v", call.method, call.payload)
		}
	}
	if _, ok := traces.Lookup(""); ok {
		t.Fatal("unexpected empty trace")
	}
}

func TestGuestDeliveryFailureStaysInlineAndKeepsTrace(t *testing.T) {
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstreamServer.Close)
	svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{
		FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
		Timeout: time.Second, HTTPClient: upstreamServer.Client(),
	})})
	fake := &telegramFake{}
	tgServer := httptest.NewServer(http.HandlerFunc(fake.handler))
	t.Cleanup(tgServer.Close)
	store := trace.NewStore(20, 20)
	handler := New(Config{
		Token: "token", APIBase: tgServer.URL, PublicBase: "https://xpost.test",
		Client: tgServer.Client(), Traces: store, BotUsername: guestTestUsername,
	}, svc)
	queryID := "guest-failure-1"
	trigger := guestValidTrigger("2001", "-1001", "supergroup", queryID)
	_ = handler.Handle(context.Background(), guestUpdate("1250", "", trigger))
	if ans := fake.find("answerGuestQuery"); len(ans) != 1 {
		t.Fatalf("guest failure answers = %d, want 1", len(ans))
	}
	final := fake.last("editMessageText")
	if final == nil || final["inline_message_id"] != "guest-ms-1" {
		t.Fatalf("guest failure edit = %#v", final)
	}
	html := richHTML(final)
	if !strings.Contains(html, "❌") || !strings.Contains(html, "<footer><a href=") {
		t.Fatalf("guest failure text missing reason/source: %q", html)
	}
	match := traceRef.FindStringSubmatch(html)
	if match == nil {
		t.Fatalf("guest failure text missing trace id: %q", html)
	}
	if _, ok := store.Lookup(match[1]); !ok {
		t.Fatalf("guest failure trace %q is not live", match[1])
	}
	for _, call := range guestCalls(fake) {
		switch call.method {
		case "answerGuestQuery", "editMessageText", "editMessageMedia":
		default:
			t.Fatalf("guest failure made unexpected call %s: %#v", call.method, call.payload)
		}
		if _, ok := call.payload["chat_id"]; ok {
			t.Fatalf("guest failure targeted chat_id: %#v", call.payload)
		}
	}
}

func TestGuestFinalRichMatchesInlineStyle(t *testing.T) {
	inlineEnv := newReplyTestEnv(t)
	query := "https://x.com/alice/status/123456"
	if err := inlineEnv.handler.Handle(context.Background(), map[string]any{
		"inline_query": map[string]any{"id": "inline-style-query", "query": query},
	}); err != nil {
		t.Fatal(err)
	}
	inlineAnswer := inlineEnv.fake.last("answerInlineQuery")
	results, _ := inlineAnswer["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("inline answer = %#v", inlineAnswer)
	}
	resultID, _ := results[0].(map[string]any)["id"].(string)
	if err := inlineEnv.handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": resultID, "query": query, "inline_message_id": "im-inline-style",
		},
	}); err != nil {
		t.Fatal(err)
	}
	inlineFinal := inlineEnv.fake.last("editMessageText")
	if inlineFinal == nil {
		t.Fatal("inline style reference never edited")
	}
	want := traceIDPattern.ReplaceAllString(richHTML(inlineFinal), "#TRACE")

	guestEnv := newReplyTestEnv(t)
	trigger := guestValidTrigger("2001", "-1001", "supergroup", "guest-style-1")
	if err := guestEnv.handler.Handle(context.Background(), guestUpdate("1300", "", trigger)); err != nil {
		t.Fatal(err)
	}
	guestFinal := guestEnv.fake.last("editMessageText")
	if guestFinal == nil {
		t.Fatal("guest style delivery never edited")
	}
	got := traceIDPattern.ReplaceAllString(richHTML(guestFinal), "#TRACE")
	if got != want {
		t.Fatalf("guest final rich differs from inline final:\n guest=%s\n inline=%s", got, want)
	}
}

func TestGuestRejectedMatrix(t *testing.T) {
	validTarget := func() map[string]any {
		return replyTarget("1001", "-1001", "https://x.com/alice/status/123456")
	}
	baseTrigger := func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, validTarget())
	}
	mediaCases := []struct {
		field string
		value any
	}{
		{"photo", []any{map[string]any{"file_id": "p"}}},
		{"video", map[string]any{"file_id": "v"}},
		{"animation", map[string]any{"file_id": "a"}},
		{"audio", map[string]any{"file_id": "au"}},
		{"voice", map[string]any{"file_id": "vo"}},
		{"document", map[string]any{"file_id": "d"}},
		{"video_note", map[string]any{"file_id": "vn"}},
		{"sticker", map[string]any{"file_id": "s"}},
		{"live_photo", map[string]any{"file_id": "lp"}},
		{"paid_media", map[string]any{"star_count": 1}},
		{"story", map[string]any{"id": "st"}},
		{"widget", map[string]any{"url": "https://example.com"}},
		{"poll", map[string]any{"id": "poll"}},
		{"location", map[string]any{"latitude": 1.0, "longitude": 2.0}},
		{"venue", map[string]any{"title": "v"}},
		{"contact", map[string]any{"phone_number": "1"}},
		{"dice", map[string]any{"emoji": "🎲", "value": 1}},
		{"checklist", map[string]any{"title": "c"}},
		{"game", map[string]any{"title": "g"}},
		{"media_group_id", "group-1"},
		{"caption", "https://x.com/alice/status/123456"},
		{"caption_entities", []any{map[string]any{"type": "url", "offset": 0, "length": 1}}},
	}

	var cases []struct {
		name string
		run  func() map[string]any
	}
	add := func(name string, build func() map[string]any) {
		cases = append(cases, struct {
			name string
			run  func() map[string]any
		}{name, build})
	}

	add("no reply", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, nil)
	})
	add("direct mention link without reply", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup",
			"@"+guestTestUsername+" https://x.com/alice/status/123456", nil)
	})
	add("only mention without reply", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, nil)
	})
	add("no explicit mention", func() map[string]any {
		return guestTriggerMessage("2001", "-1001", "supergroup", "看看这个", validTarget())
	})
	add("empty trigger text", func() map[string]any {
		trigger := guestTriggerMessage("2001", "-1001", "supergroup", "", validTarget())
		trigger["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": 1}}
		return trigger
	})
	add("whitespace trigger text", func() map[string]any {
		trigger := guestTriggerMessage("2001", "-1001", "supergroup", "   ", validTarget())
		trigger["entities"] = []any{map[string]any{"type": "mention", "offset": 0, "length": 1}}
		return trigger
	})
	add("reply to bot guest message without mention", func() map[string]any {
		target := validTarget()
		target["from"] = map[string]any{"id": "777", "is_bot": true}
		target["guest_query_id"] = "target-guest-query"
		return guestTriggerMessage("2001", "-1001", "supergroup", "普通回复", target)
	})
	add("zero links in target", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
			replyTarget("1001", "-1001", "just text"))
	})
	add("two links in target", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
			replyTarget("1001", "-1001", "https://x.com/alice/status/111111 https://x.com/alice/status/222222"))
	})
	add("unsupported domain", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
			replyTarget("1001", "-1001", "https://example.com/alice/status/123456"))
	})
	add("mirror domain", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
			replyTarget("1001", "-1001", "https://fxtwitter.com/alice/status/123456"))
	})
	add("invalid path", func() map[string]any {
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
			replyTarget("1001", "-1001", "https://x.com/alice/status/abc"))
	})
	add("target forwarded", func() map[string]any {
		target := validTarget()
		target["forward_origin"] = map[string]any{"type": "user", "date": 1}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target automatic forward", func() map[string]any {
		target := validTarget()
		target["is_automatic_forward"] = true
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target anonymous sender_chat", func() map[string]any {
		target := validTarget()
		target["sender_chat"] = map[string]any{"id": -1001, "type": "channel"}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target service", func() map[string]any {
		target := validTarget()
		target["pinned_message"] = map[string]any{"message_id": "5"}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target external_reply", func() map[string]any {
		target := validTarget()
		target["external_reply"] = map[string]any{"chat": map[string]any{"id": "1"}}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target via_bot", func() map[string]any {
		target := validTarget()
		target["via_bot"] = map[string]any{"id": "888", "is_bot": true}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target guest caller user", func() map[string]any {
		target := validTarget()
		target["guest_bot_caller_user"] = map[string]any{"id": "777"}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target guest caller chat", func() map[string]any {
		target := validTarget()
		target["guest_bot_caller_chat"] = map[string]any{"id": "-1001"}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target guest_query_id", func() map[string]any {
		target := validTarget()
		target["guest_query_id"] = "target-guest-query"
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target bot", func() map[string]any {
		target := validTarget()
		target["from"] = map[string]any{"id": "777", "is_bot": true}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target rich_message", func() map[string]any {
		target := validTarget()
		delete(target, "from")
		target["rich_message"] = map[string]any{"html": "<b>x</b>"}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("target cross chat", func() map[string]any {
		target := validTarget()
		target["chat"] = map[string]any{"id": "-2002", "type": "supergroup"}
		return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
	})
	add("thread mismatch", func() map[string]any {
		target := validTarget()
		target["message_thread_id"] = "8"
		trigger := guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
		trigger["message_thread_id"] = "7"
		return trigger
	})
	for _, media := range mediaCases {
		media := media
		add("target media "+media.field, func() map[string]any {
			target := validTarget()
			target[media.field] = media.value
			return guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername, target)
		})
	}
	add("trigger media caption mention", func() map[string]any {
		trigger := guestTriggerMessage("2001", "-1001", "supergroup", "", validTarget())
		trigger["photo"] = []any{map[string]any{"file_id": "p"}}
		trigger["caption"] = "😀 @" + guestTestUsername
		trigger["caption_entities"] = []any{entitySpan("😀 @"+guestTestUsername, "@"+guestTestUsername, "mention")}
		return trigger
	})
	add("trigger media_group_id", func() map[string]any {
		trigger := baseTrigger()
		trigger["media_group_id"] = "album-1"
		return trigger
	})
	add("trigger forwarded", func() map[string]any {
		trigger := baseTrigger()
		trigger["forward_origin"] = map[string]any{"type": "user"}
		return trigger
	})
	add("trigger anonymous sender_chat", func() map[string]any {
		trigger := baseTrigger()
		trigger["sender_chat"] = map[string]any{"id": -1001, "type": "channel"}
		return trigger
	})
	add("trigger channel chat", func() map[string]any {
		trigger := baseTrigger()
		trigger["chat"] = map[string]any{"id": "-1001", "type": "channel"}
		return trigger
	})
	add("trigger service", func() map[string]any {
		trigger := baseTrigger()
		trigger["pinned_message"] = map[string]any{"message_id": "5"}
		return trigger
	})
	add("trigger external_reply", func() map[string]any {
		trigger := baseTrigger()
		trigger["external_reply"] = map[string]any{"chat": map[string]any{"id": "-1001"}}
		return trigger
	})
	add("trigger via_bot", func() map[string]any {
		trigger := baseTrigger()
		trigger["via_bot"] = map[string]any{"id": "888", "is_bot": true}
		return trigger
	})
	add("trigger guest caller user", func() map[string]any {
		trigger := baseTrigger()
		trigger["guest_bot_caller_user"] = map[string]any{"id": "777"}
		return trigger
	})
	add("trigger guest caller chat", func() map[string]any {
		trigger := baseTrigger()
		trigger["guest_bot_caller_chat"] = map[string]any{"id": "-1001"}
		return trigger
	})
	add("trigger rich_message", func() map[string]any {
		trigger := baseTrigger()
		trigger["rich_message"] = map[string]any{"html": "<b>x</b>"}
		return trigger
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newReplyTestEnv(t)
			queryID := "guest-reject-query"
			trigger := tc.run()
			forbidden := []string{}
			if target, _ := trigger["reply_to_message"].(map[string]any); target != nil {
				if raw := text(target["text"]); raw != "" {
					forbidden = append(forbidden, raw)
				}
			}
			assertGuestFixedError(t, env, guestUpdate("1400", queryID, trigger), queryID, forbidden...)
		})
	}
}

func TestRejectedGuestKeepsTransportTraceUntracked(t *testing.T) {
	env := newReplyTestEnv(t)
	traceID := trace.NewID()
	ctx := trace.WithID(context.Background(), traceID)
	trigger := guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
		replyTarget("1001", "-1001", "https://example.com/not-a-post"))
	if err := env.handler.Handle(ctx, guestUpdate("1449", "guest-reject-trace", trigger)); err != nil {
		t.Fatal(err)
	}
	if _, tracked := env.store.Snapshot(traceID); tracked {
		t.Fatal("rejected Guest update allocated a business trace")
	}
	if calls := guestCalls(env.fake); len(calls) != 1 || calls[0].method != "answerGuestQuery" {
		t.Fatalf("rejected Guest answer calls = %#v", calls)
	}
}

func TestGuestRejectMaterialAndNoSideEffects(t *testing.T) {
	env := newReplyTestEnv(t)
	queryID := "guest-reject-final"
	trigger := guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
		replyTarget("1001", "-1001", "https://example.com/not-a-post"))
	assertGuestFixedError(t, env, guestUpdate("1450", queryID, trigger), queryID, "private-secret-comment")
	assertGuestIgnored(t, newReplyTestEnv(t), map[string]any{
		"guest_message": func() map[string]any {
			trigger := guestValidTrigger("2001", "-1001", "supergroup", "ignored-bot")
			trigger["from"] = map[string]any{"id": "777", "is_bot": true}
			return trigger
		}(),
	})
	assertGuestIgnored(t, newReplyTestEnv(t), map[string]any{
		"guest_message": guestValidTrigger("2001", "-1001", "supergroup", ""),
	})
	assertGuestIgnored(t, newReplyTestEnv(t), map[string]any{
		"guest_message": nil,
	})
}

func TestGuestAnswerFailuresAreNotRetried(t *testing.T) {
	t.Run("expired api error", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.fake.guestResponse = `{"ok":false,"error_code":400,"description":"Bad Request: query is too old or already answered"}`
		queryID := "guest-expired-1"
		trigger := guestValidTrigger("2001", "-1001", "supergroup", queryID)
		update := guestUpdate("1500", "", trigger)
		err, events := handleWithTraceCount(env, update)
		if err != nil {
			t.Fatalf("expired answer returned error: %v", err)
		}
		if events == 0 {
			t.Fatalf("expired answer wrote no trace events")
		}
		calls := guestCalls(env.fake)
		if len(calls) != 1 || calls[0].method != "answerGuestQuery" {
			t.Fatalf("expired answer calls = %#v", calls)
		}
		if got := env.fake.find("editMessageText"); len(got) != 0 {
			t.Fatalf("expired answer edited message: %#v", got)
		}
		if got := env.fake.find("editMessageMedia"); len(got) != 0 {
			t.Fatalf("expired answer edited media: %#v", got)
		}
		// Retry with a new update_id and even a new query id must not answer again.
		if err := env.handler.Handle(context.Background(), guestUpdate("1501", "guest-expired-2", trigger)); err != nil {
			t.Fatal(err)
		}
		if got := env.fake.find("answerGuestQuery"); len(got) != 1 {
			t.Fatalf("expired answer was retried: %#v", got)
		}
		for _, call := range guestCalls(env.fake) {
			switch call.method {
			case "answerGuestQuery":
			default:
				t.Fatalf("expired answer made unexpected call %s", call.method)
			}
		}
	})

	t.Run("worker outcome reports one-shot placeholder failure", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.fake.guestResponse = `{"ok":true,"result":{}}`
		traceID := env.store.Start()
		ctx := env.store.ToContext(context.Background(), traceID)
		trigger := guestValidTrigger("2001", "-1001", "supergroup", "guest-missing-inline-worker")
		err, outcome := env.handler.HandleWithOutcome(ctx, guestUpdate("1512", "", trigger))
		if !errors.Is(err, errGuestPlaceholderFailed) || outcome != "guest_answer_failed" {
			t.Fatalf("HandleWithOutcome = (%v,%q), want guest placeholder failure", err, outcome)
		}
		calls := guestCalls(env.fake)
		if len(calls) != 1 || calls[0].method != "answerGuestQuery" {
			t.Fatalf("guest answer calls = %#v, want one answer", calls)
		}
		events, ok := env.store.Snapshot(traceID)
		if !ok {
			t.Fatalf("trace %s missing", traceID)
		}
		var answer, placeholderFailure bool
		for _, event := range events {
			answer = answer || event.Bot != nil && event.Bot.Method == "answerGuestQuery"
			placeholderFailure = placeholderFailure || event.Stage == "guest" && strings.Contains(event.Detail, "placeholder failed outcome=missing_inline_message_id")
		}
		if !answer || !placeholderFailure {
			t.Fatalf("answer and failure not correlated: %#v", events)
		}
	})

	t.Run("missing inline_message_id", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.fake.guestResponse = `{"ok":true,"result":{}}`
		queryID := "guest-missing-inline-1"
		trigger := guestValidTrigger("2001", "-1001", "supergroup", queryID)
		err, events := handleWithTraceCount(env, guestUpdate("1510", "", trigger))
		if err != nil {
			t.Fatal(err)
		}
		if events == 0 {
			t.Fatalf("missing inline id wrote no trace events")
		}
		if got := env.fake.find("answerGuestQuery"); len(got) != 1 {
			t.Fatalf("missing inline id answers = %d, want 1", len(got))
		}
		if got := env.fake.find("editMessageText"); len(got) != 0 {
			t.Fatalf("missing inline id edited: %#v", got)
		}
		if err := env.handler.Handle(context.Background(), guestUpdate("1511", queryID, trigger)); err != nil {
			t.Fatal(err)
		}
		if got := env.fake.find("answerGuestQuery"); len(got) != 1 {
			t.Fatalf("missing inline id retried: %#v", got)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		rt := &roundTripFake{handle: func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
			if method == "answerGuestQuery" {
				return nil, context.DeadlineExceeded
			}
			return nil, nil
		}}
		handler := New(Config{
			Token: "token", APIBase: "https://telegram.test", PublicBase: "https://xpost.test",
			Client: &http.Client{Transport: rt}, Traces: trace.NewStore(10, 20),
			BotUsername: guestTestUsername,
		}, nil)
		queryID := "guest-timeout-1"
		trigger := guestValidTrigger("2001", "-1001", "supergroup", queryID)
		if err := handler.Handle(context.Background(), guestUpdate("1520", "", trigger)); err != nil {
			t.Fatalf("timeout answer returned error: %v", err)
		}
		if got := rt.find("answerGuestQuery"); len(got) != 1 {
			t.Fatalf("timeout answer calls = %d, want 1", len(got))
		}
		for _, call := range rt.find("sendMessage") {
			t.Fatalf("timeout answer fell back to sendMessage: %#v", call.payload)
		}
		for _, call := range rt.find("editMessageText") {
			t.Fatalf("timeout answer edited message: %#v", call.payload)
		}
	})
}

func TestGuestSharedDedupWithMemberBothOrders(t *testing.T) {
	target := func() map[string]any { return replyTarget("1001", "-1001", "https://x.com/alice/status/123456") }
	makeTrigger := func(queryID string) map[string]any {
		trigger := groupMentionMessage("2001", "-1001", "@"+guestTestUsername, guestTestUsername)
		withReply(trigger, target())
		trigger["guest_query_id"] = queryID
		return trigger
	}

	t.Run("member first", func(t *testing.T) {
		env := newReplyTestEnv(t)
		trigger := makeTrigger("guest-shared-member-first")
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id": json.Number("1600"),
			"message":   trigger,
		}); err != nil {
			t.Fatal(err)
		}
		if len(env.fake.find("sendRichMessage")) != 1 {
			t.Fatalf("member path did not deliver: %#v", env.fake.calls)
		}
		before := len(guestCalls(env.fake))
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id":     json.Number("1601"),
			"guest_message": trigger,
		}); err != nil {
			t.Fatal(err)
		}
		if got := len(guestCalls(env.fake)); got != before {
			t.Fatalf("member-first guest echo was not suppressed: before=%d after=%d", before, got)
		}
		if len(env.fake.find("answerGuestQuery")) != 0 {
			t.Fatalf("member-first sent guest answer: %#v", env.fake.calls)
		}
	})

	t.Run("guest first", func(t *testing.T) {
		env := newReplyTestEnv(t)
		trigger := makeTrigger("guest-shared-guest-first")
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id":     json.Number("1610"),
			"guest_message": trigger,
		}); err != nil {
			t.Fatal(err)
		}
		if len(env.fake.find("answerGuestQuery")) != 1 {
			t.Fatalf("guest path did not answer: %#v", env.fake.calls)
		}
		before := len(guestCalls(env.fake))
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id": json.Number("1611"),
			"message":   trigger,
		}); err != nil {
			t.Fatal(err)
		}
		if got := len(guestCalls(env.fake)); got != before {
			t.Fatalf("guest-first member echo was not suppressed: before=%d after=%d", before, got)
		}
		if len(env.fake.find("sendRichMessage")) != 0 || len(env.fake.find("sendMessage")) != 0 {
			t.Fatalf("guest-first member sent chat message: %#v", env.fake.calls)
		}
	})

	t.Run("rejected member and guest share dedup", func(t *testing.T) {
		env := newReplyTestEnv(t)
		badTarget := replyTarget("1001", "-1001", "no link")
		trigger := groupMentionMessage("2001", "-1001", "@"+guestTestUsername, guestTestUsername)
		withReply(trigger, badTarget)
		trigger["guest_query_id"] = "guest-shared-reject"
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id": json.Number("1620"),
			"message":   trigger,
		}); err != nil {
			t.Fatal(err)
		}
		if len(env.fake.find("sendMessage")) != 1 {
			t.Fatalf("member rejection did not send fixed error: %#v", env.fake.calls)
		}
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id":     json.Number("1621"),
			"guest_message": trigger,
		}); err != nil {
			t.Fatal(err)
		}
		if len(env.fake.find("answerGuestQuery")) != 0 {
			t.Fatalf("member-first rejection was answered again by guest: %#v", env.fake.calls)
		}
	})
}

func TestGuestMediaGroupDedupAndMemberHandoff(t *testing.T) {
	makeAlbumItem := func(id, queryID string) map[string]any {
		trigger := guestMentionTrigger(id, "-1001", "supergroup", "", replyTarget("1001", "-1001", "https://x.com/alice/status/123456"))
		trigger["media_group_id"] = "guest-album-1"
		trigger["photo"] = []any{map[string]any{"file_id": "p"}}
		trigger["caption"] = "😀 @" + guestTestUsername
		trigger["caption_entities"] = []any{entitySpan("😀 @"+guestTestUsername, "@"+guestTestUsername, "mention")}
		trigger["guest_query_id"] = queryID
		return trigger
	}
	t.Run("guest album items answer once", func(t *testing.T) {
		env := newReplyTestEnv(t)
		first := makeAlbumItem("2001", "guest-album-query-1")
		second := makeAlbumItem("2002", "guest-album-query-2")
		assertGuestFixedError(t, env, map[string]any{"update_id": json.Number("1700"), "guest_message": first}, "guest-album-query-1")
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id": json.Number("1701"), "guest_message": second,
		}); err != nil {
			t.Fatal(err)
		}
		if got := env.fake.find("answerGuestQuery"); len(got) != 1 {
			t.Fatalf("guest album answers = %d, want 1", len(got))
		}
	})
	t.Run("member album rejection suppresses guest", func(t *testing.T) {
		env := newReplyTestEnv(t)
		member := replyMessage("2001", "-1001", "supergroup", "1001", "")
		member["media_group_id"] = "member-guest-album-2"
		member["photo"] = []any{map[string]any{"file_id": "p"}}
		member["caption"] = "😀 @" + guestTestUsername
		member["caption_entities"] = []any{entitySpan("😀 @"+guestTestUsername, "@"+guestTestUsername, "mention")}
		member["reply_to_message"] = replyTarget("1001", "-1001", "https://x.com/alice/status/123456")
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id": json.Number("1710"), "message": member,
		}); err != nil {
			t.Fatal(err)
		}
		if len(env.fake.find("sendMessage")) != 1 {
			t.Fatalf("member rejection did not send fixed error: %#v", env.fake.calls)
		}
		guest := makeAlbumItem("2002", "guest-album-query-3")
		guest["media_group_id"] = "member-guest-album-2"
		if err := env.handler.Handle(context.Background(), map[string]any{
			"update_id": json.Number("1711"), "guest_message": guest,
		}); err != nil {
			t.Fatal(err)
		}
		if got := env.fake.find("answerGuestQuery"); len(got) != 0 {
			t.Fatalf("guest echo after member album rejection answered: %#v", got)
		}
	})
}

func TestGuestRejectedTriggerDoesNotWriteSuppliedTrace(t *testing.T) {
	env := newReplyTestEnv(t)
	traceID := env.store.Start()
	ctx := env.store.ToContext(context.Background(), traceID)
	trigger := guestMentionTrigger("2001", "-1001", "supergroup", "@"+guestTestUsername,
		replyTarget("1001", "-1001", "no link"))
	err := env.handler.Handle(ctx, guestUpdate("1800", "guest-trace-reject", trigger))
	if err != nil {
		t.Fatal(err)
	}
	events, ok := env.store.Snapshot(traceID)
	if !ok || len(events) != 0 {
		t.Fatalf("guest rejection wrote trace events: ok=%v events=%#v", ok, events)
	}
	if got := env.fake.find("answerGuestQuery"); len(got) != 1 {
		t.Fatalf("guest rejection answers = %d", len(got))
	}
}

func TestGuestBotAuditFingerprintsAndClassification(t *testing.T) {
	var logs bytes.Buffer
	previous := logging.Default()
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })

	const rawQuery = "guest-query-raw-secret-77"
	const rawInline = "guest-inline-raw-secret-88"
	store := trace.NewStore(10, 20)
	traceID := store.Start()
	ctx := store.ToContext(context.Background(), traceID)
	rt := &roundTripFake{guestInlineID: rawInline}
	h := New(Config{Token: "token", Client: &http.Client{Transport: rt}, Traces: store}, nil)
	if _, err := h.requestResult(ctx, "answerGuestQuery", map[string]any{
		"guest_query_id": rawQuery,
		"result":         guestPlaceholderResult(),
	}); err != nil {
		t.Fatal(err)
	}
	events, ok := store.Snapshot(traceID)
	if !ok {
		t.Fatal("missing guest audit trace")
	}
	var starts, finishes []trace.BotEvent
	for _, event := range events {
		if event.Bot == nil {
			continue
		}
		if event.Stage == "bot_start" {
			starts = append(starts, *event.Bot)
		}
		if event.Stage == "bot_finish" {
			finishes = append(finishes, *event.Bot)
		}
	}
	if len(starts) != 1 || len(finishes) != 1 {
		t.Fatalf("guest audit events starts=%d finishes=%d", len(starts), len(finishes))
	}
	if starts[0].Method != "answerGuestQuery" || starts[0].Action != "inline_answer" ||
		starts[0].Kind != "placeholder" || starts[0].Target != botFingerprint("guest", rawQuery, "") {
		t.Fatalf("guest start audit = %+v", starts[0])
	}
	if finishes[0].Target != botFingerprint("inline", rawInline, "") || finishes[0].Outcome != "ok" {
		t.Fatalf("guest finish audit = %+v", finishes[0])
	}
	rawTrace, _ := store.Lookup(traceID)
	if strings.Contains(string(rawTrace), rawQuery) || strings.Contains(string(rawTrace), rawInline) {
		t.Fatalf("guest audit leaked raw query/inline id: %s", rawTrace)
	}
	if strings.Contains(logs.String(), rawQuery) || strings.Contains(logs.String(), rawInline) {
		t.Fatalf("guest audit logs leaked raw query/inline id: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "answerGuestQuery") {
		t.Fatalf("guest audit did not log answerGuestQuery: %s", logs.String())
	}

	action, kind, percent := botClassification("answerGuestQuery", map[string]any{"result": guestErrorResult()})
	if action != "inline_answer" || kind != "failure" || percent != 0 {
		t.Fatalf("guest error classification = %s/%s/%d", action, kind, percent)
	}
	action, kind, percent = botClassification("answerGuestQuery", map[string]any{"result": guestPlaceholderResult()})
	if action != "inline_answer" || kind != "placeholder" || percent != 0 {
		t.Fatalf("guest placeholder classification = %s/%s/%d", action, kind, percent)
	}
}

func TestSetWebhookSubscribesGuestMessage(t *testing.T) {
	rt := &roundTripFake{}
	handler := New(Config{
		Token: "token", APIBase: "https://telegram.test",
		Client: &http.Client{Transport: rt},
	}, nil)
	if err := handler.SetWebhook(context.Background(), "https://xpost.test/tg/webhook"); err != nil {
		t.Fatal(err)
	}
	payload := rt.last("setWebhook")
	if payload == nil {
		t.Fatal("setWebhook was not called")
	}
	updates, ok := payload["allowed_updates"].([]any)
	if !ok {
		t.Fatalf("allowed_updates = %#v", payload["allowed_updates"])
	}
	seen := map[string]bool{}
	for _, item := range updates {
		if value, ok := item.(string); ok {
			seen[value] = true
		}
	}
	for _, want := range []string{"message", "inline_query", "callback_query", "chosen_inline_result", "guest_message"} {
		if !seen[want] {
			t.Fatalf("allowed_updates missing %q: %#v", want, updates)
		}
	}
}
