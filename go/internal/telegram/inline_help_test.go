package telegram

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
)

func emptyInlineResults(t *testing.T, handler *Handler, fake *telegramFake, query string) []any {
	t.Helper()
	if err := handler.Handle(context.Background(), map[string]any{"inline_query": map[string]any{
		"id": "q-help", "query": query, "from": map[string]any{"id": "42"},
	}}); err != nil {
		t.Fatal(err)
	}
	results, _ := fake.last("answerInlineQuery")["results"].([]any)
	return results
}

func TestEmptyInlineQueryOffersHelp(t *testing.T) {
	handler, fake := newFYHandler(t, nil, 20)
	handler.cfg.BotUsername = "@Xpost_Bot"
	for _, query := range []string{"", "   "} {
		results := emptyInlineResults(t, handler, fake, query)
		if len(results) != 2 || objectOf(results[0])["id"] != "xpost-t-usage" {
			t.Fatalf("%q results = %#v, want the usage hint then help", query, results)
		}
		help := objectOf(results[1])
		content := objectOf(help["input_message_content"])
		body := text(content["message_text"])
		if help["id"] != "xpost-help" || help["type"] != "article" || help["title"] != "XPost · 使用说明" {
			t.Fatalf("help result = %#v", help)
		}
		if _, keyboard := help["reply_markup"]; keyboard {
			t.Fatal("static help must not carry a keyboard")
		}
		if disabled, _ := objectOf(content["link_preview_options"])["is_disabled"].(bool); !disabled {
			t.Fatal("help must not show a link preview")
		}
		for _, want := range []string{"-f", "-s", "-t", "-n", "-p", "-r", "inline 输入 @xpost_bot <文本>", "/fy@xpost_bot", "直接 @xpost_bot 发链接"} {
			if !strings.Contains(body, want) {
				t.Errorf("help lacks %q: %s", want, body)
			}
		}
		// The user appears as the sender, so "@我" would name the wrong account.
		if strings.Contains(body, "@我") || strings.Contains(body, "@bot") {
			t.Errorf("help does not name the bot: %s", body)
		}
		if units := len(utf16.Encode([]rune(body))); units > 4096 {
			t.Errorf("help is %d UTF-16 units, over Telegram's message limit", units)
		}
	}
	// `fy` without text asks to translate; X links and text keep their own results.
	for _, query := range []string{"fy", "fy  ", "https://x.com/alice/status/123456"} {
		for _, result := range emptyInlineResults(t, handler, fake, query) {
			if objectOf(result)["id"] == "xpost-help" {
				t.Errorf("%q offers help", query)
			}
		}
	}
}

func TestInlineHelpWithoutKnownUsername(t *testing.T) {
	if body := inlineHelpText(""); strings.Contains(body, "@我") || !strings.Contains(body, "inline 输入 @bot <文本>") {
		t.Fatalf("help = %s", body)
	}
}

// Choosing help needs no follow-up work and must not touch the sent message.
func TestChosenInlineHelpIsIgnored(t *testing.T) {
	handler, fake := newFYHandler(t, nil, 20)
	err := handler.Handle(context.Background(), map[string]any{"chosen_inline_result": map[string]any{
		"result_id": "xpost-help", "query": "", "from": map[string]any{"id": "42"},
	}})
	if (err != nil && !errors.Is(err, ErrUpdateIgnored)) || len(fake.calls) != 0 {
		t.Fatalf("err = %v, calls = %#v", err, fake.calls)
	}
}

// Telegram delivers inline messages back to the bot that produced them.
func TestBotIgnoresItsOwnInlineMessages(t *testing.T) {
	translator, provider := newTextTranslateProvider(t, 0)
	handler, fake := newFYHandler(t, translator, 20)
	handler.cfg.Token = "777:secret"
	handler.cfg.BotUsername = "xpost_bot"
	message := func(id, chatType, body, via string) map[string]any {
		return map[string]any{"message": map[string]any{
			"message_id": id, "chat": map[string]any{"id": "42", "type": chatType},
			"from": map[string]any{"id": "5"}, "text": body, "via_bot": map[string]any{"id": via, "is_bot": true},
		}}
	}
	reply := message("3", "supergroup", "使用 @xpost_bot", "777")
	trigger := reply["message"].(map[string]any)
	trigger["entities"] = []any{map[string]any{"type": "mention", "offset": "3", "length": "10"}}
	trigger["reply_to_message"] = map[string]any{"message_id": "9", "text": "hi"}
	for name, update := range map[string]map[string]any{
		"private help":  message("1", "private", inlineHelpText("xpost_bot"), "777"),
		"private usage": message("2", "private", textTranslateUsage, "777"),
		"group reply":   reply,
	} {
		if err := handler.Handle(context.Background(), update); err != nil && !errors.Is(err, ErrUpdateIgnored) {
			t.Errorf("%s: %v", name, err)
		}
		if len(fake.calls) != 0 || provider.calls.Load() != 0 {
			t.Fatalf("%s: bot reacted to its own message: %#v", name, fake.calls)
		}
	}
	// Text from other inline bots is still user input.
	_ = handler.Handle(context.Background(), message("4", "private", "Hello from another bot", "888"))
	if provider.calls.Load() == 0 {
		t.Fatal("message via another bot was ignored")
	}
}
