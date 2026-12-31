package telegram

import (
	"context"
	"strings"
	"time"
	"unicode"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

const botIdentityTimeout = 5 * time.Second

func normalizeBotUsername(raw string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
}

func (h *Handler) fetchBotIdentityLocked(ctx context.Context) {
	if h.botFetched || h.cfg.Client == nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(trace.WithoutRecorder(ctx), botIdentityTimeout)
	defer cancel()
	result, err := h.requestResult(reqCtx, "getMe", map[string]any{})
	if err != nil {
		logging.Warn(ctx, "getMe failed", "error_class", richErrorClass(err))
		return
	}
	username := normalizeBotUsername(text(result["username"]))
	id := botID(result["id"])
	if username == "" && id == "" {
		return
	}
	h.botUsername = username
	h.botID = id
	h.botFetched = true
}

func (h *Handler) botUsernameForMention(ctx context.Context) string {
	if override := normalizeBotUsername(h.cfg.BotUsername); override != "" {
		return override
	}
	h.botMu.Lock()
	defer h.botMu.Unlock()
	if !h.botFetched {
		h.fetchBotIdentityLocked(ctx)
	}
	return h.botUsername
}

func (h *Handler) botIDForMention(ctx context.Context) string {
	h.botMu.Lock()
	defer h.botMu.Unlock()
	if !h.botFetched {
		h.fetchBotIdentityLocked(ctx)
	}
	return h.botID
}

func isUsernameRune(ch rune) bool {
	return ch == '_' || unicode.IsLetter(ch) || unicode.IsDigit(ch)
}

func rawAtTokens(raw string) []string {
	runes := []rune(raw)
	var tokens []string
	for index := 0; index < len(runes); index++ {
		if runes[index] != '@' {
			continue
		}
		if index > 0 {
			prev := runes[index-1]
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) || strings.ContainsRune("_@./-&=?#%+", prev) {
				continue
			}
		}
		end := index + 1
		for end < len(runes) && isUsernameRune(runes[end]) {
			end++
		}
		if end == index+1 {
			continue
		}
		if end < len(runes) && runes[end] == '.' && end+1 < len(runes) && isUsernameRune(runes[end+1]) {
			continue
		}
		tokens = append(tokens, string(runes[index:end]))
		index = end - 1
	}
	return tokens
}

func commandSuffix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "/") {
		return ""
	}
	field := trimmed
	if end := strings.IndexAny(trimmed, " \t\r\n"); end >= 0 {
		field = trimmed[:end]
	}
	at := strings.IndexByte(field, '@')
	if at < 0 {
		return ""
	}
	name := field[1:at]
	if name == "" {
		return ""
	}
	for _, ch := range name {
		if !(ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9') {
			return ""
		}
	}
	return normalizeBotUsername(field[at+1:])
}

func commandTargetsBot(command, username string) bool {
	if username == "" {
		return false
	}
	suffix := commandSuffix(command)
	return suffix != "" && suffix == username
}

func hasMentionCandidate(message map[string]any) bool {
	for _, source := range []struct {
		textKey     string
		entitiesKey string
	}{
		{"text", "entities"},
		{"caption", "caption_entities"},
	} {
		raw := text(message[source.textKey])
		if raw != "" && (len(rawAtTokens(raw)) > 0 || commandSuffix(raw) != "") {
			return true
		}
		for _, entity := range entityMaps(message[source.entitiesKey]) {
			switch strings.ToLower(text(entity["type"])) {
			case "mention", "text_mention", "bot_command":
				return true
			}
		}
	}
	return false
}

// messageMentionsBot recognizes explicit @botusername through Telegram
// entities (mention/text_mention/bot_command) and a narrow raw-text fallback
// for fixtures/clients that omit entities. Offsets are UTF-16 code units.
func (h *Handler) messageMentionsBot(ctx context.Context, message map[string]any) bool {
	if !hasMentionCandidate(message) {
		return false
	}
	username := h.botUsernameForMention(ctx)
	botIDValue := ""
	for _, source := range []struct {
		textKey     string
		entitiesKey string
	}{
		{"text", "entities"},
		{"caption", "caption_entities"},
	} {
		raw := text(message[source.textKey])
		for _, entity := range entityMaps(message[source.entitiesKey]) {
			switch strings.ToLower(text(entity["type"])) {
			case "mention":
				slice, ok := utf16EntityText(raw, entity)
				if ok && username != "" && strings.EqualFold(strings.TrimSpace(slice), "@"+username) {
					return true
				}
			case "text_mention":
				user, _ := entity["user"].(map[string]any)
				if user != nil {
					if username != "" && normalizeBotUsername(text(user["username"])) == username {
						return true
					}
					if id := botID(user["id"]); id != "" {
						if botIDValue == "" {
							botIDValue = h.botIDForMention(ctx)
						}
						if botIDValue != "" && id == botIDValue {
							return true
						}
					}
				}
				if slice, ok := utf16EntityText(raw, entity); ok &&
					username != "" && strings.EqualFold(strings.TrimSpace(slice), "@"+username) {
					return true
				}
			case "bot_command":
				if slice, ok := utf16EntityText(raw, entity); ok && commandTargetsBot(slice, username) {
					return true
				}
			}
		}
		if raw == "" || username == "" {
			continue
		}
		for _, token := range rawAtTokens(raw) {
			if strings.EqualFold(token, "@"+username) {
				return true
			}
		}
		if suffix := commandSuffix(raw); suffix != "" && suffix == username {
			return true
		}
	}
	return false
}
