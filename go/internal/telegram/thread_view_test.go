package telegram

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"xpost/internal/service"
	"xpost/internal/upstream"
)

func TestDirectMessageThreadFlagsDoNotFetchHiddenContext(t *testing.T) {
	for _, tc := range []struct {
		flags         string
		parent, quote bool
	}{{"-f", false, true}, {"-s", true, false}, {"-f -s", false, false}} {
		t.Run(tc.flags, func(t *testing.T) {
			var mu sync.Mutex
			hits := map[string]int{}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.URL.Path, "/2/status/")
				mu.Lock()
				hits[id]++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if id == "123456" {
					_, _ = io.WriteString(w, `{"status":{"id":"123456","text":"主文","replying_to":{"status":"123457"},"quote":{"id":"123458","text":"内嵌"}}}`)
					return
				}
				text := map[string]string{"123457": "上游父文", "123458": "上游引文"}[id]
				_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"text":%q}}`, id, text)
			}))
			defer up.Close()
			fake := &telegramFake{}
			bot := httptest.NewServer(http.HandlerFunc(fake.handler))
			defer bot.Close()
			svc := service.New(service.Config{Upstream: upstream.New(upstream.Config{FXBase: up.URL, HTTPClient: up.Client()})})
			h := New(Config{Token: "fixture-token", APIBase: bot.URL, PublicBase: "https://example.invalid", Client: bot.Client()}, svc)
			deliver := func(message, flags string) string {
				t.Helper()
				if err := h.Handle(t.Context(), map[string]any{"message": map[string]any{
					"message_id": json.Number(message), "chat": map[string]any{"id": json.Number(message)},
					"from": map[string]any{"is_bot": false}, "text": "https://x.com/i/status/123456 " + flags,
				}}); err != nil {
					t.Fatal(err)
				}
				return richHTML(fake.last("editMessageText"))
			}
			view := deliver("1", tc.flags)
			if !strings.Contains(view, "主文") || strings.Contains(view, "上游父文") != tc.parent || strings.Contains(view, "上游引文") != tc.quote {
				t.Fatalf("flag projection = %s", view)
			}
			mu.Lock()
			parent, quote := hits["123457"], hits["123458"]
			mu.Unlock()
			if (parent != 0) != tc.parent || (quote != 0) != tc.quote {
				t.Fatalf("hidden upstream work: parent=%d quote=%d", parent, quote)
			}
			view = deliver("2", "")
			if !strings.Contains(view, "上游父文") || !strings.Contains(view, "上游引文") {
				t.Fatalf("full delivery after reduced view = %s", view)
			}
			mu.Lock()
			defer mu.Unlock()
			if hits["123456"] != 1 || hits["123457"] != 1 || hits["123458"] != 1 {
				t.Fatalf("delivery did not share Base: %+v", hits)
			}
		})
	}
}
