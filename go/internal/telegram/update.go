package telegram

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// UpdateKind is the set of update types this bot can route.
type UpdateKind string

const (
	UpdateUnknown            UpdateKind = "unknown"
	UpdateMessage            UpdateKind = "message"
	UpdateGuestMessage       UpdateKind = "guest_message"
	UpdateInlineQuery        UpdateKind = "inline_query"
	UpdateCallbackQuery      UpdateKind = "callback_query"
	UpdateChosenInlineResult UpdateKind = "chosen_inline_result"
)

// Update is a validated envelope. Payload retains Telegram's numeric precision
// and additional fields for the existing message and query handlers.
type Update struct {
	ID      int64
	Kind    UpdateKind
	Payload map[string]any
}

var (
	ErrInvalidUpdateJSON  = errors.New("invalid update JSON")
	ErrInvalidUpdate      = errors.New("invalid update envelope")
	ErrTrailingUpdateData = errors.New("trailing update data")
	// ErrUpdateIgnored and ErrUpdateReplay are worker outcomes for updates
	// that required no new work.
	ErrUpdateIgnored = errors.New("update ignored")
	ErrUpdateReplay  = errors.New("update replayed")
)

// DecodeUpdate accepts one JSON object with a positive integer update_id and
// at most one supported update type. Unknown fields are accepted so Telegram
// can add update types and payload fields independently of this bot.
func DecodeUpdate(r io.Reader) (Update, error) {
	decoder := json.NewDecoder(r)
	decoder.UseNumber()
	first, err := decoder.Token()
	if err != nil {
		return Update{}, ErrInvalidUpdateJSON
	}
	if first != json.Delim('{') {
		return Update{}, ErrInvalidUpdate
	}
	update := Update{Kind: UpdateUnknown}
	seen := make(map[string]bool)
	valid := true
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return Update{}, ErrInvalidUpdateJSON
		}
		field := key.(string) // Token inside an object returns a key or an error.
		if seen[field] {
			valid = false
		}
		seen[field] = true
		switch field {
		case "update_id":
			var value any
			if err := decoder.Decode(&value); err != nil {
				return Update{}, ErrInvalidUpdateJSON
			}
			update.ID = updateInteger(value)
		case string(UpdateMessage), string(UpdateGuestMessage), string(UpdateInlineQuery),
			string(UpdateCallbackQuery), string(UpdateChosenInlineResult):
			if update.Kind != UpdateUnknown {
				valid = false
			}
			var value any
			if err := decoder.Decode(&value); err != nil {
				return Update{}, ErrInvalidUpdateJSON
			}
			update.Kind = UpdateKind(field)
			update.Payload, _ = value.(map[string]any)
		default:
			var unused json.RawMessage
			if err := decoder.Decode(&unused); err != nil {
				return Update{}, ErrInvalidUpdateJSON
			}
		}
	}
	if _, err := decoder.Token(); err != nil {
		return Update{}, ErrInvalidUpdateJSON
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Update{}, ErrTrailingUpdateData
	}
	if !valid || update.ID <= 0 || !validUpdatePayload(update) {
		return Update{}, ErrInvalidUpdate
	}
	return update, nil
}

func validUpdatePayload(update Update) bool {
	p := update.Payload
	switch update.Kind {
	case UpdateMessage, UpdateGuestMessage:
		chat, _ := p["chat"].(map[string]any)
		return updateInteger(p["message_id"]) > 0 && updateInteger(chat["id"]) != 0 &&
			(update.Kind != UpdateGuestMessage || updateIdentifier(p["guest_query_id"]))
	case UpdateInlineQuery:
		_, query := p["query"].(string)
		return updateIdentifier(p["id"]) && query
	case UpdateCallbackQuery:
		return updateIdentifier(p["id"]) && optionalUpdateString(p, "data") && optionalUpdateString(p, "inline_message_id")
	case UpdateChosenInlineResult:
		_, query := p["query"].(string)
		return updateIdentifier(p["result_id"]) && query && optionalUpdateString(p, "inline_message_id")
	default:
		return update.Kind == UpdateUnknown
	}
}

func updateInteger(value any) int64 {
	number, _ := value.(json.Number)
	id, err := number.Int64()
	if err != nil {
		return 0
	}
	return id
}

func updateIdentifier(value any) bool {
	id, _ := value.(string)
	return strings.TrimSpace(id) != ""
}

func optionalUpdateString(payload map[string]any, key string) bool {
	value, present := payload[key]
	_, valid := value.(string)
	return !present || valid
}
