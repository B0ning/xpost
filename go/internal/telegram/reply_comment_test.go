package telegram

import (
	"context"
	"strings"
	"testing"
	"time"

	"xpost/internal/trace"
)

func TestLongCommentViaReply(t *testing.T) {
	handler, fake := newTestHandler(t)
	// 1. Deliver a post in a direct chat.
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": "10", "text": "123456",
			"chat": map[string]any{"id": "42"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if fake.last("sendRichMessage") == nil {
		t.Fatal("no placeholder sent")
	}
	// The fake returns message_id 77 for every rich send.
	placeholderID := "77"
	// 2. User replies to the delivered message with a long comment.
	long := strings.Repeat("这是一段很长的评论内容，用来验证回复路径不会截断。", 60)
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": "11", "text": long,
			"chat":             map[string]any{"id": "42"},
			"reply_to_message": map[string]any{"message_id": placeholderID},
		},
	}); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("reply did not re-render the message")
	}
	final := edits[len(edits)-1].payload
	rich, _ := final["rich_message"].(map[string]any)
	html, _ := rich["html"].(string)
	want := long
	if !strings.Contains(html, want) {
		t.Fatalf("long comment truncated: html runes=%d want runes=%d", len([]rune(html)), len([]rune(want)))
	}
	if fake.last("deleteMessage") == nil {
		t.Fatal("reply should be deleted after being folded in")
	}
}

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
	for _, input := range []string{"/start", "/help", "/START", "/help extra"} {
		if !isHelpCommand(input) {
			t.Fatalf("%q must be a help command", input)
		}
	}
	if isHelpCommand("/startle") || isHelpCommand("help") {
		t.Fatal("non-command text must not trigger help")
	}
	text := helpText()
	for _, want := range []string{"-f", "-s", "-t", "-p", "-r", "仅显示译文", "图片卡片", "256"} {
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
	if strings.Contains(body, "-T") || !strings.Contains(body, "-t") ||
		!strings.Contains(body, "-f") || !strings.Contains(body, "-p") || !strings.Contains(body, "-r") {
		t.Fatalf("help not updated: %#v", sent)
	}
}

// A reply to an article message re-renders the article inline with the comment,
// never falling back to the export card.
func TestReplyToArticleKeepsArticle(t *testing.T) {
	handler, fake, _ := newArticleHandler(t,
		`<a href="https://x.com/alice/status/2129747980282737127">the post</a>`)
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": "10", "text": "https://x.com/i/article/" + testArticleID,
			"chat": map[string]any{"id": "42"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := handler.Handle(context.Background(), map[string]any{
		"message": map[string]any{
			"message_id": "11", "text": "这是一条很长的评论",
			"chat":             map[string]any{"id": "42"},
			"reply_to_message": map[string]any{"message_id": "77"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	edits := fake.find("editMessageText")
	if len(edits) == 0 {
		t.Fatal("message not edited")
	}
	final := edits[len(edits)-1].payload
	rich, _ := final["rich_message"].(map[string]any)
	html, _ := rich["html"].(string)
	if !strings.Contains(html, "年末总结") || !strings.Contains(html, "这是一条很长的评论") {
		t.Fatalf("article or comment missing: %q", html)
	}
	if strings.Contains(html, "/api/card/") {
		t.Fatalf("reply fell back to the card: %q", html)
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
