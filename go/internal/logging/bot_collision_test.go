package logging_test

import (
	"strings"
	"testing"

	"xpost/internal/logging"
)

func TestBotFieldsSurviveMessageSecretCollision(t *testing.T) {
	logs := capture(t, "json")
	logging.AddSecret("telegram api start")
	logging.Warn(t.Context(), "telegram api start", "call", uint64(7), "outcome", "ok")
	record := decode(t, logs.String())
	if record["event"] != "telegram_api" || record["stage"] != "bot_start" || record["call_id"] != float64(7) {
		t.Fatalf("bot fields lost after redaction: %#v", record)
	}
	if strings.Contains(logs.String(), "telegram api start") {
		t.Fatalf("message secret leaked: %s", logs.String())
	}
}
