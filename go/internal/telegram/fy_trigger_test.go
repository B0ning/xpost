package telegram

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"xpost/internal/logging"
	"xpost/internal/service"
	"xpost/internal/trace"
)

func privateMessageUpdate(updateID, messageID, chatID, fromID, text string) map[string]any {
	message := map[string]any{
		"message_id": messageID,
		"chat":       map[string]any{"id": chatID, "type": "private"},
		"from":       map[string]any{"id": fromID, "is_bot": false},
	}
	if text != "" {
		message["text"] = text
	}
	return map[string]any{"update_id": updateID, "message": message}
}

func TestInlinePlainTextTranslatesWithoutFyPrefix(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
	handler, fake := newFYHandler(t, translator, 20)

	const query = "Hello world"
	candidate := inlineFY(t, handler, fake, query, "42")
	if candidate == nil {
		t.Fatal("plain inline text returned no translation candidate")
	}
	id, _ := candidate["id"].(string)
	if !strings.HasPrefix(id, "xpost-t") {
		t.Fatalf("plain text result id = %q, want xpost-t prefix", id)
	}
	if _, ok := candidate["thumbnail_url"]; ok {
		t.Fatalf("plain text candidate carried an X card thumbnail: %#v", candidate)
	}
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-plain"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1", provider.calls.Load())
	}
	if sources := provider.sourceSnapshot(); len(sources) != 1 || sources[0] != query {
		t.Fatalf("provider sources = %#v, want %q", sources, query)
	}
	final := fake.last("editMessageText")
	if final == nil || payloadIsProgress(final) {
		t.Fatalf("plain text chosen did not finish: %#v", final)
	}
	html := richHTML(final)
	if !strings.Contains(html, "<p><b>译文</b></p>") || !strings.Contains(html, "你好，世界") ||
		!strings.Contains(html, "<p>Hello world</p>") {
		t.Fatalf("plain text rich result = %q", html)
	}
	assertEmptyKeyboard(t, final)
}

func TestInlinePlainTextChosenKeepsHashValidation(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
	handler, fake := newFYHandler(t, translator, 20)

	const query = "Hello world"
	candidate := inlineFY(t, handler, fake, query, "42")
	if candidate == nil {
		t.Fatal("plain inline text returned no candidate")
	}
	editsBefore := len(fake.find("editMessageText"))
	if err := chooseFYCandidate(handler, candidate, "Goodbye world", "42", "im-plain-tamper"); err != nil {
		t.Fatal(err)
	}
	tampered := map[string]any{"id": strings.TrimSuffix(text(candidate["id"]), textTranslateHash(query)) + "00000000"}
	if err := chooseFYCandidate(handler, tampered, query, "42", "im-plain-hash"); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 0 || len(fake.find("editMessageText")) != editsBefore {
		t.Fatalf("tampered chosen reached provider/telegram: provider=%d edits=%d",
			provider.calls.Load(), len(fake.find("editMessageText"))-editsBefore)
	}
}

func TestTextTranslateInlineXQueriesBeatTranslation(t *testing.T) {
	for _, tc := range []struct {
		query string
		id    string
		flags string
	}{
		{"-T https://x.com/alice/status/123456", "123456", "-t"},
		{"-P https://x.com/alice/status/123456", "123456", "-p"},
		{"-fst https://x.com/alice/status/123456", "123456", "-fst"},
		{"-t 123456", "123456", "-t"},
		{"https://x.com/alice/status/123456 -p", "123456", "-p"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			env := newReplyTestEnv(t)
			if err := env.handler.Handle(context.Background(), map[string]any{
				"inline_query": map[string]any{"id": "q-x-flags", "query": tc.query, "from": map[string]any{"id": "42"}},
			}); err != nil {
				t.Fatal(err)
			}
			answer := env.fake.last("answerInlineQuery")
			results, _ := answer["results"].([]any)
			if len(results) != 1 {
				t.Fatalf("results = %#v", answer["results"])
			}
			result := objectOf(results[0])
			resultID := text(result["id"])
			if strings.HasPrefix(resultID, "xpost-t") {
				t.Fatalf("%q entered the translation lane: %#v", tc.query, result)
			}
			match := statusResultPattern.FindStringSubmatch(resultID)
			if match == nil || match[1] != tc.id || match[2] != tc.flags {
				t.Fatalf("%q result id = %q, want id=%s flags=%s", tc.query, resultID, tc.id, tc.flags)
			}
			if _, ok := result["thumbnail_url"]; !ok {
				t.Fatalf("%q did not produce an X card placeholder: %#v", tc.query, result)
			}
			if env.translatorProvider.calls.Load() != 0 || env.upstreamHits.Load() != 0 {
				t.Fatalf("%q inline preview called upstream/translator: hits=%d translate=%d",
					tc.query, env.upstreamHits.Load(), env.translatorProvider.calls.Load())
			}
		})
	}
}

func TestTextTranslateInlineExplicitFyStillTranslatesFlagsLink(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "链接文本 [[XPOST_URL_0]]" }
	handler, fake := newFYHandler(t, translator, 20)
	const query = "fy -T https://x.com/alice/status/123456"
	candidate := inlineFY(t, handler, fake, query, "42")
	if candidate == nil {
		t.Fatal("explicit fy link returned no candidate")
	}
	if _, ok := candidate["thumbnail_url"]; ok {
		t.Fatalf("explicit fy link became an X candidate: %#v", candidate)
	}
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-prefix-link"); err != nil {
		t.Fatal(err)
	}
	sources := provider.sourceSnapshot()
	if len(sources) != 1 || sources[0] != "-T [[XPOST_URL_0]]" {
		t.Fatalf("provider sources = %#v", sources)
	}
	final := fake.last("editMessageText")
	if final == nil || payloadIsProgress(final) {
		t.Fatalf("explicit fy link did not finish: %#v", final)
	}
	html := richHTML(final)
	if !strings.Contains(html, "链接文本") || !strings.Contains(html, "https://x.com/alice/status/123456") {
		t.Fatalf("final translation did not restore the original link: %q", html)
	}
	if strings.Contains(html, "XPOST_URL") {
		t.Fatalf("final translation leaked URL placeholder: %q", html)
	}
}

func TestPrivateTextAndCaptionAutoTranslate(t *testing.T) {
	cases := []struct {
		name    string
		message func() map[string]any
		source  string
	}{
		{
			name: "plain text",
			message: func() map[string]any {
				return privateMessageUpdate("100", "10", "42", "1001", "  Hello\n  world  ")
			},
			source: "Hello\n  world",
		},
		{
			name: "forwarded text",
			message: func() map[string]any {
				update := privateMessageUpdate("101", "11", "42", "1001", "Forwarded text")
				update["message"].(map[string]any)["forward_origin"] = map[string]any{"type": "user", "date": 1}
				return update
			},
			source: "Forwarded text",
		},
		{
			name: "photo caption",
			message: func() map[string]any {
				update := privateMessageUpdate("102", "12", "42", "1001", "")
				msg := update["message"].(map[string]any)
				msg["photo"] = []any{map[string]any{"file_id": "p"}}
				msg["caption"] = "Caption text"
				return update
			},
			source: "Caption text",
		},
		{
			name: "forwarded video caption",
			message: func() map[string]any {
				update := privateMessageUpdate("103", "13", "42", "1001", "")
				msg := update["message"].(map[string]any)
				msg["video"] = map[string]any{"file_id": "v"}
				msg["caption"] = "Forwarded caption"
				msg["forward_origin"] = map[string]any{"type": "user", "date": 1}
				return update
			},
			source: "Forwarded caption",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newReplyTestEnv(t)
			env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "中文译文" }
			update := tc.message()
			if err := env.handler.Handle(context.Background(), update); err != nil {
				t.Fatal(err)
			}
			sends := env.fake.find("sendRichMessage")
			if len(sends) != 1 {
				t.Fatalf("sendRichMessage calls = %d, want placeholder", len(sends))
			}
			triggerID := text(update["message"].(map[string]any)["message_id"])
			if reply := objectOf(sends[0].payload["reply_parameters"]); reply["message_id"] != triggerID {
				t.Fatalf("placeholder reply target = %#v, want %q", sends[0].payload["reply_parameters"], triggerID)
			}
			if !strings.Contains(richHTML(sends[0].payload), "] 12%</p>") {
				t.Fatalf("placeholder is not a 12%% progress bar: %q", richHTML(sends[0].payload))
			}
			sources := env.translatorProvider.sourceSnapshot()
			if len(sources) != 1 || sources[0] != tc.source {
				t.Fatalf("provider sources = %#v, want %q", sources, tc.source)
			}
			edits := env.fake.find("editMessageText")
			if len(edits) == 0 {
				t.Fatal("translation never edited the placeholder")
			}
			final := edits[len(edits)-1].payload
			if final["chat_id"] != "42" || final["message_id"] != "77" {
				t.Fatalf("final edit target = %#v", final)
			}
			html := richHTML(final)
			if payloadIsProgress(final) || !strings.Contains(html, "中文译文") ||
				!strings.Contains(html, "<p><b>原文</b></p>") {
				t.Fatalf("final translation = %q", html)
			}
			if strings.Contains(html, "via:") || strings.Contains(html, "#") {
				t.Fatalf("successful translation leaked via/trace: %q", html)
			}
			assertEmptyKeyboard(t, final)
		})
	}
}

func TestPrivateTextLongSourceUsesStyleB(t *testing.T) {
	env := newReplyTestEnv(t)
	env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "长译文" }
	source := "l1\nl2\nl3\nl4\nl5\nl6"
	if err := env.handler.Handle(context.Background(), privateMessageUpdate("110", "20", "42", "1001", source)); err != nil {
		t.Fatal(err)
	}
	final := env.fake.last("editMessageText")
	if final == nil {
		t.Fatal("long translation never edited")
	}
	html := richHTML(final)
	if !strings.Contains(html, "<details><summary>原文") || !strings.Contains(html, "长译文") {
		t.Fatalf("long translation did not use style B: %q", html)
	}
	if strings.Contains(html, "<p><b>译文</b></p>") {
		t.Fatalf("long translation still used style C label: %q", html)
	}
}

func TestPrivateTextXQueriesStayOnCardLane(t *testing.T) {
	for _, textQuery := range []string{
		"-T https://x.com/alice/status/123456",
		"https://x.com/alice/status/123456 -P",
		"123456",
	} {
		t.Run(textQuery, func(t *testing.T) {
			env := newReplyTestEnv(t)
			if err := env.handler.Handle(context.Background(), privateMessageUpdate("120", "30", "42", "1001", textQuery)); err != nil {
				t.Fatal(err)
			}
			if env.upstreamHits.Load() == 0 {
				t.Fatalf("%q did not parse the X target", textQuery)
			}
			for _, source := range env.translatorProvider.sourceSnapshot() {
				if strings.Contains(source, "x.com") || strings.HasPrefix(source, "-T") || source == "123456" {
					t.Fatalf("%q leaked into text translation source %q", textQuery, source)
				}
			}
			deliveredCard := false
			for _, call := range env.fake.calls {
				if strings.Contains(richHTML(call.payload), "<footer><a href=") ||
					strings.Contains(richHTML(call.payload), "/api/card/") {
					deliveredCard = true
				}
			}
			if !deliveredCard {
				t.Fatalf("%q never delivered an X card: %#v", textQuery, env.fake.calls)
			}
		})
	}
}

func TestPrivateHelpDoesNotTranslate(t *testing.T) {
	for _, textQuery := range []string{"/start", "/help@xpost_bot"} {
		env := newReplyTestEnv(t)
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("130", "31", "42", "1001", textQuery)); err != nil {
			t.Fatal(err)
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), "XPost") {
			t.Fatalf("%q did not return help: %#v", textQuery, sent)
		}
		if len(env.fake.find("sendRichMessage")) != 0 || env.translatorProvider.calls.Load() != 0 {
			t.Fatalf("%q entered translation flow", textQuery)
		}
	}
}

func assertTranslationNoticeTerminal(t *testing.T, store *trace.Store, visible string) {
	t.Helper()
	at := strings.LastIndex(visible, "#")
	if at < 0 || len(visible[at+1:]) < 8 {
		t.Fatalf("visible failure lacks trace reference: %q", visible)
	}
	id := visible[at+1 : at+9]
	events, ok := store.Snapshot(id)
	if !ok {
		t.Fatalf("visible trace %s is not retained", id)
	}
	for _, event := range events {
		if event.Stage == "delivery" && strings.Contains(event.Detail, "terminal outcome=error_notified") {
			return
		}
	}
	t.Fatalf("visible trace %s has no error-notified terminal: %#v", id, events)
}

func TestPrivateTranslationFailureRateLimitAndUnavailable(t *testing.T) {
	t.Run("provider failure", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.translatorProvider.reply = func(string) (int, string) { return http.StatusInternalServerError, "" }
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("140", "40", "42", "1001", "PRIVATE-FAIL-SOURCE")); err != nil {
			t.Fatal(err)
		}
		final := env.fake.last("editMessageText")
		if final == nil || payloadIsProgress(final) {
			t.Fatalf("failure left placeholder: %#v", final)
		}
		html := richHTML(final)
		if !strings.Contains(html, textTranslateFailed) || !traceIDPattern.MatchString(html) {
			t.Fatalf("failure message = %q", html)
		}
		if strings.Contains(html, "PRIVATE-FAIL-SOURCE") || strings.Contains(html, "test-provider-secret") {
			t.Fatalf("failure leaked source/secret: %q", html)
		}
		assertEmptyKeyboard(t, final)
		assertTranslationNoticeTerminal(t, env.store, html)
	})
	t.Run("rate limited", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "译文" }
		env.handler.fyLimiter = newTextTranslateLimiter(1)
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("141", "41", "42", "1001", "first")); err != nil {
			t.Fatal(err)
		}
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("142", "42", "42", "1001", "second")); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 1 {
			t.Fatalf("rate-limited message called provider: %d", env.translatorProvider.calls.Load())
		}
		if sends := env.fake.find("sendRichMessage"); len(sends) != 1 {
			t.Fatalf("rate-limited message sent %d placeholders, want 1", len(sends))
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), textTranslateRateLimited+"\n错误码：TRANSLATE_RATE_LIMITED\n\n#") {
			t.Fatalf("rate-limited reply = %#v", sent)
		}
		assertTranslationNoticeTerminal(t, env.store, text(sent["text"]))
	})
	t.Run("translator unavailable", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "译文" }
		env.handler.fyLimiter = newTextTranslateLimiter(1)
		original := env.handler.svc
		env.handler.svc = service.New(service.Config{})
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("143", "43", "42", "1001", "hello")); err != nil {
			t.Fatal(err)
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), textTranslateFailed+"\n错误码：TRANSLATE_FAILED\n\n#") {
			t.Fatalf("unavailable reply = %#v", sent)
		}
		assertTranslationNoticeTerminal(t, env.store, text(sent["text"]))
		if len(env.fake.find("sendRichMessage")) != 0 || len(env.fake.find("editMessageText")) != 0 {
			t.Fatalf("unavailable translator still sent placeholder: %#v", env.fake.calls)
		}
		// The unavailable path must not consume the single quota slot.
		env.handler.svc = original
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("146", "46", "42", "1001", "hello later")); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 1 || len(env.fake.find("sendRichMessage")) != 1 {
			t.Fatalf("unavailable translator consumed quota: provider=%d placeholders=%d",
				env.translatorProvider.calls.Load(), len(env.fake.find("sendRichMessage")))
		}
	})
	t.Run("rich rejected falls back plain", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
		env.fake.reject = func(method string, payload map[string]any) bool {
			return method == "editMessageText" && richHTML(payload) != ""
		}
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("144", "44", "42", "1001", "Hello plain")); err != nil {
			t.Fatal(err)
		}
		edits := env.fake.find("editMessageText")
		if len(edits) < 2 {
			t.Fatalf("rich rejection did not fall back: %d edits", len(edits))
		}
		last := edits[len(edits)-1].payload
		if richHTML(last) != "" {
			t.Fatalf("fallback is still rich: %#v", last)
		}
		plain := text(last["text"])
		if plain != "译文：你好\n\n原文：Hello plain" {
			t.Fatalf("plain fallback = %q", plain)
		}
		assertEmptyKeyboard(t, last)
	})
	t.Run("source over limit is rejected", func(t *testing.T) {
		env := newReplyTestEnv(t)
		tooLong := strings.Repeat("a", maxTextTranslateSourceRunes+1)
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("145", "45", "42", "1001", tooLong)); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 0 || len(env.fake.find("sendRichMessage")) != 0 {
			t.Fatalf("over-limit source reached translation: %#v", env.fake.calls)
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), textTranslateInputTooLong+"\n错误码：TRANSLATE_DELIVERY_FAILED\n\n#") {
			t.Fatalf("over-limit reply = %#v", sent)
		}
		assertTranslationNoticeTerminal(t, env.store, text(sent["text"]))
	})
}

func TestTranslationPlaceholderMissingMessageIDIsUnknown(t *testing.T) {
	t.Setenv(logging.LevelEnv, "info")
	previous := logging.Default()
	var logs bytes.Buffer
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	env := newReplyTestEnv(t)
	env.fake.sendRichResponse = `{"ok":true,"result":true}`
	traceID := env.store.Start()
	ctx := env.store.ToContext(context.Background(), traceID)
	err := env.handler.handleMessageTranslate(ctx, "42", "77", "1001", "hello")
	if !errors.Is(err, errTelegramMessageIDMissing) {
		t.Fatalf("translation result = %v, want missing placeholder id", err)
	}
	if env.translatorProvider.calls.Load() != 0 {
		t.Fatalf("translation ran without an editable placeholder: %d calls", env.translatorProvider.calls.Load())
	}
	if got := env.fake.find("editMessageText"); len(got) != 0 {
		t.Fatalf("translation edited without a message id: %#v", got)
	}
	if !strings.Contains(logs.String(), `"stage":"terminal"`) ||
		!strings.Contains(logs.String(), `"outcome":"delivery_unknown"`) ||
		!strings.Contains(logs.String(), `"trace_id":"`+traceID+`"`) {
		t.Fatalf("missing placeholder has no correlated unknown terminal: %s", logs.String())
	}
}

func TestPrivateTranslationDedup(t *testing.T) {
	env := newReplyTestEnv(t)
	env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
	update := privateMessageUpdate("150", "50", "42", "1001", "Hello dedup")
	for _, id := range []string{"150", "151"} {
		next := update
		if id == "151" {
			next = privateMessageUpdate(id, "50", "42", "1001", "Hello dedup")
		}
		if err := env.handler.Handle(context.Background(), next); err != nil {
			t.Fatal(err)
		}
	}
	if env.translatorProvider.calls.Load() != 1 || len(env.fake.find("sendRichMessage")) != 1 {
		t.Fatalf("duplicate message translated twice: provider=%d placeholders=%d",
			env.translatorProvider.calls.Load(), len(env.fake.find("sendRichMessage")))
	}
}

func TestGroupFyReplyTranslatesTarget(t *testing.T) {
	cases := []struct {
		name       string
		command    string
		target     func() map[string]any
		expected   string
		expectURL  string
		noProvider bool
	}{
		{
			name:     "text",
			command:  "/fy",
			target:   func() map[string]any { return replyTarget("1001", "-1001", "Hello group") },
			expected: "Hello group",
		},
		{
			name:     "bot username case insensitive",
			command:  "/FY@XPOST_BOT",
			target:   func() map[string]any { return replyTarget("1001", "-1001", "Named bot") },
			expected: "Named bot",
		},
		{
			name:    "media caption",
			command: "/fy",
			target: func() map[string]any {
				target := replyTarget("1001", "-1001", "")
				target["photo"] = []any{map[string]any{"file_id": "p"}}
				target["caption"] = "Caption in group"
				return target
			},
			expected: "Caption in group",
		},
		{
			name:       "X link stays original without provider",
			command:    "/fy",
			target:     func() map[string]any { return replyTarget("1001", "-1001", "https://x.com/alice/status/123456") },
			expectURL:  "https://x.com/alice/status/123456",
			noProvider: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newReplyTestEnv(t)
			env.translatorProvider.reply = func(source string) (int, string) {
				if strings.Contains(source, "[[XPOST_URL_0]]") {
					return http.StatusOK, "群组译文 [[XPOST_URL_0]]"
				}
				return http.StatusOK, "群组译文"
			}
			trigger := replyMessage("2001", "-1001", "supergroup", "1001", tc.command)
			withReply(trigger, tc.target())
			if err := env.handler.Handle(context.Background(), map[string]any{"update_id": "200", "message": trigger}); err != nil {
				t.Fatal(err)
			}
			sends := env.fake.find("sendRichMessage")
			if len(sends) != 1 {
				t.Fatalf("sendRichMessage calls = %d, want placeholder", len(sends))
			}
			if reply := objectOf(sends[0].payload["reply_parameters"]); reply["message_id"] != "2001" {
				t.Fatalf("placeholder reply target = %#v", sends[0].payload["reply_parameters"])
			}
			sources := env.translatorProvider.sourceSnapshot()
			if tc.noProvider {
				if len(sources) != 0 {
					t.Fatalf("non-prose reply called provider: %#v", sources)
				}
			} else if len(sources) != 1 || sources[0] != tc.expected {
				t.Fatalf("provider sources = %#v, want %q", sources, tc.expected)
			}
			if env.upstreamHits.Load() != 0 {
				t.Fatalf("group /fy reply hit upstream card parse: %d", env.upstreamHits.Load())
			}
			final := env.fake.last("editMessageText")
			if final == nil || payloadIsProgress(final) {
				t.Fatalf("group final translation = %#v", final)
			}
			html := richHTML(final)
			if tc.noProvider {
				if strings.Contains(html, "群组译文") {
					t.Fatalf("non-prose reply was replaced by a translation: %#v", final)
				}
			} else if !strings.Contains(html, "群组译文") {
				t.Fatalf("group final translation = %#v", final)
			}
			if tc.expectURL != "" && !strings.Contains(html, tc.expectURL) {
				t.Fatalf("group final translation did not restore %q: %q", tc.expectURL, html)
			}
			if strings.Contains(html, "XPOST_URL") {
				t.Fatalf("group final translation leaked URL placeholder: %q", html)
			}
			assertEmptyKeyboard(t, final)
		})
	}
}

func TestGroupFyReplyHintsAndIgnoredCases(t *testing.T) {
	t.Run("reply without text or caption", func(t *testing.T) {
		env := newReplyTestEnv(t)
		target := replyTarget("1001", "-1001", "")
		target["photo"] = []any{map[string]any{"file_id": "p"}}
		trigger := replyMessage("2001", "-1001", "supergroup", "1001", "/fy")
		withReply(trigger, target)
		if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
			t.Fatal(err)
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), textTranslateReplyEmpty+"\n错误码：TRANSLATE_DELIVERY_FAILED\n\n#") {
			t.Fatalf("empty reply hint = %#v", sent)
		}
		assertNoRichSideEffects(t, env)
	})
	t.Run("non-reply /fy ignored", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := replyMessage("2001", "-1001", "supergroup", "1001", "/fy")
		assertReplyIgnored(t, env, map[string]any{"message": msg})
	})
	t.Run("/fy other bot ignored", func(t *testing.T) {
		env := newReplyTestEnv(t)
		trigger := replyMessage("2001", "-1001", "supergroup", "1001", "/fy@other_bot")
		withReply(trigger, replyTarget("1001", "-1001", "target text"))
		assertReplyIgnored(t, env, map[string]any{"message": trigger})
	})
	t.Run("group ordinary text still ignored", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := replyMessage("2001", "-1001", "supergroup", "1001", "普通群消息")
		assertReplyIgnored(t, env, map[string]any{"message": msg})
	})
	t.Run("private unmatched /fy other bot ignored", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := replyMessage("2001", "42", "private", "1001", "/fy@other_bot")
		assertReplyIgnored(t, env, map[string]any{"message": msg})
	})
	t.Run("private unknown slash command ignored", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := replyMessage("2001", "42", "private", "1001", "/othercmd")
		assertReplyIgnored(t, env, map[string]any{"message": msg})
	})
	t.Run("external reply /fy returns hint", func(t *testing.T) {
		env := newReplyTestEnv(t)
		trigger := replyMessage("2001", "42", "private", "1001", "/fy")
		trigger["external_reply"] = map[string]any{"chat": map[string]any{"id": "99"}, "message_id": "100"}
		if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
			t.Fatal(err)
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), textTranslateExternalReply+"\n错误码：TRANSLATE_DELIVERY_FAILED\n\n#") {
			t.Fatalf("external reply hint = %#v", sent)
		}
		assertNoRichSideEffects(t, env)
	})
	t.Run("private reply /fy translates target", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "私聊译文" }
		trigger := replyMessage("2001", "42", "private", "1001", "/fy")
		withReply(trigger, replyTarget("1001", "42", "Private target"))
		if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
			t.Fatal(err)
		}
		sources := env.translatorProvider.sourceSnapshot()
		if len(sources) != 1 || sources[0] != "Private target" {
			t.Fatalf("private /fy sources = %#v", sources)
		}
		if final := env.fake.last("editMessageText"); final == nil || !strings.Contains(richHTML(final), "私聊译文") {
			t.Fatalf("private /fy final = %#v", final)
		}
	})
}

func TestPrivateTranslationLogsExcludeContent(t *testing.T) {
	t.Setenv("LOG_LEVEL", "debug")
	env := newReplyTestEnv(t)
	env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "秘密译文" }
	var logs bytes.Buffer
	previous := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	if err := env.handler.Handle(context.Background(), privateMessageUpdate("160", "60", "42", "1001", "SECRET-PRIVATE-SOURCE")); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, forbidden := range []string{"SECRET-PRIVATE-SOURCE", "秘密译文", "test-provider-secret", "reply-test-token"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("logs leaked %q:\n%s", forbidden, out)
		}
	}
}

func TestInlineXTargetsKeepValidLinkAndFlags(t *testing.T) {
	cases := []struct {
		query    string
		prefix   string
		id       string
		flags    string
		link     string
		thumbURL bool
	}{
		{"-T https://x.com/alice/status/123456", "xpost-s", "123456", "-t", "https://x.com/alice/status/123456", true},
		{"-P https://x.com/alice/status/123456", "xpost-s", "123456", "-p", "https://x.com/alice/status/123456", true},
		{"-fsT https://x.com/alice/status/123456", "xpost-s", "123456", "-fst", "https://x.com/alice/status/123456", true},
		{"https://x.com/alice/status/123456 -p", "xpost-s", "123456", "-p", "https://x.com/alice/status/123456", true},
		{"https://x.com/i/article/1234567890", "xpost-a", "1234567890", "", "https://x.com/i/article/1234567890", false},
		{"-T https://x.com/i/article/1234567890", "xpost-a", "1234567890", "-t", "https://x.com/i/article/1234567890", false},
		{"123456", "xpost-s", "123456", "", "https://x.com/i/status/123456", true},
		{"-t 123456", "xpost-s", "123456", "-t", "https://x.com/i/status/123456", true},
		{"12345", "xpost-s", "12345", "", "https://x.com/i/status/12345", true},
		{"https://x.com/alice/status/123456。", "xpost-s", "123456", "", "https://x.com/alice/status/123456", true},
		{"https://x.com/alice/status/123456」", "xpost-s", "123456", "", "https://x.com/alice/status/123456", true},
		{"https://x.com/alice/status/123456”", "xpost-s", "123456", "", "https://x.com/alice/status/123456", true},
		{"-T https://x.com/alice/status/123456。", "xpost-s", "123456", "-t", "https://x.com/alice/status/123456", true},
		{"https://x.com/i/article/1234567890。", "xpost-a", "1234567890", "", "https://x.com/i/article/1234567890", false},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			env := newReplyTestEnv(t)
			if err := env.handler.Handle(context.Background(), map[string]any{
				"inline_query": map[string]any{"id": "q-" + textTranslateHash(tc.query), "query": tc.query, "from": map[string]any{"id": "42"}},
			}); err != nil {
				t.Fatal(err)
			}
			answer := env.fake.last("answerInlineQuery")
			results, _ := answer["results"].([]any)
			if len(results) != 1 {
				t.Fatalf("results = %#v", answer["results"])
			}
			result := objectOf(results[0])
			resultID := text(result["id"])
			if strings.HasPrefix(resultID, "xpost-t") {
				t.Fatalf("%q entered the translation lane: %#v", tc.query, result)
			}
			pattern := statusResultPattern
			if tc.prefix == "xpost-a" {
				pattern = articleResultPattern
			}
			match := pattern.FindStringSubmatch(resultID)
			if match == nil || match[1] != tc.id || match[2] != tc.flags {
				t.Fatalf("%q result id = %q, want id=%s flags=%q", tc.query, resultID, tc.id, tc.flags)
			}
			content := objectOf(result["input_message_content"])
			doc := text(objectOf(content["rich_message"])["html"])
			if !strings.Contains(doc, `<a href="`+tc.link+`">`+tc.link+`</a>`) {
				t.Fatalf("%q footer link = %q, want %q", tc.query, doc, tc.link)
			}
			if strings.Contains(doc, `href="123456`) || strings.Contains(doc, `href="-`) {
				t.Fatalf("%q footer carries a non-URL link: %q", tc.query, doc)
			}
			rows := objectOf(result["reply_markup"])["inline_keyboard"].([]any)
			button := objectOf(rows[0].([]any)[0])
			if button["url"] != tc.link {
				t.Fatalf("%q button url = %#v, want %q", tc.query, button["url"], tc.link)
			}
			_, hasThumb := result["thumbnail_url"]
			if hasThumb != tc.thumbURL {
				t.Fatalf("%q thumbnail present = %v, want %v: %#v", tc.query, hasThumb, tc.thumbURL, result)
			}
			if tc.thumbURL {
				thumb := text(result["thumbnail_url"])
				if !strings.Contains(thumb, "/api/card/"+tc.id) || !strings.Contains(thumb, "thumb=1") ||
					strings.Contains(thumb, "。") || strings.Contains(thumb, "」") {
					t.Fatalf("%q thumbnail url = %q", tc.query, thumb)
				}
			}
			if env.translatorProvider.calls.Load() != 0 || env.upstreamHits.Load() != 0 {
				t.Fatalf("%q inline preview called upstream/translator: hits=%d translate=%d",
					tc.query, env.upstreamHits.Load(), env.translatorProvider.calls.Load())
			}
		})
	}
}

func TestInlinePlainTextTrimsAndKeepsXExceptions(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
	handler, fake := newFYHandler(t, translator, 20)

	candidate := inlineFY(t, handler, fake, "  Hello world  ", "42")
	if candidate == nil {
		t.Fatal("plain text with outer whitespace returned no candidate")
	}
	if err := chooseFYCandidate(handler, candidate, "  Hello world  ", "42", "im-space-trim"); err != nil {
		t.Fatal(err)
	}
	if sources := provider.sourceSnapshot(); len(sources) != 1 || sources[0] != "Hello world" {
		t.Fatalf("provider sources = %#v, want trimmed plain text", sources)
	}

	// A plain text query at the 255/256 rune boundary uses the same cap as fy.
	for _, tc := range []struct {
		length int
		hint   bool
	}{{255, false}, {256, true}, {257, true}} {
		query := strings.Repeat("a", tc.length)
		result := inlineFY(t, handler, fake, query, "42")
		if result == nil {
			t.Fatalf("%d-rune query returned no result", tc.length)
		}
		body := text(objectOf(result["input_message_content"])["message_text"])
		if strings.Contains(body, "256") != tc.hint {
			t.Fatalf("%d-rune query hint=%v, body=%q", tc.length, tc.hint, body)
		}
	}
}

func TestInlineFyLinkWithTrailingCJKPunctuation(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "链接 [[XPOST_URL_0]]。" }
	handler, fake := newFYHandler(t, translator, 20)
	const query = "fy https://x.com/alice/status/123456。"
	candidate := inlineFY(t, handler, fake, query, "42")
	if candidate == nil {
		t.Fatal("explicit fy link returned no candidate")
	}
	if _, ok := candidate["thumbnail_url"]; ok {
		t.Fatalf("explicit fy link became an X candidate: %#v", candidate)
	}
	if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-cjk-punct"); err != nil {
		t.Fatal(err)
	}
	if sources := provider.sourceSnapshot(); len(sources) != 0 {
		t.Fatalf("URL-only fy query called provider: %#v", sources)
	}
	html := richHTML(fake.last("editMessageText"))
	if !strings.Contains(html, "https://x.com/alice/status/123456。") || strings.Contains(html, "XPOST_URL") {
		t.Fatalf("final translation = %q", html)
	}
}

func TestPrivateCaptionBoundaryAndEmptyMedia(t *testing.T) {
	t.Run("caption at limit translates", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.translatorProvider.reply = func(string) (int, string) {
			return http.StatusOK, strings.Repeat("汉", maxCaptionTranslateSourceRunes/8)
		}
		update := privateMessageUpdate("170", "70", "42", "1001", "")
		msg := update["message"].(map[string]any)
		msg["photo"] = []any{map[string]any{"file_id": "p"}}
		msg["caption"] = strings.Repeat("c", maxCaptionTranslateSourceRunes)
		if err := env.handler.Handle(context.Background(), update); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() == 0 || len(env.fake.find("sendRichMessage")) != 1 {
			t.Fatalf("caption at limit was not translated: calls=%d placeholders=%d",
				env.translatorProvider.calls.Load(), len(env.fake.find("sendRichMessage")))
		}
		if final := env.fake.last("editMessageText"); final == nil || payloadIsProgress(final) {
			t.Fatalf("caption at limit left placeholder: %#v", final)
		}
	})
	t.Run("caption over limit rejected", func(t *testing.T) {
		env := newReplyTestEnv(t)
		update := privateMessageUpdate("171", "71", "42", "1001", "")
		msg := update["message"].(map[string]any)
		msg["photo"] = []any{map[string]any{"file_id": "p"}}
		msg["caption"] = strings.Repeat("c", maxCaptionTranslateSourceRunes+1)
		if err := env.handler.Handle(context.Background(), update); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 0 || len(env.fake.find("sendRichMessage")) != 0 {
			t.Fatalf("over-limit caption entered translation: %#v", env.fake.calls)
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), textTranslateInputTooLong+"\n错误码：TRANSLATE_DELIVERY_FAILED\n\n#") {
			t.Fatalf("over-limit caption reply = %#v", sent)
		}
	})
	t.Run("media without caption ignored", func(t *testing.T) {
		env := newReplyTestEnv(t)
		update := privateMessageUpdate("172", "72", "42", "1001", "")
		msg := update["message"].(map[string]any)
		msg["photo"] = []any{map[string]any{"file_id": "p"}}
		if err := env.handler.Handle(context.Background(), update); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 0 || len(env.fake.calls) != 0 {
			t.Fatalf("empty media produced calls: %#v", env.fake.calls)
		}
	})
}

func TestPrivateFyReplyEdgeCases(t *testing.T) {
	t.Run("private non-reply /fy ignored", func(t *testing.T) {
		env := newReplyTestEnv(t)
		assertReplyIgnored(t, env, map[string]any{"message": replyMessage("2001", "42", "private", "1001", "/fy")})
	})
	t.Run("private reply /fy other bot never translates", func(t *testing.T) {
		env := newReplyTestEnv(t)
		trigger := replyMessage("2001", "42", "private", "1001", "/fy@other_bot")
		withReply(trigger, replyTarget("1001", "42", "private target"))
		if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 0 || len(env.fake.find("sendRichMessage")) != 0 {
			t.Fatalf("/fy@other_bot triggered translation: %#v", env.fake.calls)
		}
	})
	t.Run("group reply over limit rejected", func(t *testing.T) {
		env := newReplyTestEnv(t)
		trigger := replyMessage("2001", "-1001", "supergroup", "1001", "/fy")
		target := replyTarget("1001", "-1001", strings.Repeat("a", maxTextTranslateSourceRunes+1))
		withReply(trigger, target)
		if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 0 || len(env.fake.find("sendRichMessage")) != 0 {
			t.Fatalf("over-limit /fy target entered translation: %#v", env.fake.calls)
		}
		sent := env.fake.last("sendMessage")
		if sent == nil || !strings.Contains(text(sent["text"]), textTranslateInputTooLong+"\n错误码：TRANSLATE_DELIVERY_FAILED\n\n#") {
			t.Fatalf("over-limit /fy reply = %#v", sent)
		}
	})
}

func TestTextTranslatePlaceholderAndPlainFallbackErrors(t *testing.T) {
	t.Run("rich placeholder rejected falls back to plain placeholder", func(t *testing.T) {
		env := newReplyTestEnv(t)
		env.translatorProvider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
		env.fake.reject = func(method string, payload map[string]any) bool {
			return method == "sendRichMessage"
		}
		if err := env.handler.Handle(context.Background(), privateMessageUpdate("180", "80", "42", "1001", "Hello placeholder")); err != nil {
			t.Fatal(err)
		}
		if env.translatorProvider.calls.Load() != 1 {
			t.Fatalf("provider calls = %d, want 1", env.translatorProvider.calls.Load())
		}
		sent := env.fake.find("sendMessage")
		if len(sent) != 1 || text(sent[0].payload["text"]) != textTranslateChatWait {
			t.Fatalf("plain placeholder fallback = %#v", sent)
		}
		final := env.fake.last("editMessageText")
		if final == nil || payloadIsProgress(final) || !strings.Contains(richHTML(final), "你好") {
			t.Fatalf("final after plain placeholder = %#v", final)
		}
	})
	t.Run("plain fallback error is returned and retry is allowed", func(t *testing.T) {
		translator, provider := newTextTranslateProvider(t, 0)
		provider.reply = func(string) (int, string) { return http.StatusOK, "你好" }
		handler, fake := newFYHandler(t, translator, 20)
		fake.reject = func(method string, payload map[string]any) bool {
			return method == "editMessageText"
		}
		const query = "fy Hello world"
		candidate := inlineFY(t, handler, fake, query, "42")
		if candidate == nil {
			t.Fatal("missing candidate")
		}
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-plain-error"); err == nil {
			t.Fatal("plain fallback error was swallowed")
		}
		if provider.calls.Load() != 1 {
			t.Fatalf("provider calls = %d, want 1", provider.calls.Load())
		}
		if attempts := len(fake.find("editMessageText")); attempts != 2 {
			t.Fatalf("edit attempts = %d, want rich then plain", attempts)
		}
		fake.reject = nil
		if err := chooseFYCandidate(handler, candidate, query, "42", "im-fy-plain-error"); err != nil {
			t.Fatalf("retry after error: %v", err)
		}
		if provider.calls.Load() != 1 {
			t.Fatalf("retry re-called provider: %d", provider.calls.Load())
		}
		if final := fake.last("editMessageText"); final == nil || !strings.Contains(richHTML(final), "你好") {
			t.Fatalf("retry final = %#v", final)
		}
	})
}
