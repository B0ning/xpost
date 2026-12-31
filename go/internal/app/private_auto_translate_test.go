package app

import "testing"

func TestPrivateAutoTranslateConfigFromEnv(t *testing.T) {
	for _, value := range []string{"", "1", "true", "yes"} {
		t.Setenv("TELEGRAM_PRIVATE_AUTO_TRANSLATE", value)
		if ConfigFromEnv().TelegramPrivateAutoTranslateDisabled {
			t.Fatalf("value %q unexpectedly disabled private auto translation", value)
		}
	}
	for _, value := range []string{"0", "false", "off", "no"} {
		t.Setenv("TELEGRAM_PRIVATE_AUTO_TRANSLATE", value)
		if !ConfigFromEnv().TelegramPrivateAutoTranslateDisabled {
			t.Fatalf("value %q did not disable private auto translation", value)
		}
	}
	t.Setenv("TELEGRAM_PRIVATE_AUTO_TRANSLATE", "")
}
