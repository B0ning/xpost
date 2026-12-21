package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

func TestOutputValidationLogsAndTraceSafeFields(t *testing.T) {
	const (
		sourceSecret = "SECRET-SOURCE"
		outputSecret = "SECRET-OUTPUT"
		urlSecret    = "https://secret.example/path?token=URLSECRET"
		keySecret    = "sk-validation-secret-123"
	)
	longOutput := outputSecret + strings.Repeat("中文", 2500)
	cases := []struct {
		name   string
		source string
		reply  string
		code   string
		urls   int
	}{
		{"empty translation", sourceSecret + " English sentence", "", validationCodeEmptyTranslation, 0},
		{"prompt echo", sourceSecret + " English sentence", "翻译引擎 " + outputSecret, validationCodePromptEcho, 0},
		{"translation too long", sourceSecret + " English sentence", longOutput, validationCodeTooLong, 0},
		{"not chinese", sourceSecret + " English sentence", outputSecret + " still English.", validationCodeNotChinese, 0},
		{"missing url placeholder", sourceSecret + " Read " + urlSecret, outputSecret + " 新版本已上线。", validationCodeMissingURL, 1},
		{"duplicate url placeholder", sourceSecret + " Read " + urlSecret + " and https://second.example/b", outputSecret + " 阅读 [[XPOST_URL_0]] [[XPOST_URL_0]] 现在", validationCodeDuplicateURL, 2},
		{"unexpected url placeholder", sourceSecret + " English sentence", outputSecret + " [[XPOST_URL_0]] 已上线", validationCodeUnexpectedURL, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := tc.reply
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeTranslationJSON(w, reply)
			}))
			defer server.Close()
			t.Setenv(logging.LevelEnv, "warn")
			t.Setenv(logging.FormatEnv, "json")
			var logs bytes.Buffer
			previous := logging.Default()
			logging.SetDefault(logging.New(&logs))
			t.Cleanup(func() { logging.SetDefault(previous) })
			store := trace.NewStore(4, 16)
			traceID := store.Start()
			ctx := store.ToContext(context.Background(), traceID)
			tr := New(Config{Base: server.URL, Key: keySecret, Model: "m", Timeout: time.Second, Client: server.Client()})
			_, err := tr.chat(ctx, tc.source, false)
			var validation *outputValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("chat error = %v, want validation error", err)
			}
			if validation.code != tc.code {
				t.Fatalf("validation code = %q, want %q", validation.code, tc.code)
			}
			if tc.code == validationCodeDuplicateURL && validation.reason != "invalid url placeholder" {
				t.Fatalf("duplicate reason = %q", validation.reason)
			}
			if tc.code != validationCodeTooLong && !retryableOutput(err) {
				t.Fatalf("validation %q must stay retryable", tc.code)
			}
			output := strings.TrimSpace(reply)
			sourceRunes := len([]rune(tc.source))
			outputRunes := len([]rune(output))
			han := hanCount(output)
			needHan := translationNeedHan(tc.source)
			detail := fmt.Sprintf("output_rejected code=%s source_runes=%d output_runes=%d han=%d need_han=%d urls=%d",
				tc.code, sourceRunes, outputRunes, han, needHan, tc.urls)
			events, ok := store.Snapshot(traceID)
			if !ok {
				t.Fatal("trace not recorded")
			}
			found := false
			for _, event := range events {
				if strings.Contains(event.Detail, detail) {
					found = true
				}
				for _, forbidden := range []string{sourceSecret, outputSecret, urlSecret, keySecret} {
					if strings.Contains(event.Detail, forbidden) {
						t.Fatalf("trace leaked %q: %s", forbidden, event.Detail)
					}
				}
			}
			if !found {
				t.Fatalf("trace missing %q: %#v", detail, events)
			}
			logText := logs.String()
			for _, want := range []string{
				`"msg":"translate output rejected"`,
				`"code":"` + tc.code + `"`,
				`"source_runes":` + fmt.Sprint(sourceRunes),
				`"output_runes":` + fmt.Sprint(outputRunes),
				`"han":` + fmt.Sprint(han),
				`"need_han":` + fmt.Sprint(needHan),
				`"urls":` + fmt.Sprint(tc.urls),
			} {
				if !strings.Contains(logText, want) {
					t.Fatalf("log missing %q: %s", want, logText)
				}
			}
			for _, forbidden := range []string{sourceSecret, outputSecret, urlSecret, keySecret} {
				if strings.Contains(logText, forbidden) {
					t.Fatalf("log leaked %q: %s", forbidden, logText)
				}
			}
		})
	}
}

func TestIsTranslation(t *testing.T) {
	english := "slop research existed before ai. those pi's would have phd student armies writing papers."
	chinese := "灌水研究在 AI 之前就存在了。那些 PI 会让博士生军团写几乎读不懂的论文。"
	if !isTranslation(english, chinese) {
		t.Fatal("a Chinese rendering must be accepted")
	}
	// Echoing the English source back is not a translation.
	if isTranslation(english, english) {
		t.Fatal("english echo must be rejected")
	}
	// Annotating one term is not a translation either.
	if isTranslation(english, "slop research existed before AI（人工智能）.") {
		t.Fatal("bare annotation must be rejected")
	}
	// A CJK source is exempt: kana/hangul legitimately survive translation.
	if !isTranslation("これはテストです", "这是一个测试") {
		t.Fatal("cjk source must be accepted")
	}
}

func TestIsTranslationShortSources(t *testing.T) {
	accept := []struct{ source, output string }{
		{"water", "水"},
		{"cool", "酷"},
		{"hi", "嗨"},
		{"I", "我"},
		{"good", "好"},
		{"12345", "12345"},
		{"1", "1"},
		{"a", "a"},
		{"😀", "😀"},
		{"hello", "你好"},
	}
	for _, tc := range accept {
		if !isTranslation(tc.source, tc.output) {
			t.Errorf("isTranslation(%q, %q) = false, want true", tc.source, tc.output)
		}
	}
	reject := []struct{ source, output string }{
		{"foo", "foo"},
		{"hello world", "hello world"},
	}
	for _, tc := range reject {
		if isTranslation(tc.source, tc.output) {
			t.Errorf("isTranslation(%q, %q) = true, want false", tc.source, tc.output)
		}
	}
}

func TestIsTranslationLongSourceThresholdNotRelaxed(t *testing.T) {
	// 79 runes of prose need 9 Han characters (79/8).
	long := strings.Repeat("word ", 16)
	if got := len([]rune(strings.TrimSpace(long))); got != 79 {
		t.Fatalf("fixture length = %d, want 79", got)
	}
	if isTranslation(long, strings.Repeat("这", 8)) {
		t.Fatal("a long source with too few Han characters must be rejected")
	}
	if !isTranslation(long, strings.Repeat("这", 9)) {
		t.Fatal("a long source meeting the Han requirement must be accepted")
	}
}

// Links dominate short posts and used to inflate the Han-character requirement,
// so a correct short translation was rejected as an English echo.
func TestIsTranslationIgnoresLinks(t *testing.T) {
	source := "OpenMouse Desktop 1.0.0 is out!\n\nhttps://openmouse.app/download"
	output := "OpenMouse Desktop 1.0.0 上线啦！\n\nhttps://openmouse.app/download"
	if !isTranslation(source, output) {
		t.Fatal("short translation with a link must be accepted")
	}
}

func TestTranslateKeepsNaturalModelOutput(t *testing.T) {
	const expected = "GPT-6.3 Astra 终于上线了！"
	var systemPrompt string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if len(request.Messages) != 2 || request.Messages[0].Role != "system" {
			t.Fatalf("messages = %#v", request.Messages)
		}
		systemPrompt = request.Messages[0].Content
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"GPT-6.3 Astra 终于上线了！"}}]}`))
	}))
	defer server.Close()

	translator := New(Config{Base: server.URL, Key: "test", Model: "test", Timeout: time.Second, Client: server.Client()})
	got, err := translator.Translate(context.Background(), "GPT-6.3 Astra is finally here.")
	if err != nil {
		t.Fatal(err)
	}
	if got != expected {
		t.Fatalf("translation = %q, want exact model output %q", got, expected)
	}
	if !strings.Contains(systemPrompt, "自然、口语化") || !strings.Contains(systemPrompt, "保留产品名") {
		t.Fatalf("system prompt lacks natural Chinese and term-preservation guidance: %q", systemPrompt)
	}
}

// Missing translations were mostly the model answering with commentary; a
// validation failure must be marked retryable, while HTTP failures must not.
func TestRetryableOutput(t *testing.T) {
	if !retryableOutput(errors.New("translation not in Chinese")) {
		t.Fatal("validation failure must retry")
	}
	if retryableOutput(errors.New("translate HTTP 500")) {
		t.Fatal("http failure must not retry")
	}
}

func TestShouldTranslateChineseEvenWhenUpstreamSaysJapanese(t *testing.T) {
	cases := []struct {
		text string
		lang string
		want bool
	}{
		{"adhd就是看片也集中不了注意力啊", "ja", false},
		{"这个真是我了，看着看着就刷其他东西去了", "ja", false},
		{"ADHD就是看片也集中不了注意力啊", "en", false},
		{"这是中文，夹杂 English 产品名", "zh", false},
		{"hello world", "zh", true},
		{"これはテストです", "zh", true},
		{"안녕하세요", "en", true},
	}
	for _, tc := range cases {
		if got := ShouldTranslate(tc.text, tc.lang); got != tc.want {
			t.Errorf("ShouldTranslate(%q, %q) = %v, want %v", tc.text, tc.lang, got, tc.want)
		}
	}
}

func TestShouldTranslateIgnoresURLsForChinese(t *testing.T) {
	text := "这个真是我了 https://x.com/someone/status/1234567890?s=20&t=abcdefghijklmnop"
	if ShouldTranslate(text, "ja") {
		t.Fatal("a Chinese post with a tracking URL must not be translated")
	}
}

func TestShouldTranslateIgnoresMetadata(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"@AIloverbaby 浪费掉", false},
		{"@taketokennn 我的天哪astra大人", false},
		{"@someone This is great", true},
		{"@someone すごい", true},
		{"안녕하세요", true},
		{"这是中文，夹杂 English 产品名", false},
		{"@someone #AI $TSLA https://example.com/very/long/tracking/path", false},
		{"@someone", false},
		{"https://example.com/only-a-link", false},
		{"中文帖子 #AI $TSLA https://example.com/very/long/tracking/path", false},
	}
	for _, tc := range cases {
		if got := ShouldTranslate(tc.text, "ja"); got != tc.want {
			t.Errorf("ShouldTranslate(%q, %q) = %v, want %v", tc.text, "ja", got, tc.want)
		}
	}
}
