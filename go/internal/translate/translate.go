package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"

	"strings"
	"sync"
	"time"
	"unicode"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

const maxCache = 500

type Config struct {
	Base    string
	Key     string
	Model   string
	Timeout time.Duration
	Client  *http.Client
}

func ConfigFromEnv() Config {
	return Config{
		Base:    env("TRANSLATE_BASE", "https://index-translate.bilibili.com/v1"),
		Key:     env("TRANSLATE_KEY", "sk-index"),
		Model:   env("TRANSLATE_MODEL", "Index-Translate-35B-A3B"),
		Timeout: durationEnv("TRANSLATE_TIMEOUT", 45*time.Second),
		Client:  &http.Client{Timeout: 60 * time.Second},
	}
}

type Translator struct {
	cfg     Config
	mu      sync.Mutex
	cache   map[string]string
	pending map[string]*call
}

type call struct {
	done chan struct{}
	text string
	err  error
}

func New(cfg Config) *Translator {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 60 * time.Second}
	}
	return &Translator{cfg: cfg, cache: make(map[string]string), pending: make(map[string]*call)}
}

func ShouldTranslate(text, lang string) bool {
	value := strings.TrimSpace(text)
	if value == "" {
		return false
	}
	// Mentions, hashtags, cashtags and links are metadata, not prose. A short
	// Chinese post that opens with an @handle must not look English, and a
	// post made only of metadata has nothing to translate.
	prose := strings.TrimSpace(metadataPattern.ReplaceAllString(value, " "))
	if prose == "" {
		return false
	}
	han, kana, hangul, latin := scriptCounts(prose)
	// Kana and Hangul are decisive: Japanese and Korean posts need a Chinese
	// rendering even when X attached a generic or wrong language code.
	if kana > 0 || hangul > 0 {
		return true
	}
	// X's lang field is only a hint. A Chinese post that opens with "adhd"
	// was tagged "ja" by upstream and still reached the translator. Judge the
	// script instead: when Han characters dominate the prose, the source is
	// already Chinese and there is nothing to translate.
	if han > 0 {
		return han*3 < han+latin
	}
	// No Han characters: Latin/other scripts need translation. The language
	// hint is intentionally not enough to suppress a foreign post.
	return true
}

// scriptCounts measures the scripts that decide whether a post is already
// Chinese. Han is counted separately from Latin so a short Chinese sentence
// that contains an English product name still reads as Chinese.
func scriptCounts(value string) (han, kana, hangul, latin int) {
	for _, char := range value {
		switch {
		case unicode.Is(unicode.Han, char):
			han++
		case unicode.Is(unicode.Hiragana, char), unicode.Is(unicode.Katakana, char):
			kana++
		case unicode.Is(unicode.Hangul, char):
			hangul++
		case unicode.Is(unicode.Latin, char):
			latin++
		}
	}
	return han, kana, hangul, latin
}

func (t *Translator) Translate(ctx context.Context, text string) (string, error) {
	value := strings.TrimSpace(text)
	if value == "" {
		return "", nil
	}
	t.mu.Lock()
	if cached, ok := t.cache[value]; ok {
		t.mu.Unlock()
		logging.Debug(ctx, "translate cache hit", "model", t.cfg.Model, "runes", len([]rune(cached)))
		return cached, nil
	}
	if pending, ok := t.pending[value]; ok {
		t.mu.Unlock()
		return awaitTranslation(ctx, pending)
	}
	current := &call{done: make(chan struct{})}
	t.pending[value] = current
	t.mu.Unlock()

	go t.runPendingTranslation(ctx, value, current)
	return awaitTranslation(ctx, current)
}

func awaitTranslation(ctx context.Context, current *call) (string, error) {
	select {
	case <-current.done:
		return current.text, current.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (t *Translator) operationTimeout() time.Duration {
	timeout := t.cfg.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	// One validation retry may follow the first attempt; each HTTP attempt is
	// itself bounded by cfg.Timeout inside chat.
	return 2 * timeout
}

func (t *Translator) runPendingTranslation(parent context.Context, value string, current *call) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), t.operationTimeout())
	defer cancel()
	output, err := t.call(ctx, value)
	t.mu.Lock()
	if err == nil {
		if len(t.cache) >= maxCache {
			for key := range t.cache {
				delete(t.cache, key)
				break
			}
		}
		t.cache[value] = output
	}
	current.text, current.err = output, err
	if t.pending[value] == current {
		delete(t.pending, value)
	}
	close(current.done)
	t.mu.Unlock()
}

func (t *Translator) call(parent context.Context, text string) (string, error) {
	started := time.Now()
	output, err := t.chat(parent, text, false)
	if err == nil {
		logging.Debug(parent, "translate ok", "model", t.cfg.Model, "attempt", "first",
			"runes", len([]rune(output)), "duration_ms", time.Since(started).Milliseconds())
		return output, nil
	}
	if !retryableOutput(err) {
		logging.Warn(parent, "translate failed", "model", t.cfg.Model, "attempt", "first",
			"reason", err.Error(), "duration_ms", time.Since(started).Milliseconds())
		return "", err
	}
	logging.Debug(parent, "translate rejected", "model", t.cfg.Model, "attempt", "first",
		"reason", err.Error(), "duration_ms", time.Since(started).Milliseconds())
	// The 2B model occasionally answers a short post with commentary, or echoes
	// English back. One explicit retry recovers most of those without looping.
	started = time.Now()
	output, err = t.chat(parent, text, true)
	if err != nil {
		logging.Warn(parent, "translate failed", "model", t.cfg.Model, "attempt", "retry",
			"reason", err.Error(), "duration_ms", time.Since(started).Milliseconds())
		return "", err
	}
	logging.Debug(parent, "translate ok", "model", t.cfg.Model, "attempt", "retry",
		"runes", len([]rune(output)), "duration_ms", time.Since(started).Milliseconds())
	return output, nil
}

// retryableOutput reports validation failures where a second, more explicit
// attempt is likely to produce an actual translation.
func retryableOutput(err error) bool {
	message := err.Error()
	return strings.Contains(message, "not in Chinese") ||
		strings.Contains(message, "empty translation") ||
		strings.Contains(message, "prompt echo")
}

func (t *Translator) chat(parent context.Context, text string, explicit bool) (string, error) {
	ctx, cancel := context.WithTimeout(parent, t.cfg.Timeout)
	defer cancel()
	userContent := text
	if explicit {
		userContent = "把下面这段内容翻译成中文，只输出译文，不要解释：\n\n" + text
	}
	payload := map[string]any{
		"model": t.cfg.Model,
		"messages": []map[string]string{
			{"role": "system", "content": "你是中文母语译者。把下面内容译成自然、口语化的简体中文：像真人说话，不照搬英文句式，不要翻译腔；保留产品名、数字和事实，不解释、不点评，也不添加原文没有的信息。只输出译文。"},
			{"role": "user", "content": userContent},
		},
		"temperature": 0.4,
		"stream":      false,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(t.cfg.Base, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("authorization", "Bearer "+t.cfg.Key)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("Origin", "https://gemini.google.com")
	req.Header.Set("X-Origin", "https://gemini.google.com")
	resp, err := t.cfg.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("translate HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", err
	}
	if len(result.Choices) == 0 {
		return "", errors.New("empty translation")
	}
	output := strings.TrimSpace(result.Choices[0].Message.Content)
	if output == "" {
		return "", errors.New("empty translation")
	}
	if strings.Contains(output, "翻译引擎") || strings.Contains(output, "只输出译文") || strings.Contains(output, "逐句对照") {
		return "", errors.New("prompt echo rejected")
	}
	if len([]rune(output)) > maxInt(4000, len([]rune(text))*6) {
		return "", errors.New("translation too long")
	}
	// A translation shown next to its source must actually be in Chinese. The
	// upstream model sometimes echoes English back (or only annotates a term),
	// which produced a duplicate English block labelled 翻译.
	if !isTranslation(text, output) {
		// The model's rejected output is post text: the store keeps it, stdout must not.
		trace.LogPrivate(ctx, "translate", "rejected non-Chinese output runes=%d: %.80q", len([]rune(output)), output)
		return "", errors.New("translation not in Chinese")
	}
	return output, nil
}

// isTranslation rejects outputs that are not a Chinese rendering of the source.
// CJK sources are exempt: Japanese and Korean posts may legitimately translate
// into Chinese that keeps kana or hangul names.
func isTranslation(source, output string) bool {
	if hanCount(source) > 0 {
		return true
	}
	// Links dominate short posts ("OpenMouse Desktop 1.0.0 is out!\n\nhttps://…")
	// and used to inflate the requirement past the Han characters of a correct
	// translation, which then got rejected as an English echo. Measure the
	// prose only.
	prose := linkPattern.ReplaceAllString(source, " ")
	sourceLength := len([]rune(strings.TrimSpace(prose)))
	if sourceLength == 0 {
		return true
	}
	// Chinese is far denser than English, so a good translation runs about a
	// third of the source length. Demand at least an eighth in Han characters:
	// enough to reject an English echo or a single bracket annotation, loose
	// enough to accept a short idiomatic rendering.
	need := sourceLength / 8
	if need < 2 {
		need = 2
	}
	return hanCount(output) >= need
}

func hanCount(value string) int {
	count := 0
	for _, r := range value {
		if unicode.Is(unicode.Han, r) {
			count++
		}
	}
	return count
}

var linkPattern = regexp.MustCompile(`https?://\S+`)

// metadataPattern matches non-prose tokens that should not influence the
// source script: URLs, @mentions, #hashtags and $cashtags.
var metadataPattern = regexp.MustCompile(`https?://\S+|@[A-Za-z0-9_]+|#[\p{L}\p{N}_]+|\$[A-Za-z][A-Za-z0-9_.]*`)

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if milliseconds, err := strconv.Atoi(raw); err == nil {
		return time.Duration(milliseconds) * time.Millisecond
	}
	if duration, err := time.ParseDuration(raw); err == nil {
		return duration
	}
	return fallback
}

var _ = unicode.IsLetter
