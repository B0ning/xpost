package telegram

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

// Use a per-process key so a public fingerprint cannot be matched against
// guessed numeric chat IDs. The store has the same process lifetime.
var botFingerprintKey = func() [32]byte {
	var key [32]byte
	rand.Read(key[:])
	return key
}()

func botFingerprint(scope, id, message string) string {
	mac := hmac.New(sha256.New, botFingerprintKey[:])
	mac.Write([]byte(scope + "\x00" + id + "\x00" + message))
	return scope + "/" + hex.EncodeToString(mac.Sum(nil)[:12])
}

func botID(value any) string {
	switch v := value.(type) {
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return text(value)
	}
}

func botTarget(payload map[string]any) string {
	if id := botID(payload["inline_message_id"]); id != "" {
		return botFingerprint("inline", id, "")
	}
	if chat := botID(payload["chat_id"]); chat != "" {
		if msg := botID(payload["message_id"]); msg != "" {
			return botFingerprint("message", chat, msg)
		}
		return botFingerprint("chat", chat, "")
	}
	if id := botID(payload["inline_query_id"]); id != "" {
		return botFingerprint("query", id, "")
	}
	if id := botID(payload["callback_query_id"]); id != "" {
		return botFingerprint("callback", id, "")
	}
	if id := botID(payload["guest_query_id"]); id != "" {
		return botFingerprint("guest", id, "")
	}
	return ""
}

type botCall struct {
	ctx     context.Context
	started time.Time
	event   trace.BotEvent
	chat    string
}

func startBotCall(ctx context.Context, method string, payload map[string]any) botCall {
	event := trace.BotEvent{Method: method, Target: botTarget(payload)}
	event.Action, event.Kind, event.Percent = botClassification(method, payload)
	event.Call = trace.RecordBot(ctx, event)
	logging.Info(ctx, "telegram api start", "seq", event.Call, "call", event.Call, "method", method,
		"action", event.Action, "kind", event.Kind, "percent", event.Percent, "target", event.Target)
	return botCall{ctx: ctx, started: time.Now(), event: event, chat: botID(payload["chat_id"])}
}

func (call botCall) finish(status int, result map[string]any, err error) {
	event := call.event
	event.DurationMS = time.Since(call.started).Milliseconds()
	event.Status = status
	event.Outcome = botOutcome(status, result, err)
	// Telegram assigns the sent message ID only after accepting the send.
	if event.Action == "send" && event.Outcome == "ok" && call.chat != "" {
		if id := botID(result["message_id"]); id != "" {
			event.Target = botFingerprint("message", call.chat, id)
		}
	}
	if event.Outcome == "ok" {
		if id := botID(result["inline_message_id"]); id != "" {
			event.Target = botFingerprint("inline", id, "")
		}
	}
	seq := trace.RecordBot(call.ctx, event)
	log := logging.Info
	if event.Outcome != "ok" && event.Outcome != "not_modified" {
		log = logging.Warn
	}
	log(call.ctx, "telegram api finish", "seq", seq, "call", event.Call, "method", event.Method,
		"action", event.Action, "kind", event.Kind, "percent", event.Percent, "target", event.Target,
		"status", status, "duration_ms", event.DurationMS, "outcome", event.Outcome)
}

// result is Telegram's decoded result object. The request layer returns an
// error for an unsuccessful envelope, including on HTTP 200.
func botOutcome(status int, _ map[string]any, err error) string {
	var api *apiError
	switch {
	case status == http.StatusTooManyRequests || (errors.As(err, &api) && api.status == http.StatusTooManyRequests):
		return "rate_limited"
	case isNotModified(err):
		return "not_modified"
	case timedOut(err):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case api != nil:
		return "api_error"
	case status == 0:
		return "transport_error"
	case status < 200 || status >= 300:
		return "http_error"
	case err != nil:
		return "invalid_response"
	default:
		return "ok"
	}
}

func botClassification(method string, payload map[string]any) (action, kind string, percent int) {
	switch method {
	case "answerCallbackQuery":
		return "ack", "ack", 0
	case "answerInlineQuery":
		action = "inline_answer"
		results, _ := payload["results"].([]any)
		if len(results) == 0 {
			return action, "inline_empty", 0
		}
		result, _ := results[0].(map[string]any)
		payload, _ = result["input_message_content"].(map[string]any)
	case "answerGuestQuery":
		action = "inline_answer"
		result, _ := payload["result"].(map[string]any)
		if result == nil {
			return action, "guest_error", 0
		}
		payload, _ = result["input_message_content"].(map[string]any)
		if payload == nil {
			return action, "guest_error", 0
		}
	case "editMessageMedia":
		return "edit", "card", 0
	case "editMessageReplyMarkup":
		return "edit", "reply_markup", 0
	case "sendPhoto":
		return "send", "card", 0
	case "editMessageText", "editMessageCaption":
		action = "edit"
	case "sendMessage", "sendRichMessage":
		action = "send"
	default:
		return "other", "other", 0
	}
	rich, _ := payload["rich_message"].(map[string]any)
	doc := text(rich["html"])
	if doc == "" {
		plain := text(payload["text"])
		if action == "inline_answer" {
			plain = text(payload["message_text"])
		}
		if method == "answerGuestQuery" {
			switch plain {
			case guestPlaceholderText:
				return action, "placeholder", 0
			case unsupportedReplyText:
				return action, "failure", 0
			}
		}
		if value, ok := botTextPlaceholder(plain); ok {
			return action, "placeholder", value
		}
		if action == "inline_answer" {
			return action, "inline_hint", 0
		}
		return action, "text", 0
	}
	if strings.HasPrefix(doc, "<p>❌ ") {
		return action, "failure", 0
	}
	if strings.HasPrefix(doc, "<p>正在解析…</p>") {
		return action, "placeholder", 0
	}
	if value, ok := botProgress(doc); ok {
		if value == 12 {
			return action, "placeholder", value
		}
		return action, "progress", value
	}
	return action, "final_rich", 0
}

// Text candidates can omit both the keyboard and the bar. Match the via and
// trace lines instead of treating every inline hint as a placeholder.
func botTextPlaceholder(message string) (int, bool) {
	line, rest, _ := strings.Cut(strings.TrimSpace(message), "\n")
	percent, bar := botBar(line)
	if bar {
		line, rest, _ = strings.Cut(strings.TrimSpace(rest), "\n")
	}
	if linkToken.MatchString(line) {
		line = strings.TrimSpace(rest)
	} else if !bar || rest != "" {
		return 0, false
	}
	id, ok := strings.CutPrefix(line, "#")
	return percent, ok && validTraceID(id)
}

// A percentage in post text or a quoted bar inside a final message is content.
func botProgress(doc string) (int, bool) {
	body, ok := strings.CutPrefix(strings.TrimPrefix(doc, placeholderFigure), "<p>")
	if !ok || !strings.HasPrefix(body, "[") {
		return 0, false
	}
	line, rest, ok := strings.Cut(body, "</p>")
	rest = rest[len(progressStatusPattern.FindString(rest)):]
	if !ok || (rest != "" && (!strings.HasPrefix(rest, "<footer>") || !strings.HasSuffix(rest, "</footer>") || strings.Contains(rest, "</p>"))) {
		return 0, false
	}
	return botBar(line)
}

func botBar(line string) (int, bool) {
	bar, ok := strings.CutPrefix(line, "[")
	if !ok || len(bar) < progressWidth+4 || bar[progressWidth:progressWidth+2] != "] " {
		return 0, false
	}
	number, ok := strings.CutSuffix(bar[progressWidth+2:], "%")
	if !ok || len(number) > 3 {
		return 0, false
	}
	percent, err := strconv.Atoi(number)
	if err != nil || percent < 0 || percent > 100 {
		return 0, false
	}
	filled := (progressWidth*percent + 50) / 100
	for _, style := range progressStyles {
		if strings.Trim(bar[:filled], style.fill) == "" && strings.Trim(bar[filled:progressWidth], style.empty) == "" {
			return percent, true
		}
	}
	return 0, false
}
