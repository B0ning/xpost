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

const maxUpdateJSONDepth = 128

// DecodeUpdate accepts one JSON object with a positive integer update_id and
// at most one supported update type. Unknown fields are accepted so Telegram
// can add update types and payload fields independently of this bot.
func DecodeUpdate(r io.Reader) (Update, error) {
	decoder := json.NewDecoder(r)
	decoder.UseNumber()
	rootValue, err := decodeUniqueJSON(decoder, 0)
	if err != nil {
		return Update{}, ErrInvalidUpdateJSON
	}
	root, ok := rootValue.(map[string]any)
	if !ok {
		return Update{}, ErrInvalidUpdate
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err == nil || token != nil {
			return Update{}, ErrTrailingUpdateData
		}
		return Update{}, ErrInvalidUpdateJSON
	}

	update := Update{Kind: UpdateUnknown}
	valid := true
	for field, value := range root {
		switch field {
		case "update_id":
			update.ID = updateInteger(value)
		case string(UpdateMessage), string(UpdateGuestMessage), string(UpdateInlineQuery),
			string(UpdateCallbackQuery), string(UpdateChosenInlineResult):
			if update.Kind != UpdateUnknown {
				valid = false
			}
			update.Kind = UpdateKind(field)
			update.Payload, _ = value.(map[string]any)
		}
	}
	if !valid || update.ID <= 0 || !validUpdatePayload(update) {
		return Update{}, ErrInvalidUpdate
	}
	return update, nil
}

// decodeUniqueJSON mirrors json.Decoder's value grammar while rejecting a
// repeated key at every object depth. Telegram payloads are later adapted to
// maps, so checking only the envelope would otherwise let nested keys collapse.
func decodeUniqueJSON(decoder *json.Decoder, depth int) (any, error) {
	if depth > maxUpdateJSONDepth {
		return nil, ErrInvalidUpdateJSON
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, ErrInvalidUpdateJSON
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return token, nil
	}
	switch delim {
	case '{':
		if depth == maxUpdateJSONDepth {
			return nil, ErrInvalidUpdateJSON
		}
		object := make(map[string]any)
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			key, ok := keyToken.(string)
			if err != nil || !ok {
				return nil, ErrInvalidUpdateJSON
			}
			if _, exists := seen[key]; exists {
				return nil, ErrInvalidUpdateJSON
			}
			seen[key] = struct{}{}
			value, err := decodeUniqueJSON(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return nil, ErrInvalidUpdateJSON
		}
		return object, nil
	case '[':
		if depth == maxUpdateJSONDepth {
			return nil, ErrInvalidUpdateJSON
		}
		array := make([]any, 0)
		for decoder.More() {
			value, err := decodeUniqueJSON(decoder, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return nil, ErrInvalidUpdateJSON
		}
		return array, nil
	default:
		return nil, ErrInvalidUpdateJSON
	}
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
