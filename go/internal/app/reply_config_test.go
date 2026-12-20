package app

import "testing"

func TestConfigFromEnvBotUsername(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_USERNAME", " Xpost_Bot ")
	if got := ConfigFromEnv().TelegramBotUsername; got != "Xpost_Bot" {
		t.Fatalf("TelegramBotUsername = %q, want trimmed env value", got)
	}
	t.Setenv("TELEGRAM_BOT_USERNAME", "   ")
	if got := ConfigFromEnv().TelegramBotUsername; got != "" {
		t.Fatalf("blank TELEGRAM_BOT_USERNAME = %q, want empty", got)
	}
}
