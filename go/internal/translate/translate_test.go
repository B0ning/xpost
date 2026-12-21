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
	"sync/atomic"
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
		finish string
		code   string
		urls   int
	}{
		{"empty translation", sourceSecret + " English sentence", "", "", validationCodeEmptyTranslation, 0},
		{"prompt echo", sourceSecret + " English sentence", explicitTranslationPrompt + outputSecret, "", validationCodePromptEcho, 0},
		{"translation too long", sourceSecret + " English sentence", longOutput, "", validationCodeTooLong, 0},
		{"not chinese", sourceSecret + " English sentence", outputSecret + " still English.", "", validationCodeNotChinese, 0},
		{"output truncated", sourceSecret + " English sentence", outputSecret + " 被截断的译文", "length", validationCodeOutputTruncated, 0},
		{"untranslated", "今日はとても暑いですね", "今日はとても暑いですね", "", validationCodeUntranslated, 0},
		{"missing url placeholder", sourceSecret + " Read " + urlSecret, outputSecret + " 新版本已上线。", "", validationCodeMissingURL, 1},
		{"duplicate url placeholder", sourceSecret + " Read " + urlSecret + " and https://second.example/b", outputSecret + " 阅读 [[XPOST_URL_0]] [[XPOST_URL_0]] 现在", "", validationCodeDuplicateURL, 2},
		{"unexpected url placeholder", sourceSecret + " English sentence", outputSecret + " [[XPOST_URL_0]] 已上线", "", validationCodeUnexpectedURL, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := tc.reply
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.finish != "" {
					w.Header().Set("content-type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"choices": []map[string]any{{"message": map[string]string{"content": reply}, "finish_reason": tc.finish}},
					})
					return
				}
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
	// Japanese sources are not exempt any more: a Chinese rendering is still
	// required, and echoing the kana source back is not a translation.
	if !isTranslation("これはテストです", "这是一个测试") {
		t.Fatal("japanese translation must be accepted")
	}
	if isTranslation("これはテストです", "これはテストです") {
		t.Fatal("japanese echo must be rejected")
	}
}

// Kana and Hangul inside URLs, mentions and hashtags are metadata and must not
// make a legitimate translation look untranslated.
func TestIsTranslationIgnoresMetadataScripts(t *testing.T) {
	cases := []struct {
		name, source, output string
		want                 bool
	}{
		{
			"japanese url preserved",
			"Read https://example.com/はじめに",
			"阅读 https://example.com/はじめに",
			true,
		},
		{
			"japanese hashtag preserved",
			"Check this #はじめに",
			"看看这个 #はじめに",
			true,
		},
		{
			"korean hashtag preserved",
			"This is great #한글",
			"这很棒 #한글",
			true,
		},
		{
			"japanese echo still rejected",
			"今日はとても暑いですね",
			"今日はとても暑いですね",
			false,
		},
		{
			"korean echo still rejected",
			"안녕하세요",
			"안녕하세요",
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTranslation(tc.source, tc.output); got != tc.want {
				t.Fatalf("isTranslation(%q, %q) = %v, want %v", tc.source, tc.output, got, tc.want)
			}
		})
	}
}

func TestIsTranslationProperNamesAndMentions(t *testing.T) {
	brandList := "Claude Opus, GPT-5, Gemini Pro, Grok and Llama"
	if got := translationNeedHan(brandList); got != 1 {
		t.Fatalf("translationNeedHan(brand list) = %d, want 1", got)
	}
	if !isTranslation(brandList, "Claude Opus、GPT-5、Gemini Pro、Grok 和 Llama") {
		t.Fatal("proper-name list with a translated connective must be accepted")
	}
	if isTranslation(brandList, brandList) {
		t.Fatal("proper-name list echo must be rejected")
	}
	// A fully capitalized English sentence is real prose, even though every
	// token looks like a proper name; annotating one term must not pass.
	sentence := "OpenAI Releases New Model With Improved Reasoning And Coding Performance"
	if isTranslation(sentence, "OpenAI Releases New Model With Improved Reasoning（推理）And Coding Performance") {
		t.Fatal("capitalized sentence with a single annotation must be rejected")
	}
	if !isTranslation(sentence, "OpenAI 发布新模型，推理与编程性能均有提升") {
		t.Fatal("proper translation of capitalized sentence must be accepted")
	}
	mentions := "@sama @elonmusk @karpathy @ylecun congrats!"
	if got := translationNeedHan(mentions); got != 1 {
		t.Fatalf("translationNeedHan(mentions) = %d, want 1", got)
	}
	if !isTranslation(mentions, "@sama @elonmusk @karpathy @ylecun 恭喜！") {
		t.Fatal("mention post with translated text must be accepted")
	}
	if isTranslation(mentions, mentions) {
		t.Fatal("mention post echo must be rejected")
	}
	long := "This release ships a new translation pipeline that validates every provider response before showing it to readers."
	if isTranslation(long, long) {
		t.Fatal("long English sentence echo must be rejected")
	}
	if !isTranslation(long, "这次发布上线了新的翻译链路，会在展示给读者前校验每个提供方的响应。") {
		t.Fatal("long English sentence translation must be accepted")
	}
}

// Lowercase English content words left untranslated in the output must be
// rejected even when a short bracket annotation satisfies the Han threshold.
func TestIsTranslationUntranslatedContentWords(t *testing.T) {
	cases := []struct{ name, source, output string }{
		{
			"lowercase for kept",
			"OpenAI Launches New ChatGPT Model for Developers",
			"OpenAI Launches New ChatGPT Model（模型）for Developers",
		},
		{
			"lowercase and kept",
			"OpenAI Releases New Model With Improved Reasoning and Coding Performance",
			"OpenAI Releases New Model With Improved Reasoning（推理）and Coding Performance",
		},
		{
			"glued for after han",
			"OpenAI Launches New ChatGPT Model for Developers",
			"OpenAI Launches New ChatGPT Model模型for Developers",
		},
		{
			"glued for inside chinese",
			"OpenAI Launches New ChatGPT Model for Developers",
			"OpenAI 推出新模型for开发者",
		},
		{
			"for in chinese sentence",
			"OpenAI Launches New ChatGPT Model for Developers",
			"OpenAI 推出新模型 for 开发者",
		},
		{
			"for in fullwidth parens",
			"OpenAI Launches New ChatGPT Model for Developers",
			"OpenAI 推出新模型（for）开发者",
		},
		{
			"and in chinese sentence",
			"OpenAI Releases New Model With Improved Reasoning and Coding Performance",
			"OpenAI 发布新模型 and 提升编程性能",
		},
		{
			"for after parenthetical translation",
			"OpenAI Launches New ChatGPT Model for Developers",
			"OpenAI Launches New ChatGPT Model（新模型发布）for Developers",
		},
		{
			"for with short annotation",
			"OpenAI New Model for Developers",
			"OpenAI New Model（新模型）for Developers",
		},
		{
			"for with parenthetical source",
			"OpenAI Launches New ChatGPT Model（新模型发布）for Developers",
			"OpenAI Launches New ChatGPT Model（新模型发布）for Developers",
		},
		{
			"for with short annotation source",
			"OpenAI New Model（新模型）for Developers",
			"OpenAI New Model（新模型）for Developers",
		},
		{
			"for kept with plenty of han",
			"OpenAI Launches New ChatGPT Model for Developers",
			"OpenAI 推出新模型for开发者",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			validation := translationScriptError(tc.source, tc.output)
			if validation == nil {
				t.Fatalf("translationScriptError(%q, %q) = nil, want rejection", tc.source, tc.output)
			}
			if validation.code != validationCodeUntranslated {
				t.Fatalf("validation code = %q, want %q", validation.code, validationCodeUntranslated)
			}
		})
	}
	if !isTranslation("OpenAI Launches New ChatGPT Model for Developers", "OpenAI 推出面向开发者的新 ChatGPT 模型") {
		t.Fatal("real translation of title with lowercase for must be accepted")
	}
	if !isTranslation("OpenAI Releases New Model With Improved Reasoning and Coding Performance", "OpenAI 发布推理与编程性能均有提升的新模型") {
		t.Fatal("real translation of title with lowercase and must be accepted")
	}
	if !isTranslation("DeepL is the best translation engine", "DeepL 是最好的翻译引擎") {
		t.Fatal("DeepL sentence translation must be accepted")
	}
	if !isTranslation("Claude Opus, GPT-5, Gemini Pro, Grok and Llama", "Claude Opus、GPT-5、Gemini Pro、Grok 和 Llama") {
		t.Fatal("brand list with translated connective must be accepted")
	}
	if !isTranslation("Don't explain, just show the code.", "不要解释，直接展示代码。") {
		t.Fatal("natural translation of Don't explain sentence must be accepted")
	}
	// CamelCase brands and tool names kept in a translated sentence must not
	// be mistaken for untranslated lowercase residue.
	accept := []struct{ name, source, output string }{
		{"new iphone", "New iPhone", "新 iPhone"},
		{"new iphone 16 pro", "New iPhone 16 Pro", "新款 iPhone 16 Pro"},
		{"iphone 16 review", "iPhone 16 Review", "iPhone 16 评测"},
		{"install docker", "Install docker", "安装 docker"},
		{"use git rebase", "Use git rebase", "使用 git rebase"},
		{"install docker unspaced", "Install docker", "安装docker"},
		{"use git rebase unspaced", "Use git rebase", "使用git rebase"},
		{"install docker unspaced sentence", "Install docker now", "现在安装docker"},
		{"use git rebase unspaced sentence", "Use git rebase now", "现在使用git rebase"},
		{"normal title translation", "OpenAI Launches New ChatGPT Model for Developers", "OpenAI 推出新模型"},
	}
	for _, tc := range accept {
		t.Run(tc.name, func(t *testing.T) {
			if !isTranslation(tc.source, tc.output) {
				t.Fatalf("isTranslation(%q, %q) = false, want true", tc.source, tc.output)
			}
		})
	}
	if isTranslation("Apple Announces New iPhone With Better Battery Life", "Apple Announces New iPhone With Better Battery（电池）Life") {
		t.Fatal("title with a single bracketed annotation must be rejected")
	}
	// CamelCase brands with internal capitals are proper names.
	for _, token := range []string{"iPhone", "macOS", "iOS", "eBay"} {
		if !properNameToken(token) {
			t.Errorf("properNameToken(%q) = false, want true", token)
		}
	}
	for _, token := range []string{"docker", "git", "rebase", "for"} {
		if properNameToken(token) {
			t.Errorf("properNameToken(%q) = true, want false", token)
		}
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
	// Brand and proper-noun snippets returned verbatim are acceptable short
	// sources; long English echoes must still be rejected.
	echoes := []struct{ source, output string }{
		{"foo", "foo"},
		{"xpost", "xpost"},
		{"OpenAI GPT", "OpenAI GPT"},
		{"  OpenAI GPT  ", "OpenAI GPT"},
		{"hello world", "hello world"},
	}
	for _, tc := range echoes {
		if !isTranslation(tc.source, tc.output) {
			t.Errorf("isTranslation(%q, %q) = false, want true", tc.source, tc.output)
		}
	}
	reject := []struct{ source, output string }{
		{strings.Repeat("word ", 7), strings.Repeat("word ", 7)},
		{"slop research existed before ai. those pi's would have phd student armies writing papers.", "slop research existed before ai. those pi's would have phd student armies writing papers."},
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

func TestTranslateSkipsNonProseWithoutProvider(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeTranslationJSON(w, "不应调用的中文译文。")
	}))
	defer server.Close()
	tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	cases := []struct{ text, want string }{
		{"12345", "12345"},
		{"😀", "😀"},
		{"@user https://example.com/status/1", "@user https://example.com/status/1"},
		{"!!!???", "!!!???"},
		{"", ""},
		{"  \n\t ", ""},
	}
	for _, tc := range cases {
		got, err := tr.Translate(context.Background(), tc.text)
		if err != nil {
			t.Fatalf("Translate(%q) err = %v", tc.text, err)
		}
		if got != tc.want {
			t.Fatalf("Translate(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("provider calls = %d, want 0", calls.Load())
	}
	tr.mu.Lock()
	cached, pending := len(tr.cache), len(tr.pending)
	tr.mu.Unlock()
	if cached != 0 || pending != 0 {
		t.Fatalf("non-prose cached=%d pending=%d, want 0/0", cached, pending)
	}
	if attempts := tr.Metrics().Attempts; attempts != 0 {
		t.Fatalf("provider attempts = %d, want 0", attempts)
	}
}

func TestTranslateAcceptsTranslationEngineTerm(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "DeepL 是最好的翻译引擎")
	}))
	defer server.Close()
	tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.Translate(context.Background(), "DeepL is the best translation engine")
	if err != nil {
		t.Fatal(err)
	}
	if got != "DeepL 是最好的翻译引擎" {
		t.Fatalf("translation = %q", got)
	}
}

func TestTranslateRejectsPromptLeakAndFrameworkPrefixes(t *testing.T) {
	systemFragment := string([]rune(systemPrompt)[:promptEchoMinRunes])
	replies := []struct{ name, reply string }{
		{"here is the translation", "Here is the translation: 这是译文"},
		{"here's the translation", "Here's the translation: 这是译文"},
		{"here is your translation", "Here is your translation: 这是译文"},
		{"translation colon", "Translation: 这是译文"},
		{"markdown translation label", "**Translation:** 这是译文"},
		{"markdown translation label with closing asterisks", "**Translation:** 这是译文 **"},
		{"short instruction echo", "只输出译文，不要解释"},
		{"sentence by sentence echo", "逐句对照"},
		{"the translation is", "The translation is 这是译文"},
		{"translation yiwen fullwidth", "译文：这是译文"},
		{"translation yiwen ascii", "译文:这是译文"},
		{"translation fanyi fullwidth", "翻译：这是译文"},
		{"translation fanyi ascii", "翻译:这是译文"},
		{"yixia fanyi", "以下是翻译：这是译文"},
		{"yixia yiwen", "以下是译文：这是译文"},
		{"zhongwen fanyi fullwidth", "中文翻译：这是译文"},
		{"zhongwen fanyi ascii", "中文翻译:这是译文"},
		{"system prompt fragment", "这是结果 " + systemFragment},
		{"explicit prompt fragment", strings.TrimSpace(explicitTranslationPrompt)},
	}
	for _, tc := range replies {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeTranslationJSON(w, tc.reply)
			}))
			defer server.Close()
			tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
			_, err := tr.chat(context.Background(), "Hello world", false)
			var validation *outputValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("chat error = %v, want validation error", err)
			}
			if validation.code != validationCodePromptEcho || validation.reason != "prompt echo rejected" {
				t.Fatalf("validation = %+v, want prompt echo", validation)
			}
		})
	}
	// "不要解释" is ordinary translated prose, not prompt echo; a reply that
	// contains the longer instruction fragment is still rejected.
	for _, tc := range []struct{ name, source, output string }{
		{"don't explain translation", "Don't explain, just show the code.", "不要解释，直接展示代码。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeTranslationJSON(w, tc.output)
			}))
			defer server.Close()
			tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
			got, err := tr.chat(context.Background(), tc.source, false)
			if err != nil || got != tc.output {
				t.Fatalf("chat = %q, err=%v", got, err)
			}
		})
	}
	// A normal Chinese rendering that mentions 翻译引擎 or starts with a
	// non-framework phrase must not be mistaken for a prompt echo.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "最好的翻译引擎是 DeepL")
	}))
	defer server.Close()
	tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.chat(context.Background(), "The best translation engine is DeepL", false)
	if err != nil || got != "最好的翻译引擎是 DeepL" {
		t.Fatalf("chat = %q, err=%v", got, err)
	}
	// A source that itself starts with "Translation:" translates its prefix
	// legitimately; the Chinese rendering must not be rejected as commentary.
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "翻译：教育是探索世界的关键。")
	}))
	defer server.Close()
	tr = New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err = tr.chat(context.Background(), "Translation: Education is the key to exploring the world.", false)
	if err != nil || got != "翻译：教育是探索世界的关键。" {
		t.Fatalf("source framework prefix chat = %q, err=%v", got, err)
	}
	// Only the corresponding target-language label is exempt; an unrelated
	// English commentary wrapper is still rejected.
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "Here is the translation: 教育是探索世界的关键。")
	}))
	defer server.Close()
	tr = New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	_, err = tr.chat(context.Background(), "Translation: Education is the key to exploring the world.", false)
	var validation *outputValidationError
	if !errors.As(err, &validation) || validation.code != validationCodePromptEcho {
		t.Fatalf("unrelated framework wrapper error = %v, want prompt echo", err)
	}
	// Markdown/quoted wrappers on the source still count as the framework label.
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "翻译：你好世界")
	}))
	defer server.Close()
	tr = New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err = tr.chat(context.Background(), "\"Translation: Hello world\"", false)
	if err != nil || got != "翻译：你好世界" {
		t.Fatalf("quoted source prefix chat = %q, err=%v", got, err)
	}
	// Short source prefix pair: English prefix translates to the Chinese label.
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "翻译：你好世界")
	}))
	defer server.Close()
	tr = New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err = tr.chat(context.Background(), "Translation: Hello world", false)
	if err != nil || got != "翻译：你好世界" {
		t.Fatalf("short source prefix chat = %q, err=%v", got, err)
	}
	// A Chinese source prefix keeps its Chinese label in the Chinese output.
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "翻译：你好世界")
	}))
	defer server.Close()
	tr = New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err = tr.chat(context.Background(), "翻译：Hello world", false)
	if err != nil || got != "翻译：你好世界" {
		t.Fatalf("chinese source prefix chat = %q, err=%v", got, err)
	}
	// A Chinese source translated into an English commentary wrapper is still
	// rejected: the target language is Chinese.
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, "Translation: Hello world")
	}))
	defer server.Close()
	tr = New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	_, err = tr.chat(context.Background(), "翻译：Hello world", false)
	if !errors.As(err, &validation) || validation.code != validationCodePromptEcho {
		t.Fatalf("chinese source english wrapper error = %v, want prompt echo", err)
	}
	// Framework prefix pairs: Chinese labels pass when the source starts with
	// any framework prefix; English labels pass only for the exact same
	// English prefix.
	for _, tc := range []struct {
		name, source, output string
		reject               bool
	}{
		{"zh source zh label", "翻译：Hello world", "翻译：你好世界", false},
		{"zh source other zh label", "翻译：Hello world", "译文：你好世界", false},
		{"zh source en translation label", "翻译：Hello world", "Translation: Hello world", true},
		{"zh source here is the translation", "翻译：Hello world", "Here is the translation: Hello world", true},
		{"en source zh label", "Translation: Hello world", "翻译：你好世界", false},
		{"en source same label", "Translation: Hello world", "Translation: 你好世界", false},
		{"en source different label", "Translation: Hello world", "Here is the translation: 你好世界", true},
		{"en here source same prefix", "Here is the translation: Hello world", "Here is the translation: 你好世界", false},
		{"en here source different label", "Here is the translation: Hello world", "Translation: 你好世界", true},
		{"unprefixed source en label", "Hello world", "Translation: 你好世界", true},
		{"unprefixed source zh label", "Hello world", "翻译：你好世界", true},
		{"plain translation", "DeepL is the best translation engine", "DeepL 是最好的翻译引擎", false},
		{"markdown bold en label", "Hello world", "**Translation:** 你好世界", true},
		{"markdown bold zh label", "Hello world", "**翻译：** 你好世界", true},
		{"markdown italic en label", "Hello world", "*Translation:* 你好世界", true},
		{"backtick en label", "Hello world", "`Translation:` 你好世界", true},
		{"quoted en source zh label", "\"Translation: Hello world\"", "翻译：你好世界", false},
		{"quoted en source en label", "\"Translation: Hello world\"", "Translation: 你好世界", false},
		{"single quoted en source zh label", "'Translation: Hello world'", "翻译：你好世界", false},
		{"backtick quoted en source zh label", "`Translation: Hello world`", "翻译：你好世界", false},
		{"chinese quoted en source zh label", "“Translation: Hello world”", "翻译：你好世界", false},
		{"markdown source en label translated", "**Translation:** Hello world", "翻译：你好世界", false},
		{"quoted source markdown output", "\"Translation: Hello world\"", "**Translation:** 你好世界", false},
		{"quoted unprefixed source en label", "\"Hello world\"", "**Translation:** 你好世界", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := responseHasFrameworkPrefix(tc.source, tc.output); got != tc.reject {
				t.Fatalf("responseHasFrameworkPrefix(%q, %q) = %v, want %v", tc.source, tc.output, got, tc.reject)
			}
		})
	}
}

func TestTranslateRejectsLengthFinishReason(t *testing.T) {
	for _, finish := range []string{"length", " Length ", "LENGTH"} {
		t.Run(finish, func(t *testing.T) {
			const reply = "这是一段被截断的中文译文"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + reply + `"},"finish_reason":"` + finish + `"}]}`))
			}))
			defer server.Close()
			t.Setenv(logging.LevelEnv, "warn")
			t.Setenv(logging.FormatEnv, "json")
			var logs bytes.Buffer
			previous := logging.Default()
			logging.SetDefault(logging.New(&logs))
			t.Cleanup(func() { logging.SetDefault(previous) })
			tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
			_, err := tr.chat(context.Background(), "A sentence that should be translated.", false)
			var validation *outputValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("chat error = %v, want validation error", err)
			}
			if validation.code != validationCodeOutputTruncated || validation.reason != "translation truncated" {
				t.Fatalf("validation = %+v, want truncated", validation)
			}
			logText := logs.String()
			for _, want := range []string{`"msg":"translate output rejected"`, `"code":"output_truncated"`} {
				if !strings.Contains(logText, want) {
					t.Fatalf("logs missing %q: %s", want, logText)
				}
			}
			if strings.Contains(logText, reply) {
				t.Fatalf("logs leaked output body: %s", logText)
			}
		})
	}
	// A normal stop finish reason is still accepted.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"正常中文译文。"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()
	tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.chat(context.Background(), "Hello world", false)
	if err != nil || got != "正常中文译文。" {
		t.Fatalf("stop finish chat = %q, err=%v", got, err)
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
	if !retryableOutput(errors.New("translation truncated")) {
		t.Fatal("truncated translation must retry")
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

func TestShouldTranslateSkipsNonProse(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"12345", false},
		{"😀", false},
		{"😀😀", false},
		{"!!!???", false},
		{"-1 2 3", false},
		{"@user https://example.com/status/1", false},
		{"https://example.com/status/1", false},
		{"@user #tag $TSLA", false},
		{"hello", true},
		{"今日はとても暑いですね", true},
		{"안녕하세요", true},
	}
	for _, tc := range cases {
		if got := ShouldTranslate(tc.text, "en"); got != tc.want {
			t.Errorf("ShouldTranslate(%q, %q) = %v, want %v", tc.text, "en", got, tc.want)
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

func TestIsTranslationEchoLengthBoundary(t *testing.T) {
	for _, length := range []int{2, 5, 15, 16, 31, 32} {
		source := strings.Repeat("a", length)
		if !isTranslation(source, source) {
			t.Fatalf("echo of %d-rune source must be accepted", length)
		}
	}
	for _, length := range []int{33, 40, 79} {
		source := strings.Repeat("a", length)
		if isTranslation(source, source) {
			t.Fatalf("echo of %d-rune source must be rejected", length)
		}
	}
	spaced := "  " + strings.Repeat("b", 32) + "\n"
	if !isTranslation(spaced, strings.Repeat("b", 32)) {
		t.Fatal("trimmed 32-rune echo must be accepted")
	}
	if !isTranslation("hello", "  你好  ") {
		t.Fatal("translation with outer whitespace must be accepted")
	}

	// Han requirement is runes/8 with a floor of one: 33/8 = 4, 40/8 = 5.
	source33 := strings.Repeat("a", 33)
	if isTranslation(source33, strings.Repeat("汉", 3)) {
		t.Fatal("33-rune source accepted with 3 Han characters, want at least 4")
	}
	if !isTranslation(source33, strings.Repeat("汉", 4)) {
		t.Fatal("33-rune source rejected with 4 Han characters")
	}
	source40 := strings.Repeat("a", 40)
	if isTranslation(source40, strings.Repeat("汉", 4)) {
		t.Fatal("40-rune source accepted with 4 Han characters, want at least 5")
	}
	if !isTranslation(source40, strings.Repeat("汉", 5)) {
		t.Fatal("40-rune source rejected with 5 Han characters")
	}
}

func TestIsTranslationEdgeInputs(t *testing.T) {
	cases := []struct {
		name, source, output string
		want                 bool
	}{
		{"empty source", "", "任意输出", true},
		{"whitespace source", " \n\t ", "任意输出", true},
		{"url only", "https://example.com/a", "没有链接", true},
		{"url only echo", "https://example.com/a", "https://example.com/a", true},
		{"url plus short prose echo", "https://example.com/a xpost", "https://example.com/a xpost", true},
		{"url plus short prose translation", "https://example.com/a xpost", "https://example.com/a 品牌", true},
		{"url trimmed never counts", "https://example.com/a " + strings.Repeat("x", 32), "https://example.com/a " + strings.Repeat("x", 32), true},
		{"url plus long prose echo rejected", "https://example.com/a " + strings.Repeat("x", 33), "https://example.com/a " + strings.Repeat("x", 33), false},
		{"long digits translate to themselves", strings.Repeat("1", 40), "随便", true},
		{"long emoji translate to themselves", strings.Repeat("😀", 40), "different", true},
		{"punctuation only", "!!!???----", "other", true},
		{"zero width only", "\u200b\u200d", "x", true},
		{"combining mark translation", "cafe\u0301", "咖啡", true},
		{"combining mark short echo", "cafe\u0301", "cafe\u0301", true},
		{"single char accepted unchanged", "I", "I", true},
		{"single char output not validated", "I", "x", true},
		{"eight char output not validated", "12345678", "x", true},
		{"one Han short source", "water", "水", true},
		{"one Han greeting", "hi", "嗨", true},
		{"han source exempt", "你好世界", "hello world", true},
		{"han source echo", "你好世界", "你好世界", true},
		{"kana with han source needs translation", "これは日本語です", "this is Japanese", false},
		{"kana short echo rejected", "これはテストです", "これはテストです", false},
		{"kana translation", "これはテストです", "这是一个测试", true},
		{"japanese echo rejected", "今日はとても暑いですね", "今日はとても暑いですね", false},
		{"japanese leftover hiragana rejected", "今日はとても暑いですね", "今天は很热", false},
		{"japanese translation", "今日はとても暑いですね", "今天非常热", true},
		{"katakana name allowed", "これはテストです", "这是测试（テスト）", true},
		{"long kana echo rejected", strings.Repeat("あ", 33), strings.Repeat("あ", 33), false},
		{"long kana accepts four han", strings.Repeat("あ", 33), strings.Repeat("汉", 4), true},
		{"long kana rejects three han", strings.Repeat("あ", 33), strings.Repeat("汉", 3), false},
		{"hangul short echo rejected", "안녕하세요", "안녕하세요", false},
		{"hangul leftover rejected", "안녕하세요", "안녕하세요 你好", false},
		{"long hangul echo rejected", strings.Repeat("한", 33), strings.Repeat("한", 33), false},
		{"hangul translation", strings.Repeat("한", 33), strings.Repeat("汉", 4), true},
		{"cyrillic short echo", "Привет", "Привет", true},
		{"long cyrillic echo rejected", strings.Repeat("д", 33), strings.Repeat("д", 33), false},
		{"cyrillic translation", strings.Repeat("д", 33), strings.Repeat("汉", 4), true},
		{"greek short echo", "Γεια", "Γεια", true},
		{"long greek echo rejected", strings.Repeat("α", 33), strings.Repeat("α", 33), false},
		{"greek translation", strings.Repeat("α", 33), strings.Repeat("汉", 4), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTranslation(tc.source, tc.output); got != tc.want {
				t.Fatalf("isTranslation(%q, %q) = %v, want %v", tc.source, tc.output, got, tc.want)
			}
		})
	}
}

func TestTranslateOutputValidationReasons(t *testing.T) {
	cases := []struct {
		name, source, response, reason string
	}{
		{"empty", "hello", "   ", "empty translation"},
		{"prompt echo", "hello", explicitTranslationPrompt + "你好", "prompt echo rejected"},
		{"too long", "hi", strings.Repeat("汉", 4001), "translation too long"},
		{"english echo", strings.Repeat("a", 33), strings.Repeat("a", 33), "translation not in Chinese"},
		{"japanese echo", "今日はとても暑いですね", "今日はとても暑いですね", "untranslated output"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeTranslationJSON(w, tc.response)
			}))
			defer server.Close()
			tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
			_, err := tr.chat(context.Background(), tc.source, false)
			var validation *outputValidationError
			if !errors.As(err, &validation) || validation.reason != tc.reason {
				t.Fatalf("chat error = %v, want %q", err, tc.reason)
			}
		})
	}
	// Output exactly at the 4000-rune floor is still accepted.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTranslationJSON(w, strings.Repeat("汉", 4000))
	}))
	defer server.Close()
	tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
	got, err := tr.chat(context.Background(), "hi", false)
	if err != nil || len([]rune(got)) != 4000 {
		t.Fatalf("4000-rune output: len=%d err=%v", len([]rune(got)), err)
	}
}

func TestTranslateURLEchoValidation(t *testing.T) {
	const url = "https://example.com/a?x=1"
	cases := []struct {
		name    string
		source  string
		reply   string
		want    string
		wantErr string
	}{
		{
			name: "url only echo", source: url, reply: urlPlaceholder(0),
			want: url,
		},
		{
			name: "url plus short prose echo", source: url + " xpost", reply: urlPlaceholder(0) + " xpost",
			want: url + " xpost",
		},
		{
			name: "url plus short prose translation", source: url + " xpost", reply: urlPlaceholder(0) + " 品牌",
			want: url + " 品牌",
		},
		{
			name: "url plus long prose echo rejected", source: url + " " + strings.Repeat("x", 33),
			reply:   urlPlaceholder(0) + " " + strings.Repeat("x", 33),
			wantErr: "translation not in Chinese",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				_, user := captureTranslationMessages(r)
				if strings.Contains(user, "https://example.com") {
					t.Errorf("provider request leaked url: %q", user)
				}
				writeTranslationJSON(w, tc.reply)
			}))
			defer server.Close()
			tr := New(Config{Base: server.URL, Key: "test", Model: "m", Timeout: time.Second, Client: server.Client()})
			if tc.wantErr != "" {
				_, err := tr.chat(context.Background(), tc.source, false)
				var validation *outputValidationError
				if !errors.As(err, &validation) || validation.reason != tc.wantErr {
					t.Fatalf("chat error = %v, want %q", err, tc.wantErr)
				}
				if calls != 1 {
					t.Fatalf("provider calls = %d, want 1", calls)
				}
				return
			}
			got, err := tr.Translate(context.Background(), tc.source)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("translation = %q, want %q", got, tc.want)
			}
		})
	}
}
