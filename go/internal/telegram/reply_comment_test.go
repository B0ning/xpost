package telegram

import (
	"context"
	"strings"
	"testing"
	"time"

	"xpost/internal/trace"
)

// Telegram cuts inline queries at 256 characters, so a comment that arrives at
// exactly the cap must not be rendered as if it were complete.
func TestInlineQueryAtCapExplainsTruncation(t *testing.T) {
	handler, fake := newTestHandler(t)
	comment := strings.Repeat("长", 260)
	raw := "https://x.com/alice/status/123456 " + comment
	if len([]rune(raw)) < maxInlineQuery {
		t.Fatalf("fixture too short: %d", len([]rune(raw)))
	}
	raw = string([]rune(raw)[:maxInlineQuery])
	if len([]rune(raw)) != maxInlineQuery {
		t.Fatalf("fixture not at the cap: %d", len([]rune(raw)))
	}
	if err := handler.Handle(context.Background(), map[string]any{
		"inline_query": map[string]any{"id": "q-long", "query": raw},
	}); err != nil {
		t.Fatal(err)
	}
	payload := fake.last("answerInlineQuery")
	results, _ := payload["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %#v", payload["results"])
	}
	result, _ := results[0].(map[string]any)
	if !strings.Contains(text(result["title"]), "评论过长") {
		t.Fatalf("missing truncation hint: %#v", result)
	}
}

// `-T` selects the translation-only view and is case-insensitive; combined
// forms carry it together with the thread switches.
func TestTranslationFlag(t *testing.T) {
	for _, input := range []string{"-t", "-T", "-fst", "-tf", "-fsT"} {
		parsed, ok := parseInlineTarget("123456 " + input)
		if !ok || parsed.id != "123456" || parsed.comment != "" {
			t.Fatalf("%q not parsed: %#v", input, parsed)
		}
		if !parsed.translationOnly {
			t.Fatalf("%q did not set translation-only: %#v", input, parsed)
		}
		if !strings.HasSuffix(parsed.resultID(), "t") || !strings.HasSuffix(parsed.callbackData(), "t") {
			t.Fatalf("%q lost t in result/callback: %q %q", input, parsed.resultID(), parsed.callbackData())
		}
	}
	flags := parseFlagSuffix("-ft")
	if !flags.noFather || flags.noSon || !flags.translationOnly {
		t.Fatalf("suffix parse = %#v", flags)
	}
}

func TestHelpCommandListsFlags(t *testing.T) {
	for _, input := range []string{"/start", "/help", "/START", "/help extra", "/start@xpost_bot", "/HELP@Xpost_Bot"} {
		if !isHelpCommand(input) {
			t.Fatalf("%q must be a help command", input)
		}
	}
	if isHelpCommand("/startle") || isHelpCommand("help") || isHelpCommand("/start@") {
		t.Fatal("non-command text must not trigger help")
	}
	text := helpText()
	for _, want := range []string{"-f", "-s", "-t", "-n", "-p", "-r", "仅显示译文", "无图模式", "图片卡片", "256", "回复", "fy",
		"Guest Mode", "Fragment 用户名", "无需入群", "群/超级群", "纯文字", "单个 X 链接", "统一提示",
		"TELEGRAM_PRIVATE_AUTO_TRANSLATE", "Provider 回退链", "进程内存"} {
		if !strings.Contains(text, want) {
			t.Fatalf("help text lacks %q: %s", want, text)
		}
	}
	handler, fake := newTestHandler(t)
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{"message_id": "1", "text": "/help", "chat": map[string]any{"id": "42"}},
	}); err != nil {
		t.Fatal(err)
	}
	sent := fake.last("sendMessage")
	body, _ := sent["text"].(string)
	if !strings.Contains(body, "-T") || !strings.Contains(body, "-t") ||
		!strings.Contains(body, "-f") || !strings.Contains(body, "-n") || !strings.Contains(body, "-p") || !strings.Contains(body, "-r") {
		t.Fatalf("help not updated: %#v", sent)
	}
}

// Telegram rejects an edit whose content is unchanged; that is a successful
// delivery, not a failure (a duplicate update must not show an error).
func TestNotModifiedIsSuccess(t *testing.T) {
	if !isNotModified(&apiError{method: "editMessageText", status: 400, description: "Bad Request: message is not modified"}) {
		t.Fatal("not-modified not recognised")
	}
	if isNotModified(&apiError{method: "editMessageText", status: 400, description: "Bad Request: chat not found"}) {
		t.Fatal("unrelated error treated as not-modified")
	}
}

func TestRateLimitWait(t *testing.T) {
	wait, ok := rateLimitWait(&apiError{method: "editMessageText", status: 429, description: "Too Many Requests: retry after 7"})
	if !ok || wait != 7*time.Second {
		t.Fatalf("wait=%v ok=%v", wait, ok)
	}
	if _, ok := rateLimitWait(&apiError{status: 400, description: "Bad Request"}); ok {
		t.Fatal("400 treated as rate limit")
	}
}

// The trace id must be printable and quotable: it appears under via and in the
// failure text.
func TestTraceIDRidesAlong(t *testing.T) {
	store := trace.NewStore(10, 20)
	handler, fake := newTestHandler(t)
	handler.cfg.Traces = store
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{"message_id": "10", "text": "123456", "chat": map[string]any{"id": "42"}},
	}); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("no edits")
	}
	final := edits[len(edits)-1].payload
	rich, _ := final["rich_message"].(map[string]any)
	html, _ := rich["html"].(string)
	if !strings.Contains(html, "<br/>#") {
		t.Fatalf("trace id missing from via line: %q", html)
	}
	match := traceRef.FindStringSubmatch(html)
	if len(match) != 2 {
		t.Fatalf("trace id missing from html: %q", html)
	}
	events, ok := store.Snapshot(match[1])
	if !ok {
		t.Fatalf("trace %q missing", match[1])
	}
	found := false
	for _, event := range events {
		if event.Stage == "delivery" && strings.Contains(event.Detail, "terminal outcome=accepted") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("delivery terminal event missing: %#v", events)
	}
}

// A failure must name the link it could not parse, so the user can retry it by
// other means, and the trace id so the parse can be inspected.
func TestFailureNamesLinkAndTrace(t *testing.T) {
	store := trace.NewStore(5, 10)
	id := store.Start()
	ctx := store.ToContext(context.Background(), id)
	text := failureText(ctx, deliveryTarget{kind: "status", id: "123", link: "https://x.com/u/status/123"}, "推文不存在或暂时不可见")
	if !strings.Contains(text, "<p>❌ 推文不存在或暂时不可见</p>") {
		t.Fatalf("reason missing: %q", text)
	}
	if !strings.Contains(text, `<footer>via: <a href="https://x.com/u/status/123">https://x.com/u/status/123</a>`) {
		t.Fatalf("link missing or not in footer: %q", text)
	}
	if !strings.Contains(text, "<br/>#"+id) {
		t.Fatalf("trace id missing after via: %q", text)
	}
	if strings.Contains(text, "解析失败") || strings.Contains(text, "<b>原因</b>") ||
		strings.Contains(text, "日志编号") || strings.Contains(text, "可复制") {
		t.Fatalf("failure kept a label: %q", text)
	}
	derived := failureText(context.Background(), deliveryTarget{kind: "article", id: "A1"}, "boom")
	if !strings.Contains(derived, "https://x.com/i/article/A1") {
		t.Fatalf("derived link missing: %q", derived)
	}
}

func TestLooksLikeTweetLink(t *testing.T) {
	for _, raw := range []string{"https://x.com/a/status/1", "https://twitter.com/a/status/1", "x.com/a"} {
		if !looksLikeTweetLink(raw) {
			t.Fatalf("%q not recognised", raw)
		}
	}
	if looksLikeTweetLink("hello world") {
		t.Fatal("plain text treated as link")
	}
}
