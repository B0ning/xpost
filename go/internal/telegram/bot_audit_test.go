package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/progress"
	"xpost/internal/trace"
)

// testStatus is a representative status paragraph of a progress frame.
var testStatus = progressStatus(progress.Snapshot{
	Stage: progress.StageTranslate, Done: 1, Total: 3,
	Note: progress.Note{Kind: progress.NoteTranslateRetry, Attempt: 2, Max: 2},
}, 75*time.Second)

func TestBotAuditClassifiesOnlyProgressTemplates(t *testing.T) {
	for _, style := range progressStyles {
		for _, pct := range []int{12, 35, 90, 100} {
			doc := progressHTML(style, float64(pct)/100, testStatus, "https://x.com/i/status/12345", "ABCD2345")
			got, ok := botProgress(doc)
			if !ok || got != pct {
				t.Fatalf("bar %q: got %d, %v", doc, got, ok)
			}
			if got, ok := botProgress(placeholderFigure + doc); !ok || got != pct {
				t.Fatalf("bar with image %q: got %d, %v", doc, got, ok)
			}
		}
	}
	bar := progressHTML(styleFor("1"), 0.35, testStatus, "", "")
	for _, doc := range []string{"<p>growth 90%</p>", "<p>12%</p>", "<details>" + bar + "</details>", bar + "<p>more</p>", "<p>[not a bar] 35%</p>"} {
		_, kind, _ := botClassification("editMessageText", map[string]any{"rich_message": map[string]any{"html": doc}})
		if kind != "final_rich" {
			t.Fatalf("post classified as %s: %s", kind, doc)
		}
	}
}

func TestBotAuditInlineProgressAndHints(t *testing.T) {
	const link, traceID = "https://x.com/alice/status/123456", "ABCD2345"
	const legacyVia = "via: https://x.com/alice/status/123456\n#ABCD2345"
	const plainFooter = "https://x.com/alice/status/123456\n#ABCD2345"
	placeholder := progressHTML(styleFor("123"), 0.12, testStatus, link, traceID)
	for _, tc := range []struct {
		content map[string]any
		kind    string
		percent int
	}{
		{map[string]any{"rich_message": map[string]any{"html": placeholder}}, "placeholder", 12},
		{map[string]any{"message_text": plainFooter}, "placeholder", 0},
		{map[string]any{"message_text": legacyVia}, "placeholder", 0},
		{map[string]any{"message_text": "评论超过 Telegram 的 256 字符上限，已截断。"}, "inline_hint", 0},
		{map[string]any{"message_text": "今日增长 12%\n" + legacyVia}, "inline_hint", 0},
	} {
		payload := map[string]any{"results": []any{map[string]any{"input_message_content": tc.content}}}
		action, kind, pct := botClassification("answerInlineQuery", payload)
		if action != "inline_answer" || kind != tc.kind || pct != tc.percent {
			t.Fatalf("%#v got %s/%s/%d", tc.content, action, kind, pct)
		}
	}
}

func TestBotAuditRequestSequence(t *testing.T) {
	var logs bytes.Buffer
	previous := logging.Default()
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	const chat, inline, query, callback = "-34567890123", "inline-secret-99", "query-secret-55", "callback-secret-77"
	const comment, post, token = "PRIVATE-COMMENT", "PRIVATE-POST", "987654321:private-token"
	const buttonLabel, buttonURL = "PRIVATE-KEYBOARD-LABEL", "https://x.test/private-keyboard-link"
	store := trace.NewStore(2, 32)
	id := store.Start()
	ctx := store.ToContext(context.Background(), id)
	attempt := 0
	client := &roundTripFake{messageID: 987653}
	client.handle = func(req *http.Request, method string, payload map[string]any) (*http.Response, error) {
		if method != "editMessageText" {
			return nil, nil
		}
		attempt++
		var status int
		var description string
		switch attempt {
		case 1:
			status, description = 429, "Too Many Requests: retry after 1 "+comment
		case 3:
			status, description = 400, "Bad Request: message is not modified "+post
		case 4:
			return nil, context.DeadlineExceeded
		default:
			return nil, nil
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"ok":false,"description":"` + description + `"}`)), Request: req}, nil
	}
	h := New(Config{Token: token, Client: &http.Client{Transport: client}, Traces: store}, nil)
	placeholder := progressHTML(styleFor("123"), 0.12, testStatus, "", id)
	if err := h.answerInline(ctx, query, []any{map[string]any{"input_message_content": map[string]any{"rich_message": map[string]any{"html": placeholder}}}}); err != nil {
		t.Fatal(err)
	}
	if err := h.request(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": callback}); err != nil {
		t.Fatal(err)
	}
	sent, err := h.sendRich(ctx, chat, "7654321", placeholder)
	if err != nil {
		t.Fatal(err)
	}
	msg := text(sent["message_id"])
	progress := progressHTML(styleFor("123"), .90, testStatus, "", id)
	if err := h.editChatRich(ctx, chat, msg, progress); err == nil {
		t.Fatal("expected 429")
	}
	if err := h.editChatRich(ctx, chat, msg, progress); err != nil {
		t.Fatal(err)
	}
	if err := h.request(ctx, "editMessageReplyMarkup", map[string]any{
		"inline_message_id": inline,
		"reply_markup": map[string]any{
			"inline_keyboard": [][]map[string]string{{{"text": buttonLabel, "url": buttonURL}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	doc := "<p>" + post + " 90%</p><blockquote>" + comment + "</blockquote>"
	if err := h.editInlineRich(ctx, inline, doc); !isNotModified(err) {
		t.Fatalf("expected unchanged message: %v", err)
	}
	if err := h.editInlineRich(ctx, inline, doc); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout: %v", err)
	}
	if err := h.editPhoto(ctx, deliveryTarget{inlineMessageID: inline}, "https://x.test/card"); err != nil {
		t.Fatal(err)
	}
	if err := h.editChatRich(ctx, chat, msg, failureText(ctx, deliveryTarget{id: "123"}, comment)); err != nil {
		t.Fatal(err)
	}
	raw, ok := store.Lookup(id)
	if !ok {
		t.Fatal("trace not found")
	}
	for _, secret := range []string{token, chat, msg, inline, query, callback, post, comment, buttonLabel, buttonURL, "7654321"} {
		if bytes.Contains(raw, []byte(secret)) || strings.Contains(logs.String(), secret) {
			t.Fatalf("sensitive field %q exposed", secret)
		}
	}
	var got struct {
		Events  []trace.Event
		Summary map[string]struct {
			Attempts, Success, Failed int
			Unchanged                 int `json:"not_modified"`
		}
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"send", "ack", "inline_answer"} {
		if c := got.Summary[action]; c.Attempts != 1 || c.Success != 1 || c.Failed != 0 {
			t.Fatalf("%s counters: %+v", action, c)
		}
	}
	if c := got.Summary["edit"]; c.Attempts != 7 || c.Success != 4 || c.Failed != 2 || c.Unchanged != 1 {
		t.Fatalf("edit counters: %+v", c)
	}
	var calls []trace.Event
	for _, event := range got.Events {
		if event.Bot != nil {
			calls = append(calls, event)
		}
	}
	want := []struct {
		method, action, kind, outcome string
		status, percent               int
	}{
		{"answerInlineQuery", "inline_answer", "placeholder", "ok", 200, 12},
		{"answerCallbackQuery", "ack", "ack", "ok", 200, 0},
		{"sendRichMessage", "send", "placeholder", "ok", 200, 12},
		{"editMessageText", "edit", "progress", "rate_limited", 429, 90},
		{"editMessageText", "edit", "progress", "ok", 200, 90},
		{"editMessageReplyMarkup", "edit", "reply_markup", "ok", 200, 0},
		{"editMessageText", "edit", "final_rich", "not_modified", 400, 0},
		{"editMessageText", "edit", "final_rich", "timeout", 0, 0},
		{"editMessageMedia", "edit", "card", "ok", 200, 0},
		{"editMessageText", "edit", "failure", "ok", 200, 0},
	}
	if len(calls) != 2*len(want) {
		t.Fatalf("got %d audit events: %s", len(calls), raw)
	}
	for i, expected := range want {
		start, end := calls[2*i], calls[2*i+1]
		b := end.Bot
		if start.Stage != "bot_start" || end.Stage != "bot_finish" || start.Seq >= end.Seq || start.Bot.Call != start.Seq || b.Call != start.Seq || b.Target == "" || b.Outcome != expected.outcome || b.Status != expected.status || b.DurationMS < 0 {
			t.Fatalf("call %d: start=%+v finish=%+v", i, start.Bot, b)
		}
		for _, event := range []*trace.BotEvent{start.Bot, b} {
			if event.Method != expected.method || event.Action != expected.action || event.Kind != expected.kind || event.Percent != expected.percent {
				t.Fatalf("call %d classification: got %+v, want %+v", i, event, expected)
			}
		}
	}
	if calls[5].Bot.Target != calls[6].Bot.Target || calls[6].Bot.Target != calls[8].Bot.Target || calls[10].Bot.Target != calls[12].Bot.Target || calls[10].Bot.Target != calls[16].Bot.Target || calls[10].Bot.Target == calls[8].Bot.Target {
		t.Fatal("send result, retry or inline edits not correlated")
	}
	var n int
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var row struct {
			Msg, Method, Action, Kind, Target, Outcome string
			Seq, Call                                  uint64
			Percent                                    int
			TraceID                                    string `json:"trace_id"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row.Msg != "telegram api start" && row.Msg != "telegram api finish" {
			continue
		}
		if n >= len(calls) {
			t.Fatal("duplicate process log")
		}
		e := calls[n]
		if row.TraceID != id || row.Seq != e.Seq || row.Call != e.Bot.Call || row.Method != e.Bot.Method || row.Kind != e.Bot.Kind || row.Action != e.Bot.Action || row.Target != e.Bot.Target || row.Outcome != e.Bot.Outcome || row.Percent != e.Bot.Percent {
			t.Fatalf("process log diverged from trace: %s", line)
		}
		n++
	}
	if n != len(calls) {
		t.Fatalf("log contains %d events for %d trace events", n, len(calls))
	}
}
