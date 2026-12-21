package translate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type capturedTranslationRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

func captureTranslationMessages(r *http.Request) (system, user string) {
	var payload capturedTranslationRequest
	_ = json.NewDecoder(r.Body).Decode(&payload)
	for _, message := range payload.Messages {
		switch message.Role {
		case "system":
			system = message.Content
		case "user":
			user = message.Content
		}
	}
	return system, user
}

func TestTranslateMasksURLsAndRestoresExact(t *testing.T) {
	const (
		url    = "https://example.com/a?x=1#frag"
		source = "New drop is live:\n\n" + url
	)
	var (
		mu     sync.Mutex
		system string
		user   string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sys, usr := captureTranslationMessages(r)
		mu.Lock()
		system, user = sys, usr
		mu.Unlock()
		writeTranslationJSON(w, "新版本已上线：\n\n[[ XPOST_URL_0 ]]")
	}))
	defer server.Close()

	tr := New(Config{Base: server.URL, Key: "secret-key", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.Translate(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if got != "新版本已上线：\n\n"+url {
		t.Fatalf("translation = %q, want exact restored url", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(user, url) || strings.Contains(user, "https://example.com") {
		t.Fatalf("provider request leaked url: %q", user)
	}
	if !strings.Contains(user, "[[XPOST_URL_0]]") {
		t.Fatalf("provider request missing placeholder: %q", user)
	}
	if !strings.Contains(system, "占位符") || !strings.Contains(system, "不要翻译链接") {
		t.Fatalf("system prompt lacks placeholder guidance: %q", system)
	}
}

func TestTranslateRestoresMultipleRepeatedAndPunctuatedURLs(t *testing.T) {
	const (
		first  = "https://example.com/a?x=1#frag"
		last   = "https://example.com/b?q=2."
		source = first + " open " + first + " then " + last
	)
	var (
		mu       sync.Mutex
		requests []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, user := captureTranslationMessages(r)
		mu.Lock()
		requests = append(requests, user)
		mu.Unlock()
		writeTranslationJSON(w, "[[XPOST_URL_0]] 打开 [[XPOST_URL_1]] 再看 [[ XPOST_URL_2 ]]")
	}))
	defer server.Close()

	tr := New(Config{Base: server.URL, Key: "secret-key", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.Translate(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	want := first + " 打开 " + first + " 再看 " + last
	if got != want {
		t.Fatalf("translation = %q, want %q", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	request := requests[0]
	if strings.Contains(request, "https://example.com") {
		t.Fatalf("provider request leaked url: %q", request)
	}
	for _, placeholder := range []string{"[[XPOST_URL_0]]", "[[XPOST_URL_1]]", "[[XPOST_URL_2]]"} {
		if !strings.Contains(request, placeholder) {
			t.Fatalf("provider request missing %s: %q", placeholder, request)
		}
	}
}

func TestTranslateMissingURLPlaceholderRetriesWithExplicitPrompt(t *testing.T) {
	const (
		url    = "https://example.com/a?x=1#frag"
		source = "New drop " + url + " is live."
	)
	var (
		mu     sync.Mutex
		users  []string
		calls  int
		output = []string{"新版本已上线。", "新版本已上线：" + urlPlaceholder(0)}
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, user := captureTranslationMessages(r)
		mu.Lock()
		users = append(users, user)
		response := output[calls]
		calls++
		mu.Unlock()
		writeTranslationJSON(w, response)
	}))
	defer server.Close()

	tr := New(Config{Base: server.URL, Key: "secret-key", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.Translate(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if got != "新版本已上线："+url {
		t.Fatalf("translation = %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2", calls)
	}
	if strings.Contains(users[0], url) || strings.Contains(users[1], url) {
		t.Fatalf("retry prompts leaked url: %#v", users)
	}
	if !strings.Contains(users[1], "把下面这段内容翻译成中文") ||
		!strings.Contains(users[1], "占位符") ||
		!strings.Contains(users[1], "[[XPOST_URL_0]]") {
		t.Fatalf("retry prompt lacks explicit placeholder guidance: %q", users[1])
	}
}

func TestTranslateMissingURLPlaceholderIsRetryableValidationError(t *testing.T) {
	const (
		url    = "https://example.com/a?x=1#frag"
		source = "New drop " + url + " is live."
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, user := captureTranslationMessages(r)
		if strings.Contains(user, url) {
			t.Errorf("provider request leaked url: %q", user)
		}
		writeTranslationJSON(w, "新版本已上线。")
	}))
	defer server.Close()

	tr := New(Config{Base: server.URL, Key: "secret-key", Model: "m", Timeout: time.Second, Client: server.Client()})
	_, err := tr.chat(context.Background(), source, false)
	var validation *outputValidationError
	if !errors.As(err, &validation) || validation.reason != "missing url placeholder" {
		t.Fatalf("chat error = %v, want missing url placeholder validation", err)
	}
	if !retryableOutput(err) {
		t.Fatal("missing url placeholder must be retryable")
	}
	for _, forbidden := range []string{url, "secret-key", source} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("error leaked %q: %q", forbidden, err.Error())
		}
	}

	_, err = tr.Translate(context.Background(), source)
	if !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("Translate error = %v, want all providers failed", err)
	}
	for _, forbidden := range []string{url, "secret-key", source, "XPOST_URL"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("final error leaked %q: %q", forbidden, err.Error())
		}
	}
}

func TestRestoreURLsRejectsOutOfRangePlaceholder(t *testing.T) {
	_, err := restoreURLs("新版本 "+urlPlaceholder(1), []string{"https://example.com/a"})
	var validation *outputValidationError
	if !errors.As(err, &validation) || validation.reason != "missing url placeholder" {
		t.Fatalf("restore error = %v, want missing url placeholder", err)
	}
	// Placeholders outside the masked range are left untouched when the
	// request had no URLs to mask.
	kept, err := restoreURLs("原文 [[XPOST_URL_0]]", nil)
	if err != nil || kept != "原文 [[XPOST_URL_0]]" {
		t.Fatalf("out-of-scope placeholder = %q, err=%v", kept, err)
	}
}

func TestTranslateExplicitPromptKeepsPlaceholderInstruction(t *testing.T) {
	const (
		url    = "https://example.com/a?x=1#frag"
		source = "Read " + url
	)
	var user string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, user = captureTranslationMessages(r)
		writeTranslationJSON(w, "阅读 "+urlPlaceholder(0))
	}))
	defer server.Close()

	tr := New(Config{Base: server.URL, Key: "secret-key", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.chat(context.Background(), source, true)
	if err != nil {
		t.Fatal(err)
	}
	if got != "阅读 "+url {
		t.Fatalf("translation = %q", got)
	}
	if strings.Contains(user, url) {
		t.Fatalf("explicit prompt leaked url: %q", user)
	}
	if !strings.Contains(user, "把下面这段内容翻译成中文") ||
		!strings.Contains(user, "占位符") ||
		!strings.Contains(user, "[[XPOST_URL_0]]") {
		t.Fatalf("explicit prompt lacks placeholder guidance: %q", user)
	}
}

func TestIsTranslationIgnoresURLPlaceholdersInSourceLength(t *testing.T) {
	source := "[[XPOST_URL_0]] [[XPOST_URL_1]] [[XPOST_URL_2]] go"
	if !isTranslation(source, "走吧") {
		t.Fatal("placeholders must not inflate the source length requirement")
	}
}

func TestTranslateSpacesCJKAndCachesNormalizedOutput(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeTranslationJSON(w, "用React和Node.js开发")
	}))
	defer server.Close()

	tr := New(Config{Base: server.URL, Key: "secret-key", Model: "m", Timeout: time.Second, Client: server.Client()})
	for i := range 2 {
		got, err := tr.Translate(context.Background(), "Develop with React and Node.js")
		if err != nil {
			t.Fatal(err)
		}
		if got != "用 React 和 Node.js 开发" {
			t.Fatalf("translation %d = %q", i, got)
		}
	}
	if calls != 1 {
		t.Fatalf("provider calls = %d, want cached single call", calls)
	}
}

func TestTranslateSpacesCJKAroundRestoredURLWithoutChangingURL(t *testing.T) {
	const url = "https://example.com/a?x=1#frag"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, user := captureTranslationMessages(r)
		if strings.Contains(user, url) {
			t.Errorf("provider request leaked url: %q", user)
		}
		writeTranslationJSON(w, "看"+urlPlaceholder(0)+"用React和Node.js开发")
	}))
	defer server.Close()

	tr := New(Config{Base: server.URL, Key: "secret-key", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.Translate(context.Background(), "看 "+url+" 用React")
	if err != nil {
		t.Fatal(err)
	}
	want := "看 " + url + " 用 React 和 Node.js 开发"
	if got != want {
		t.Fatalf("translation = %q, want %q", got, want)
	}
	if !strings.Contains(got, url) {
		t.Fatalf("restored url changed: %q", got)
	}
}
