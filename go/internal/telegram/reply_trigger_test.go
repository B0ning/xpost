package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/upstream"
)

const replyTestBotUsername = "xpost_bot"

type replyTestEnv struct {
	handler            *Handler
	fake               *telegramFake
	store              *trace.Store
	upstreamHits       *atomic.Int64
	translatorProvider *textTranslateProvider
}

func newReplyTestEnv(t *testing.T) *replyTestEnv {
	t.Helper()
	const status = `{"status":{
		"id":"123456","url":"https://x.com/alice/status/123456","text":"hello world","lang":"en",
		"created_at":"Tue, 26 Nov 2026 18:01:29 GMT","likes":12,"replies":3,"retweets":4,"views":500,
		"author":{"name":"Alice","screen_name":"alice","avatar_url":""}
	}}`
	var hits atomic.Int64
	upstreamFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(status))
	}))
	t.Cleanup(upstreamFake.Close)

	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, "你好，世界" }
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamFake.URL, VXBase: upstreamFake.URL, FXFallback: upstreamFake.URL,
			Timeout: time.Second, HTTPClient: upstreamFake.Client(),
		}),
		Translator: translator,
	})
	tgFake := &telegramFake{}
	tgServer := httptest.NewServer(http.HandlerFunc(tgFake.handler))
	t.Cleanup(tgServer.Close)
	store := trace.NewStore(200, 128)
	handler := New(Config{
		Token: "reply-test-token", APIBase: tgServer.URL, PublicBase: "https://xpost.test",
		Client: tgServer.Client(), Traces: store, BotUsername: replyTestBotUsername,
		TextTranslatePerMin: 100,
	}, svc)
	return &replyTestEnv{
		handler: handler, fake: tgFake, store: store,
		upstreamHits: &hits, translatorProvider: provider,
	}
}

func entitySpan(rawValue, needle, entityType string) map[string]any {
	index := strings.Index(rawValue, needle)
	if index < 0 {
		panic("entity needle not found: " + needle)
	}
	offset := len(utf16.Encode([]rune(rawValue[:index])))
	length := len(utf16.Encode([]rune(needle)))
	return map[string]any{"type": entityType, "offset": offset, "length": length}
}

func replyMessage(id, chatID, chatType, fromID, text string) map[string]any {
	return map[string]any{
		"message_id": id,
		"chat":       map[string]any{"id": chatID, "type": chatType},
		"from":       map[string]any{"id": fromID, "is_bot": false},
		"text":       text,
	}
}

func replyTarget(id, chatID, text string) map[string]any {
	return replyMessage(id, chatID, "private", "999", text)
}

func groupMentionMessage(id, chatID, text, username string) map[string]any {
	msg := replyMessage(id, chatID, "supergroup", "1001", text)
	token := "@" + username
	msg["entities"] = []any{entitySpan(text, token, "mention")}
	return msg
}

func withReply(trigger, target map[string]any) map[string]any {
	trigger["reply_to_message"] = target
	return trigger
}

func spanEntityWithOptions(rawValue, needle, entityType string, options map[string]any) map[string]any {
	entity := entitySpan(rawValue, needle, entityType)
	for key, value := range options {
		entity[key] = value
	}
	return entity
}

func handleWithTraceCount(env *replyTestEnv, update map[string]any) (error, int64) {
	var events atomic.Int64
	trace.SetSink(func(context.Context, string, string, bool) { events.Add(1) })
	err := func() error {
		defer trace.SetSink(nil)
		return env.handler.Handle(context.Background(), update)
	}()
	return err, events.Load()
}

func assertNoRichSideEffects(t *testing.T, env *replyTestEnv) {
	t.Helper()
	for _, method := range []string{"sendRichMessage", "editMessageText", "editMessageMedia", "deleteMessage", "sendPhoto"} {
		if calls := env.fake.find(method); len(calls) != 0 {
			t.Fatalf("unexpected %s calls: %#v", method, calls)
		}
	}
	if got := env.upstreamHits.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
	if got := env.translatorProvider.calls.Load(); got != 0 {
		t.Fatalf("translator calls = %d, want 0", got)
	}
}

func assertReplyRejected(t *testing.T, env *replyTestEnv, update map[string]any, triggerID string) {
	t.Helper()
	err, events := handleWithTraceCount(env, update)
	if err != nil {
		t.Fatalf("rejected reply returned error: %v", err)
	}
	sends := env.fake.find("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("fixed error sends = %d, want 1; calls=%#v", len(sends), env.fake.calls)
	}
	payload := sends[0].payload
	if payload["text"] != unsupportedReplyText {
		t.Fatalf("fixed error text = %#v", payload["text"])
	}
	if preview := objectOf(payload["link_preview_options"]); preview["is_disabled"] != true {
		t.Fatalf("fixed error must disable link preview: %#v", payload["link_preview_options"])
	}
	if reply := objectOf(payload["reply_parameters"]); reply["message_id"] != triggerID {
		t.Fatalf("fixed error reply target = %#v, want %q", payload["reply_parameters"], triggerID)
	}
	if strings.Contains(payload["text"].(string), "http") || strings.Contains(payload["text"].(string), "#") ||
		strings.Contains(payload["text"].(string), "via") {
		t.Fatalf("fixed error leaked link/trace metadata: %#v", payload["text"])
	}
	assertNoRichSideEffects(t, env)
	if events != 0 {
		t.Fatalf("rejected reply wrote %d trace event(s), want 0", events)
	}
}

func assertReplyIgnored(t *testing.T, env *replyTestEnv, update map[string]any) {
	t.Helper()
	err, events := handleWithTraceCount(env, update)
	if err != nil {
		t.Fatalf("ignored message returned error: %v", err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 0 {
		t.Fatalf("ignored message sent fixed error: %#v", sends)
	}
	assertNoRichSideEffects(t, env)
	if events != 0 {
		t.Fatalf("ignored message wrote %d trace event(s), want 0", events)
	}
}

func TestSupportedXLinkParsing(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		ok   bool
		kind string
		id   string
		link string
	}{
		{"https://x.com/alice/status/123456", true, "status", "123456", "https://x.com/alice/status/123456"},
		{"https://www.x.com/alice/status/123456?s=20&t=abc", true, "status", "123456", "https://www.x.com/alice/status/123456"},
		{"https://mobile.twitter.com/i/status/123456", true, "status", "123456", "https://mobile.twitter.com/i/status/123456"},
		{"http://twitter.com:443/alice/status/123466", true, "status", "123466", "http://twitter.com:443/alice/status/123466"},
		{"https://x.com/status/123456", true, "status", "123456", "https://x.com/status/123456"},
		{"x.com/alice/status/123456", true, "status", "123456", "https://x.com/alice/status/123456"},
		{"https://X.COM/alice/STATUS/123456", true, "status", "123456", "https://X.COM/alice/status/123456"},
		{"https://x.com/i/article/1234567890", true, "article", "1234567890", "https://x.com/i/article/1234567890"},
		{"https://fxtwitter.com/alice/status/123456", false, "", "", ""},
		{"https://example.com/alice/status/123456", false, "", "", ""},
		{"https://x.com.evil.com/alice/status/123456", false, "", "", ""},
		{"https://user@x.com/alice/status/123456", false, "", "", ""},
		{"https://x.com:444/alice/status/123456", false, "", "", ""},
		{"ftp://x.com/alice/status/123456", false, "", "", ""},
		{"https://x.com/alice/status/abc", false, "", "", ""},
		{"https://x.com/alice/status/123456/extra", false, "", "", ""},
		{"https://x.com/i/article/1234", false, "", "", ""},
		{"https://x.com/i/web/status/123456/video/1?s=20#share", true, "status", "123456", "https://x.com/i/web/status/123456"},
		{"https://x.com/alice/status/123456/photo/0", false, "", "", ""},
		{"/alice/status/123456", false, "", "", ""},
		{"123456", false, "", "", ""},
		{"https://x.com/alice/article/123456", false, "", "", ""},
		{"https://x.com/redirect?u=https://x.com/alice/status/123456", false, "", "", ""},
		{"https://x.com/@alice/status/123456", false, "", "", ""},
	} {
		link, ok := parseSupportedXLink(tc.raw)
		if ok != tc.ok {
			t.Fatalf("parse %q ok=%v, want %v", tc.raw, ok, tc.ok)
		}
		if !ok {
			continue
		}
		if link.kind != tc.kind || link.id != tc.id || link.link != tc.link {
			t.Fatalf("parse %q = %#v, want kind=%s id=%s link=%s", tc.raw, link, tc.kind, tc.id, tc.link)
		}
	}
}

func TestExtractSupportedXLinksFromEntitiesAndText(t *testing.T) {
	t.Run("url entity after emoji", func(t *testing.T) {
		const url = "https://x.com/alice/status/123456"
		text := "😀 " + url
		links := extractSupportedXLinks(text, []any{entitySpan(text, url, "url")})
		if len(links) != 1 || links[0].id != "123456" {
			t.Fatalf("links = %#v", links)
		}
	})
	t.Run("text_link hidden target", func(t *testing.T) {
		text := "看这里"
		entity := spanEntityWithOptions(text, text, "text_link", map[string]any{"url": "https://x.com/i/article/1234567890"})
		links := extractSupportedXLinks(text, []any{entity})
		if len(links) != 1 || links[0].kind != "article" || links[0].id != "1234567890" {
			t.Fatalf("links = %#v", links)
		}
	})
	t.Run("duplicate normalized links dedupe", func(t *testing.T) {
		text := "https://x.com/alice/status/123456 https://twitter.com/i/web/status/123456/photo/1?s=20"
		links := extractSupportedXLinks(text, nil)
		if len(links) != 1 {
			t.Fatalf("duplicate links = %#v, want one", links)
		}
	})
	t.Run("different links count two", func(t *testing.T) {
		text := "https://x.com/alice/status/111111 https://x.com/alice/status/222222"
		links := extractSupportedXLinks(text, nil)
		if len(links) != 2 {
			t.Fatalf("links = %#v, want two", links)
		}
	})
	t.Run("bare host with explicit port", func(t *testing.T) {
		text := "看看（x.com:443/i/status/123456/photo/1?s=20）"
		links := extractSupportedXLinks(text, nil)
		if len(links) != 1 || links[0].link != "https://x.com:443/i/status/123456" {
			t.Fatalf("links = %#v, want one normalized link", links)
		}
	})
	t.Run("unsupported or embedded links are ignored", func(t *testing.T) {
		for _, text := range []string{
			"https://example.com/alice/status/123456",
			"https://example.com/?next=https://x.com/alice/status/123456",
			"prefixhttps://x.com/alice/status/123456",
			"https://x.com/alice/status/123456(extra)",
			"x.com:444/status/123456",
			"/alice/status/123456",
			"123456",
		} {
			if links := extractSupportedXLinks(text, nil); len(links) != 0 {
				t.Errorf("extract %q = %#v, want none", text, links)
			}
		}
	})
}

func TestMessageMentionsBotEntities(t *testing.T) {
	handler := &Handler{cfg: Config{BotUsername: "@Xpost_Bot"}}
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		msg  map[string]any
		want bool
	}{
		{
			name: "mention after emoji UTF-16 offset",
			msg: func() map[string]any {
				text := "😀 @xpost_bot"
				msg := replyMessage("1", "1", "supergroup", "1", text)
				msg["entities"] = []any{entitySpan(text, "@xpost_bot", "mention")}
				return msg
			}(),
			want: true,
		},
		{
			name: "mention wrong username",
			msg: func() map[string]any {
				text := "@xpost_bot2"
				msg := replyMessage("1", "1", "supergroup", "1", text)
				msg["entities"] = []any{entitySpan(text, text, "mention")}
				return msg
			}(),
			want: false,
		},
		{
			name: "text_mention username",
			msg: func() map[string]any {
				text := "Xpost Bot"
				msg := replyMessage("1", "1", "supergroup", "1", text)
				msg["entities"] = []any{spanEntityWithOptions(text, text, "text_mention", map[string]any{
					"user": map[string]any{"id": json.Number("777"), "username": "Xpost_Bot", "is_bot": true},
				})}
				return msg
			}(),
			want: true,
		},
		{
			name: "bot_command with matching suffix",
			msg: func() map[string]any {
				text := "/parse@xpost_bot"
				msg := replyMessage("1", "1", "supergroup", "1", text)
				msg["entities"] = []any{entitySpan(text, text, "bot_command")}
				return msg
			}(),
			want: true,
		},
		{
			name: "bot_command other suffix",
			msg: func() map[string]any {
				text := "/parse@other_bot"
				msg := replyMessage("1", "1", "supergroup", "1", text)
				msg["entities"] = []any{entitySpan(text, text, "bot_command")}
				return msg
			}(),
			want: false,
		},
		{
			name: "raw mention without entities",
			msg:  replyMessage("1", "1", "supergroup", "1", "hello @xpost_bot"),
			want: true,
		},
		{
			name: "raw wrong username @bot2",
			msg:  replyMessage("1", "1", "supergroup", "1", "hello @xpost_bot2"),
			want: false,
		},
		{
			name: "URL path substring is not a mention",
			msg:  replyMessage("1", "1", "supergroup", "1", "https://x.com/@xpost_bot"),
			want: false,
		},
		{
			name: "URL query substring is not a mention",
			msg:  replyMessage("1", "1", "supergroup", "1", "https://example.com/?u=@xpost_bot"),
			want: false,
		},
		{
			name: "email substring is not a mention",
			msg:  replyMessage("1", "1", "supergroup", "1", "{{EMAIL_x9x4q2m7}}"),
			want: false,
		},
		{
			name: "caption entity mention",
			msg: func() map[string]any {
				msg := replyMessage("1", "1", "supergroup", "1", "")
				msg["caption"] = "@xpost_bot"
				msg["caption_entities"] = []any{entitySpan("@xpost_bot", "@xpost_bot", "mention")}
				return msg
			}(),
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := handler.messageMentionsBot(ctx, tc.msg); got != tc.want {
				t.Fatalf("messageMentionsBot = %v, want %v", got, tc.want)
			}
		})
	}
}

func replyJSONResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"content-type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestReplyTriggerGetMeCachingAndOverride(t *testing.T) {
	t.Run("getMe cached", func(t *testing.T) {
		rt := &roundTripFake{}
		rt.handle = func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
			if method == "getMe" {
				return replyJSONResponse(req, http.StatusOK, `{"ok":true,"result":{"id":777,"username":"Xpost_Bot"}}`), nil
			}
			return nil, nil
		}
		handler := New(Config{
			Token: "reply-test-token", APIBase: "https://telegram.test", PublicBase: "https://xpost.test",
			Client: &http.Client{Transport: rt}, Traces: trace.NewStore(50, 20),
		}, nil)
		for _, id := range []string{"3001", "3002"} {
			text := "😀 @xpost_bot"
			msg := replyMessage(id, "-1001", "supergroup", "1001", text)
			msg["entities"] = []any{entitySpan(text, "@xpost_bot", "mention")}
			msg["reply_to_message"] = replyTarget("10", "-1001", "not a link")
			if err := handler.Handle(context.Background(), map[string]any{"message": msg}); err != nil {
				t.Fatal(err)
			}
		}
		if calls := rt.find("getMe"); len(calls) != 1 {
			t.Fatalf("getMe calls = %d, want cached one", len(calls))
		}
		if calls := rt.find("sendMessage"); len(calls) != 2 {
			t.Fatalf("fixed error sends = %d, want 2", len(calls))
		}
	})

	t.Run("text_mention matches bot id", func(t *testing.T) {
		rt := &roundTripFake{}
		rt.handle = func(req *http.Request, method string, _ map[string]any) (*http.Response, error) {
			if method == "getMe" {
				return replyJSONResponse(req, http.StatusOK, `{"ok":true,"result":{"id":777,"username":"xpost_bot"}}`), nil
			}
			return nil, nil
		}
		handler := New(Config{
			Token: "reply-test-token", APIBase: "https://telegram.test", PublicBase: "https://xpost.test",
			Client: &http.Client{Transport: rt}, Traces: trace.NewStore(50, 20),
		}, nil)
		text := "Xpost Bot"
		msg := replyMessage("3101", "-1001", "supergroup", "1001", text)
		msg["entities"] = []any{spanEntityWithOptions(text, text, "text_mention", map[string]any{
			"user": map[string]any{"id": json.Number("777"), "is_bot": true},
		})}
		msg["reply_to_message"] = replyTarget("10", "-1001", "not a link")
		if err := handler.Handle(context.Background(), map[string]any{"message": msg}); err != nil {
			t.Fatal(err)
		}
		if calls := rt.find("sendMessage"); len(calls) != 1 || calls[0].payload["text"] != unsupportedReplyText {
			t.Fatalf("text_mention id match did not reject: %#v", calls)
		}
	})

	t.Run("config override avoids getMe", func(t *testing.T) {
		env := newReplyTestEnv(t)
		trigger := groupMentionMessage("3201", "-1001", "@xpost_bot", replyTestBotUsername)
		withReply(trigger, replyTarget("10", "-1001", "plain text"))
		assertReplyRejected(t, env, map[string]any{"message": trigger}, "3201")
		if calls := env.fake.find("getMe"); len(calls) != 0 {
			t.Fatalf("configured bot username still called getMe: %#v", calls)
		}
	})
}

func TestReplyTriggerParsesStatusAndTranslation(t *testing.T) {
	env := newReplyTestEnv(t)
	const link = "https://www.x.com/alice/status/123456/photo/1?s=20&t=abc#media"
	targetText := "😀 " + link
	target := replyTarget("1001", "-1001", targetText)
	target["entities"] = []any{entitySpan(targetText, link, "url")}
	triggerText := "😀 @xpost_bot"
	trigger := groupMentionMessage("2001", "-1001", triggerText, replyTestBotUsername)
	withReply(trigger, target)
	if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
		t.Fatalf("reply trigger: %v", err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 0 {
		t.Fatalf("supported reply triggered fixed error: %#v", sends)
	}
	richSends := env.fake.find("sendRichMessage")
	if len(richSends) != 1 {
		t.Fatalf("sendRichMessage calls = %d, want placeholder", len(richSends))
	}
	placeholder := richSends[0].payload
	if reply := objectOf(placeholder["reply_parameters"]); reply["message_id"] != "2001" {
		t.Fatalf("placeholder reply target = %#v", placeholder["reply_parameters"])
	}
	placeholderHTML := richHTML(placeholder)
	if !strings.Contains(placeholderHTML, `via: <a href="https://www.x.com/alice/status/123456">`) ||
		strings.Contains(placeholderHTML, "?s=20") {
		t.Fatalf("placeholder footer did not strip tracking query: %q", placeholderHTML)
	}
	edits := env.fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("reply trigger never delivered final message")
	}
	finalHTML := richHTML(edits[len(edits)-1].payload)
	if !strings.Contains(finalHTML, "hello world") || !strings.Contains(finalHTML, "你好，世界") {
		t.Fatalf("final rich message missing original/translation: %q", finalHTML)
	}
	if !strings.Contains(finalHTML, `via: <a href="https://x.com/alice/status/123456">`) {
		t.Fatalf("final footer lost source link: %q", finalHTML)
	}
	if env.upstreamHits.Load() == 0 || env.translatorProvider.calls.Load() == 0 {
		t.Fatalf("expected upstream/translator reuse, hits=%d translate=%d",
			env.upstreamHits.Load(), env.translatorProvider.calls.Load())
	}
}

func TestReplyTriggerIgnoresTargetFlags(t *testing.T) {
	env := newReplyTestEnv(t)
	target := replyTarget("1001", "-1001", "https://x.com/alice/status/123456 -p -fs")
	trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
	withReply(trigger, target)
	if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
		t.Fatal(err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 0 {
		t.Fatalf("reply target flags triggered fixed error: %#v", sends)
	}
	if media := env.fake.find("editMessageMedia"); len(media) != 0 {
		t.Fatalf("reply target flags should be ignored, got photo edit: %#v", media)
	}
	if len(env.fake.find("sendRichMessage")) != 1 || len(env.fake.find("editMessageText")) == 0 {
		t.Fatalf("reply target flags did not use default delivery: %#v", env.fake.calls)
	}
}

func TestReplyTriggerPrivateWithoutMentionParses(t *testing.T) {
	env := newReplyTestEnv(t)
	target := replyTarget("1001", "42", "https://x.com/alice/status/123456")
	trigger := replyMessage("2001", "42", "private", "1001", "看看这个")
	withReply(trigger, target)
	if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
		t.Fatal(err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 0 {
		t.Fatalf("private reply triggered fixed error: %#v", sends)
	}
	if len(env.fake.find("sendRichMessage")) != 1 || len(env.fake.find("editMessageText")) == 0 {
		t.Fatalf("private reply did not enter deliver flow: %#v", env.fake.calls)
	}
}

func TestReplyTriggerArticleTarget(t *testing.T) {
	handler, fake, _ := newArticleHandler(t,
		`<a href="https://x.com/alice/status/2129747980282737127">the post</a>`)
	handler.cfg.BotUsername = replyTestBotUsername
	const link = "https://x.com/I/ARTICLE/" + testArticleID + "?source=share"
	target := replyTarget("1001", "-1001", link)
	target["entities"] = []any{entitySpan(link, link, "url")}
	trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
	withReply(trigger, target)
	if err := handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
		t.Fatal(err)
	}
	if sends := fake.find("sendMessage"); len(sends) != 0 {
		t.Fatalf("article reply triggered fixed error: %#v", sends)
	}
	if len(fake.find("sendRichMessage")) == 0 || len(fake.find("editMessageText")) == 0 {
		t.Fatalf("article reply did not enter deliver flow: %#v", fake.calls)
	}
	edits := fake.find("editMessageText")
	final := richHTML(edits[len(edits)-1].payload)
	if !strings.Contains(final, "年末总结") {
		t.Fatalf("article reply final message missing article: %q", final)
	}
}

func TestReplyTriggerLinkSourcesAndDedupe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func() map[string]any
	}{
		{"text_link hidden URL", func() map[string]any {
			text := "看这里"
			target := replyTarget("1001", "-1001", text)
			target["entities"] = []any{spanEntityWithOptions(text, text, "text_link", map[string]any{
				"url": "https://x.com/alice/status/123456",
			})}
			return target
		}},
		{"raw URL without entities", func() map[string]any {
			return replyTarget("1001", "-1001", "看看 https://x.com/alice/status/123456，不错")
		}},
		{"duplicate same post deduped", func() map[string]any {
			return replyTarget("1001", "-1001",
				"https://x.com/alice/status/123456 https://twitter.com/alice/status/123456?s=20")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newReplyTestEnv(t)
			trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
			withReply(trigger, tc.target())
			if err := env.handler.Handle(context.Background(), map[string]any{"message": trigger}); err != nil {
				t.Fatal(err)
			}
			if sends := env.fake.find("sendMessage"); len(sends) != 0 {
				t.Fatalf("supported link source triggered fixed error: %#v", sends)
			}
			if len(env.fake.find("sendRichMessage")) != 1 {
				t.Fatalf("supported link source did not enter deliver: %#v", env.fake.calls)
			}
		})
	}
}

func TestReplyTriggerRejectedMatrix(t *testing.T) {
	validTarget := func() map[string]any {
		return replyTarget("1001", "-1001", "https://x.com/alice/status/123456")
	}
	groupWithMention := func(target map[string]any) map[string]any {
		trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
		return withReply(trigger, target)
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
		name    string
		trigger func() map[string]any
	}
	add := func(name string, trigger func() map[string]any) {
		cases = append(cases, struct {
			name    string
			trigger func() map[string]any
		}{name, trigger})
	}

	add("no supported link", func() map[string]any {
		return groupWithMention(replyTarget("1001", "-1001", "just text"))
	})
	add("empty target text", func() map[string]any {
		return groupWithMention(replyTarget("1001", "-1001", "   "))
	})
	add("multiple supported links", func() map[string]any {
		return groupWithMention(replyTarget("1001", "-1001",
			"https://x.com/alice/status/111111 https://x.com/alice/status/222222"))
	})
	add("unsupported domain", func() map[string]any {
		return groupWithMention(replyTarget("1001", "-1001", "https://example.com/alice/status/123456"))
	})
	add("mirror domain", func() map[string]any {
		return groupWithMention(replyTarget("1001", "-1001", "https://fxtwitter.com/alice/status/123456"))
	})
	add("invalid path", func() map[string]any {
		return groupWithMention(replyTarget("1001", "-1001", "https://x.com/alice/status/abc"))
	})
	add("article id too short", func() map[string]any {
		return groupWithMention(replyTarget("1001", "-1001", "https://x.com/i/article/1234"))
	})
	add("channel trigger", func() map[string]any {
		trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
		trigger["chat"] = map[string]any{"id": "-1001", "type": "channel"}
		return withReply(trigger, validTarget())
	})
	add("target forwarded", func() map[string]any {
		target := validTarget()
		target["forward_origin"] = map[string]any{"type": "user", "date": 1}
		return groupWithMention(target)
	})
	add("target sender_chat", func() map[string]any {
		target := validTarget()
		target["sender_chat"] = map[string]any{"id": -1001, "type": "channel"}
		return groupWithMention(target)
	})
	add("target automatic forward", func() map[string]any {
		target := validTarget()
		target["is_automatic_forward"] = true
		return groupWithMention(target)
	})
	add("target bot", func() map[string]any {
		target := validTarget()
		target["from"] = map[string]any{"id": "777", "is_bot": true}
		return groupWithMention(target)
	})
	add("target rich message", func() map[string]any {
		target := validTarget()
		delete(target, "from")
		target["rich_message"] = map[string]any{"html": "<b>x</b>"}
		return groupWithMention(target)
	})
	add("target external reply", func() map[string]any {
		target := validTarget()
		target["external_reply"] = map[string]any{"chat": map[string]any{"id": "1"}}
		return groupWithMention(target)
	})
	add("target via_bot", func() map[string]any {
		target := validTarget()
		target["via_bot"] = map[string]any{"id": "777", "is_bot": true}
		return groupWithMention(target)
	})
	add("target guest caller user", func() map[string]any {
		target := validTarget()
		target["guest_bot_caller_user"] = map[string]any{"id": "777"}
		return groupWithMention(target)
	})
	add("target guest caller chat", func() map[string]any {
		target := validTarget()
		target["guest_bot_caller_chat"] = map[string]any{"id": "-1001"}
		return groupWithMention(target)
	})
	add("target guest query id", func() map[string]any {
		target := validTarget()
		target["guest_query_id"] = "target-guest-query"
		return groupWithMention(target)
	})
	add("target cross chat", func() map[string]any {
		target := validTarget()
		target["chat"] = map[string]any{"id": "-2002", "type": "supergroup"}
		return groupWithMention(target)
	})
	add("target service", func() map[string]any {
		target := validTarget()
		target["pinned_message"] = map[string]any{"message_id": "5"}
		return groupWithMention(target)
	})
	for _, media := range mediaCases {
		media := media
		add("target media "+media.field, func() map[string]any {
			target := validTarget()
			target[media.field] = media.value
			return groupWithMention(target)
		})
	}
	add("trigger media caption mention", func() map[string]any {
		target := validTarget()
		trigger := replyMessage("2001", "-1001", "supergroup", "1001", "")
		trigger["photo"] = []any{map[string]any{"file_id": "p"}}
		trigger["caption"] = "😀 @xpost_bot"
		trigger["caption_entities"] = []any{entitySpan("😀 @xpost_bot", "@xpost_bot", "mention")}
		return withReply(trigger, target)
	})
	add("trigger forwarded", func() map[string]any {
		trigger := groupWithMention(validTarget())
		trigger["forward_origin"] = map[string]any{"type": "user"}
		return trigger
	})
	add("trigger sender_chat", func() map[string]any {
		trigger := groupWithMention(validTarget())
		trigger["sender_chat"] = map[string]any{"id": -1001, "type": "channel"}
		return trigger
	})
	add("trigger service", func() map[string]any {
		trigger := groupWithMention(validTarget())
		trigger["pinned_message"] = map[string]any{"message_id": "5"}
		return trigger
	})
	add("trigger external_reply", func() map[string]any {
		trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
		trigger["external_reply"] = map[string]any{"chat": map[string]any{"id": "-1001"}}
		return trigger
	})
	add("trigger via_bot", func() map[string]any {
		trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
		trigger["via_bot"] = map[string]any{"id": "777", "is_bot": true}
		return withReply(trigger, validTarget())
	})
	add("trigger guest caller user", func() map[string]any {
		trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
		trigger["guest_bot_caller_user"] = map[string]any{"id": "777"}
		return withReply(trigger, validTarget())
	})
	add("trigger guest caller chat", func() map[string]any {
		trigger := groupMentionMessage("2001", "-1001", "@xpost_bot", replyTestBotUsername)
		trigger["guest_bot_caller_chat"] = map[string]any{"id": "-1001"}
		return withReply(trigger, validTarget())
	})
	add("private reply no mention invalid target", func() map[string]any {
		trigger := replyMessage("2001", "42", "private", "1001", "看看")
		return withReply(trigger, replyTarget("1001", "42", "just text"))
	})
	add("private reply explicit mention invalid target", func() map[string]any {
		trigger := replyMessage("2001", "42", "private", "1001", "@xpost_bot")
		trigger["entities"] = []any{entitySpan("@xpost_bot", "@xpost_bot", "mention")}
		return withReply(trigger, replyTarget("1001", "42", "https://example.com/x"))
	})
	add("private reply service trigger", func() map[string]any {
		trigger := replyMessage("2001", "42", "private", "1001", "")
		trigger["new_chat_members"] = []any{map[string]any{"id": "1"}}
		return withReply(trigger, validTarget())
	})
	add("private reply to bot rich message", func() map[string]any {
		target := validTarget()
		target["from"] = map[string]any{"id": "777", "is_bot": true}
		target["rich_message"] = map[string]any{"html": "<b>x</b>"}
		trigger := replyMessage("2001", "42", "private", "1001", "评论")
		return withReply(trigger, target)
	})
	add("group reply to bot rich message", func() map[string]any {
		target := validTarget()
		target["from"] = map[string]any{"id": "777", "is_bot": true}
		target["rich_message"] = map[string]any{"html": "<b>x</b>"}
		return groupWithMention(target)
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newReplyTestEnv(t)
			trigger := tc.trigger()
			assertReplyRejected(t, env, map[string]any{"message": trigger}, text(trigger["message_id"]))
		})
	}
}

func TestReplyTriggerGroupNoMentionAndLegacyDirectCompatibility(t *testing.T) {
	env := newReplyTestEnv(t)
	target := replyTarget("1001", "-1001", "https://x.com/alice/status/123456")
	trigger := replyMessage("2001", "-1001", "supergroup", "1001", "讲讲这个")
	withReply(trigger, target)
	assertReplyIgnored(t, env, map[string]any{"message": trigger})

	botTarget := replyTarget("1002", "-1001", "old rich message")
	botTarget["from"] = map[string]any{"id": "777", "is_bot": true}
	botTarget["rich_message"] = map[string]any{"html": "<b>rich</b>"}
	botReply := replyMessage("2002", "-1001", "supergroup", "1001", "这是一条普通回复")
	withReply(botReply, botTarget)
	assertReplyIgnored(t, env, map[string]any{"message": botReply})

	directTrigger := replyMessage("2003", "-1001", "supergroup", "1001", "https://x.com/alice/status/123456")
	directTrigger["reply_to_message"] = replyTarget("1003", "-1001", "irrelevant target")
	if err := env.handler.Handle(context.Background(), map[string]any{"message": directTrigger}); err != nil {
		t.Fatal(err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 0 {
		t.Fatalf("group no-mention direct link triggered fixed error: %#v", sends)
	}
	if len(env.fake.find("sendRichMessage")) == 0 || len(env.fake.find("editMessageText")) == 0 {
		t.Fatalf("group no-mention direct link lost legacy parsing: %#v", env.fake.calls)
	}
}

func TestReplyTriggerNonReplyServiceAndPrivateMentionIgnored(t *testing.T) {
	t.Run("non-reply service update", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := replyMessage("2001", "-1001", "supergroup", "1001", "")
		msg["new_chat_members"] = []any{map[string]any{"id": "1"}}
		assertReplyIgnored(t, env, map[string]any{"message": msg})
	})
	t.Run("non-reply service update with link text", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := replyMessage("2001", "-1001", "supergroup", "1001", "https://x.com/alice/status/123456")
		msg["pinned_message"] = map[string]any{"message_id": "5"}
		assertReplyIgnored(t, env, map[string]any{"message": msg})
	})
	t.Run("private non-reply mention translates as plain text", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := replyMessage("2001", "42", "private", "1001", "@xpost_bot hello")
		if err := env.handler.Handle(context.Background(), map[string]any{"message": msg}); err != nil {
			t.Fatal(err)
		}
		if len(env.fake.find("sendRichMessage")) != 1 || len(env.fake.find("editMessageText")) == 0 {
			t.Fatalf("private text did not enter translation flow: %#v", env.fake.calls)
		}
		if env.translatorProvider.calls.Load() != 1 || env.upstreamHits.Load() != 0 {
			t.Fatalf("private mention translation calls: translate=%d upstream=%d",
				env.translatorProvider.calls.Load(), env.upstreamHits.Load())
		}
	})
	t.Run("group non-reply mention", func(t *testing.T) {
		env := newReplyTestEnv(t)
		msg := groupMentionMessage("2001", "-1001", "😀 @xpost_bot hello", replyTestBotUsername)
		assertReplyIgnored(t, env, map[string]any{"message": msg})
	})
}

func TestReplyTriggerMediaGroupDedupesFixedError(t *testing.T) {
	env := newReplyTestEnv(t)
	target := replyTarget("1001", "-1001", "https://x.com/alice/status/123456")
	makeItem := func(id string) map[string]any {
		trigger := replyMessage(id, "-1001", "supergroup", "1001", "")
		trigger["media_group_id"] = "album-45"
		trigger["photo"] = []any{map[string]any{"file_id": "p"}}
		trigger["caption"] = "😀 @xpost_bot"
		trigger["caption_entities"] = []any{entitySpan("😀 @xpost_bot", "@xpost_bot", "mention")}
		return withReply(trigger, target)
	}
	err, events := handleWithTraceCount(env, map[string]any{
		"update_id": "500",
		"message":   makeItem("2001"),
	})
	if err != nil {
		t.Fatal(err)
	}
	err, _ = handleWithTraceCount(env, map[string]any{
		"update_id": "501",
		"message":   makeItem("2002"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 1 {
		t.Fatalf("media group fixed error sends = %d, want 1", len(sends))
	}
	if events != 0 {
		t.Fatalf("media group rejection wrote %d trace event(s)", events)
	}
	assertNoRichSideEffects(t, env)

	t.Run("duplicate same message id", func(t *testing.T) {
		env := newReplyTestEnv(t)
		target := replyTarget("1001", "42", "not a link")
		trigger := replyMessage("2101", "42", "private", "1001", "commented")
		withReply(trigger, target)
		for _, updateID := range []string{"600", "601"} {
			if err := env.handler.Handle(context.Background(), map[string]any{
				"update_id": updateID, "message": trigger,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if sends := env.fake.find("sendMessage"); len(sends) != 1 {
			t.Fatalf("duplicate rejected message sends = %d, want 1", len(sends))
		}
	})
}

func TestReplyTriggerDuplicateUpdateAndMessageDedup(t *testing.T) {
	env := newReplyTestEnv(t)
	target := replyTarget("1001", "42", "no link")
	trigger := replyMessage("2201", "42", "private", "1001", "comment")
	withReply(trigger, target)
	update := map[string]any{"update_id": "700", "message": trigger}
	if err := env.handler.Handle(context.Background(), update); err != nil {
		t.Fatal(err)
	}
	if err := env.handler.Handle(context.Background(), update); err != nil {
		t.Fatal(err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 1 {
		t.Fatalf("duplicate update fixed errors = %d, want 1", len(sends))
	}
}

func TestReplyTriggerBotSenderIgnored(t *testing.T) {
	env := newReplyTestEnv(t)
	trigger := groupMentionMessage("2301", "-1001", "@xpost_bot", replyTestBotUsername)
	trigger["from"] = map[string]any{"id": "777", "is_bot": true}
	withReply(trigger, replyTarget("1001", "-1001", "not a link"))
	assertReplyIgnored(t, env, map[string]any{"message": trigger})
}

func TestQueueTransportTraceIsTrackedOnlyForAcceptedBusinessWork(t *testing.T) {
	env := newReplyTestEnv(t)
	traceID := trace.NewID()
	ctx := trace.WithID(context.Background(), traceID)
	message := replyMessage("2410", "42", "private", "1001", "https://x.com/alice/status/123456")
	if err := env.handler.Handle(ctx, map[string]any{"message": message}); err != nil {
		t.Fatal(err)
	}
	events, ok := env.store.Snapshot(traceID)
	if !ok || len(events) == 0 {
		t.Fatalf("accepted business update did not track transport trace: ok=%v events=%#v", ok, events)
	}
}

func TestReplyTriggerRejectionDoesNotWriteSuppliedTrace(t *testing.T) {
	env := newReplyTestEnv(t)
	traceID := env.store.Start()
	ctx := env.store.ToContext(context.Background(), traceID)
	trigger := replyMessage("2401", "42", "private", "1001", "comment")
	withReply(trigger, replyTarget("1001", "42", "no link"))
	if err := env.handler.Handle(ctx, map[string]any{"message": trigger}); err != nil {
		t.Fatal(err)
	}
	if sends := env.fake.find("sendMessage"); len(sends) != 1 {
		t.Fatalf("fixed error sends = %d, want 1", len(sends))
	}
	events, ok := env.store.Snapshot(traceID)
	if !ok || len(events) != 0 {
		t.Fatalf("rejected reply wrote trace events: ok=%v events=%#v", ok, events)
	}
	assertNoRichSideEffects(t, env)
}

func TestPrivateAutoTranslateCanBeDisabled(t *testing.T) {
	env := newReplyTestEnv(t)
	env.handler.cfg.DisablePrivateAutoTranslate = true
	message := replyMessage("900", "42", "private", "1001", "plain text that is not an X query")
	if err := env.handler.Handle(context.Background(), map[string]any{"message": message}); err != nil {
		t.Fatal(err)
	}
	caption := replyMessage("902", "42", "private", "1001", "")
	caption["caption"] = "caption that must stay private"
	caption["photo"] = []any{map[string]any{"file_id": "photo"}}
	if err := env.handler.Handle(context.Background(), map[string]any{"message": caption}); err != nil {
		t.Fatal(err)
	}
	forwarded := replyMessage("903", "42", "private", "1001", "forwarded text that must stay private")
	forwarded["forward_origin"] = map[string]any{"type": "user"}
	if err := env.handler.Handle(context.Background(), map[string]any{"message": forwarded}); err != nil {
		t.Fatal(err)
	}
	forwardedCaption := replyMessage("904", "42", "private", "1001", "")
	forwardedCaption["caption"] = "forwarded caption that must stay private"
	forwardedCaption["forward_origin"] = map[string]any{"type": "user"}
	forwardedCaption["photo"] = []any{map[string]any{"file_id": "forwarded-photo"}}
	if err := env.handler.Handle(context.Background(), map[string]any{"message": forwardedCaption}); err != nil {
		t.Fatal(err)
	}
	assertNoRichSideEffects(t, env)

	explicit := newReplyTestEnv(t)
	explicit.handler.cfg.DisablePrivateAutoTranslate = true

	explicitReply := newReplyTestEnv(t)
	explicitReply.handler.cfg.DisablePrivateAutoTranslate = true
	reply := replyMessage("905", "42", "private", "1001", "/fy")
	withReply(reply, replyTarget("904", "42", "Translate this explicitly."))
	if err := explicitReply.handler.Handle(context.Background(), map[string]any{"message": reply}); err != nil {
		t.Fatal(err)
	}
	if explicitReply.translatorProvider.calls.Load() != 1 || len(explicitReply.fake.find("sendRichMessage")) != 1 {
		t.Fatalf("explicit private /fy was disabled: calls=%d telegram=%#v", explicitReply.translatorProvider.calls.Load(), explicitReply.fake.calls)
	}
	if err := explicit.handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "explicit-fy", "query": "fy hello",
	}}); err != nil {
		t.Fatal(err)
	}
	if len(explicit.fake.find("answerInlineQuery")) != 1 {
		t.Fatal("explicit inline fy was disabled")
	}
	if err := explicit.handler.Handle(context.Background(), map[string]any{"message": replyMessage("901", "42", "private", "1001", "https://x.com/alice/status/123456")}); err != nil {
		t.Fatal(err)
	}
	if explicit.upstreamHits.Load() == 0 {
		t.Fatal("X parsing was disabled with private auto translation")
	}
}
