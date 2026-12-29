package telegram

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/service"
	"xpost/internal/upstream"
)

func TestSharedPresentation(t *testing.T) {
	data, err := os.ReadFile("../../../test/fixtures/presentation.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Post         model.Tweet
		ReadingOrder [2]string
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	post := fixture.Post
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{
			"id": post.ID, "url": post.URL, "text": post.Text, "lang": post.Lang, "created_at": post.CreatedAt,
			"author": map[string]string{"name": post.Author.Name, "screen_name": post.Author.ScreenName},
			"media":  map[string]any{"all": post.Media},
		}})
	}))
	t.Cleanup(upstreamServer.Close)
	translator, provider := newTextTranslateProvider(t, 0)
	provider.reply = func(string) (int, string) { return http.StatusOK, post.Translation }
	svc := service.New(service.Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		Translator: translator,
	})
	fake := &roundTripFake{}
	handler := New(Config{
		Token: "fixture", APIBase: "https://telegram.test", PublicBase: "https://xpost.test",
		Client: &http.Client{Transport: fake, Timeout: time.Second},
	}, svc)
	if err := handler.Handle(context.Background(), map[string]any{
		"chosen_inline_result": map[string]any{
			"result_id": "xpost-s" + post.ID, "inline_message_id": "im-presentation", "query": post.URL,
		},
	}); err != nil {
		t.Fatal(err)
	}
	message := richHTML(fake.last("editMessageText"))
	header, fold, ok := strings.Cut(message, "<details>")
	if !ok || !strings.Contains(header, `<a href="`+html.EscapeString(post.URL)+`">`) || !strings.Contains(fold, "</details>") {
		t.Fatalf("original post link must remain above the body fold: %s", message)
	}
	previous := -1
	for _, text := range []string{
		post.Author.Name + " (@" + post.Author.ScreenName + ")", fixture.ReadingOrder[0], post.Translation,
		fixture.ReadingOrder[1], post.Text,
	} {
		at := strings.Index(fold, html.EscapeString(text))
		if at <= previous {
			t.Fatalf("fold lost or reordered %q: %s", text, fold)
		}
		previous = at
	}
	_, album, ok := strings.Cut(fold[previous:], "<tg-slideshow>")
	album, _, closed := strings.Cut(album, "</tg-slideshow>")
	if !ok || !closed {
		t.Fatalf("expected media in a folded slideshow: %s", fold)
	}
	previous = -1
	for _, photo := range post.Media {
		source := url.QueryEscape(photo.URL)
		at := strings.Index(album, source)
		if at <= previous || strings.Count(message, source) != 1 {
			t.Fatalf("photo %q missing, duplicated or reordered: %s", photo.URL, message)
		}
		previous = at
	}
}
