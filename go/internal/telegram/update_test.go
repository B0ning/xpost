package telegram

import (
	"strings"
	"testing"
)

func TestDecodeUpdateValidatesUniqueBoundedEnvelope(t *testing.T) {
	valid := `{"update_id":9007199254740993,"message":{"message_id":1,"chat":{"id":42,"future":{"name":"kept"}},"future_payload":[1,2]}}`
	update, err := DecodeUpdate(strings.NewReader(valid))
	if err != nil {
		t.Fatalf("DecodeUpdate valid future fields: %v", err)
	}
	if update.ID != 9007199254740993 || update.Kind != UpdateMessage {
		t.Fatalf("decoded update = %#v", update)
	}
	chat, _ := update.Payload["chat"].(map[string]any)
	future, _ := chat["future"].(map[string]any)
	if future["name"] != "kept" || update.Payload["future_payload"] == nil {
		t.Fatalf("future fields were discarded: %#v", update.Payload)
	}

	tooDeep := `{"update_id":1,"message":{"message_id":1,"chat":{"id":42},"future":` + strings.Repeat("[", maxUpdateJSONDepth-1) + "0" + strings.Repeat("]", maxUpdateJSONDepth-1) + `}}`
	cases := []struct {
		name string
		body string
		want error
	}{
		{"missing update id", `{"message":{"message_id":1,"chat":{"id":42}}}`, ErrInvalidUpdate},
		{"duplicate update id", `{"update_id":1,"update_id":2,"message":{"message_id":1,"chat":{"id":42}}}`, ErrInvalidUpdateJSON},
		{"nested duplicate key", `{"update_id":1,"message":{"message_id":1,"message_id":2,"chat":{"id":42}}}`, ErrInvalidUpdateJSON},
		{"duplicate future payload key", `{"update_id":1,"message":{"message_id":1,"chat":{"id":42,"future":1,"future":2}}}`, ErrInvalidUpdateJSON},
		{"depth 129 rejected", tooDeep, ErrInvalidUpdateJSON},
		{"trailing object", `{"update_id":1,"edited_message":{}} {}`, ErrTrailingUpdateData},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeUpdate(strings.NewReader(test.body))
			if err != test.want {
				t.Fatalf("DecodeUpdate error = %v, want %v", err, test.want)
			}
		})
	}
	atLimit := `{"update_id":2,"message":{"message_id":1,"chat":{"id":42},"future":` + strings.Repeat("[", maxUpdateJSONDepth-2) + "0" + strings.Repeat("]", maxUpdateJSONDepth-2) + `}}`
	if _, err := DecodeUpdate(strings.NewReader(atLimit)); err != nil {
		t.Fatalf("depth 128 boundary rejected: %v", err)
	}
	unknown, err := DecodeUpdate(strings.NewReader(`{"update_id":3,"future_update":{"nested":true}}`))
	if err != nil || unknown.Kind != UpdateUnknown || unknown.ID != 3 {
		t.Fatalf("unknown future update = %#v, err=%v", unknown, err)
	}
}
