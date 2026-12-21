package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"xpost/internal/provider"
	"xpost/internal/textutil"
	"xpost/internal/trace"
)

const maxCache = 500

var errTranslationRevisionChanged = errors.New("translation revision changed")

type Config struct {
	Base    string
	Key     string
	Model   string
	Timeout time.Duration
	Client  *http.Client
	// Providers enables the provider/group fallback engine using hot-reloadable
	// snapshots. When nil, legacy Base/Key/Model settings remain the single
	// provider (TRANSLATE_* compatibility).
	Providers provider.ProviderStore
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
	cfg       Config
	mu        sync.Mutex
	cache     map[string]string
	pending   map[string]*call
	revision  uint64
	providers provider.ProviderStore
	// fixedSnapshot makes one-off chain tests independent of any ProviderStore
	// or production Translator cache/cooldown state.
	fixedSnapshot *provider.Snapshot
	engine        *providerEngine
	legacy        chainCandidate
}

type call struct {
	done     chan struct{}
	text     string
	err      error
	revision uint64
	cancel   context.CancelFunc
}

func New(cfg Config) *Translator {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 60 * time.Second}
	}
	t := &Translator{
		cfg: cfg, cache: make(map[string]string), pending: make(map[string]*call),
		providers: cfg.Providers, legacy: legacyChainCandidate(cfg),
	}
	var revision uint64
	if cfg.Providers != nil {
		if snap := cfg.Providers.Snapshot(); snap != nil {
			revision = snap.Revision()
		}
	}
	t.revision = revision
	t.engine = newProviderEngine(t, revision)
	return t
}

// Revision returns the provider configuration revision currently in effect.
// Reading it also drops stale translation cache/pending state when the stored
// provider snapshot changed.
func (t *Translator) Revision() uint64 {
	t.syncRevision()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.revision
}

// Metrics returns a snapshot of bounded translation fallback counters.
func (t *Translator) Metrics() TranslationMetrics {
	return t.engine.metricsSnapshot()
}

func (t *Translator) syncRevision() {
	if t.providers == nil {
		return
	}
	snap := t.providers.Snapshot()
	if snap == nil {
		return
	}
	revision := snap.Revision()
	t.mu.Lock()
	if revision == t.revision {
		t.mu.Unlock()
		return
	}
	stale := t.pending
	t.pending = make(map[string]*call)
	clear(t.cache)
	t.revision = revision
	t.mu.Unlock()
	for _, pending := range stale {
		if pending.cancel != nil {
			pending.cancel()
		}
	}
	t.engine.syncRevision(revision)
}

func (t *Translator) operationBudget(parent context.Context) time.Duration {
	timeout := t.cfg.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	budget := 2 * timeout
	if deadline, ok := parent.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < budget {
			budget = remaining
		}
	}
	if budget <= 0 {
		budget = time.Millisecond
	}
	return budget
}

func ShouldTranslate(text, lang string) bool {
	value := strings.TrimSpace(text)
	if value == "" {
		return false
	}
	// Mentions, hashtags, cashtags and links are metadata, not prose. A short
	// Chinese post that opens with an @handle must not look English, and a
	// post made only of metadata has nothing to translate. Numbers, emoji and
	// punctuation alone are not prose either.
	prose := strings.TrimSpace(stripMetadata(value))
	if !containsLetter(prose) {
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
	if !hasChunkProse(value) {
		// Numbers, emoji, punctuation, mentions and links translate to
		// themselves: display the source without calling a provider or caching.
		return value, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		t.syncRevision()
		t.mu.Lock()
		if cached, ok := t.cache[value]; ok {
			t.mu.Unlock()
			logging.Debug(ctx, "translate cache hit", "model", t.cfg.Model, "runes", len([]rune(cached)))
			return cached, nil
		}
		if pending, ok := t.pending[value]; ok {
			t.mu.Unlock()
			output, err := awaitTranslation(ctx, pending)
			if errors.Is(err, errTranslationRevisionChanged) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return "", ctxErr
				}
				continue
			}
			return output, err
		}
		current := &call{done: make(chan struct{}), revision: t.revision}
		opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.operationBudget(ctx))
		current.cancel = cancel
		t.pending[value] = current
		t.mu.Unlock()

		go t.runPendingTranslation(opCtx, value, current)
		output, err := awaitTranslation(ctx, current)
		if errors.Is(err, errTranslationRevisionChanged) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			continue
		}
		return output, err
	}
}

func awaitTranslation(ctx context.Context, current *call) (string, error) {
	select {
	case <-current.done:
		return current.text, current.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (t *Translator) runPendingTranslation(ctx context.Context, value string, current *call) {
	defer current.cancel()
	output, err := t.engine.translate(ctx, value)
	if err == nil {
		// Provider output has already had its URL placeholders restored. Space
		// CJK and Latin/digits here so stored and returned translations match
		// the rich/card/plain renderers regardless of the trigger entry point.
		output = textutil.SpaceCJK(output)
	}
	// Observe provider-store saves even when nobody has called Translate since;
	// an old-revision result must never be handed to waiters as current.
	t.syncRevision()
	t.mu.Lock()
	if t.revision != current.revision {
		current.text, current.err = "", errTranslationRevisionChanged
	} else {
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
	}
	if t.pending[value] == current {
		delete(t.pending, value)
	}
	close(current.done)
	t.mu.Unlock()
}

// retryableOutput reports validation failures where a second, more explicit
// attempt is likely to produce an actual translation.
func retryableOutput(err error) bool {
	message := err.Error()
	return strings.Contains(message, "not in Chinese") ||
		strings.Contains(message, "empty translation") ||
		strings.Contains(message, "prompt echo") ||
		strings.Contains(message, "untranslated") ||
		strings.Contains(message, "translation truncated") ||
		strings.Contains(message, "url placeholder")
}

const systemPrompt = "你是中文母语译者。把下面内容译成自然、口语化的简体中文：像真人说话，不照搬英文句式，不要翻译腔；保留产品名、数字和事实，不解释、不点评，也不添加原文没有的信息。只输出译文。"

const urlPlaceholderInstruction = "文中形如 [[XPOST_URL_0]] 的占位符代表链接，必须原样保留，不要翻译、改写或删除；不要翻译链接。"

const explicitTranslationPrompt = "把下面这段内容翻译成中文，只输出译文，不要解释：\n\n"

const explicitTranslationURLPrompt = "把下面这段内容翻译成中文，只输出译文，不要解释。" + urlPlaceholderInstruction + "\n\n"

// chat keeps the legacy single-provider helper for callers and tests that
// exercise the TRANSLATE_* configuration directly.
func (t *Translator) chat(parent context.Context, text string, explicit bool) (string, error) {
	ctx, cancel := context.WithTimeout(parent, t.cfg.Timeout)
	defer cancel()
	return t.chatProvider(ctx, t.legacy, text, explicit)
}

func (t *Translator) httpClient(entry chainCandidate) *http.Client {
	if entry.legacy {
		if t.cfg.Client != nil {
			return t.cfg.Client
		}
		return http.DefaultClient
	}
	allowPrivate := false
	if t.fixedSnapshot != nil {
		allowPrivate = t.fixedSnapshot.AllowPrivateBase()
	} else if t.providers != nil {
		if snap := t.providers.Snapshot(); snap != nil {
			allowPrivate = snap.AllowPrivateBase()
		}
	}
	if t.cfg.Client != nil {
		client := *t.cfg.Client
		client.Timeout = 0
		client.CheckRedirect = provider.CheckRedirect(allowPrivate)
		return &client
	}
	return &http.Client{CheckRedirect: provider.CheckRedirect(allowPrivate)}
}

func (t *Translator) chatProvider(ctx context.Context, entry chainCandidate, text string, explicit bool) (string, error) {
	p := entry.provider
	maskedText, urls := maskURLs(text)
	hasURLs := len(urls) > 0
	prompt := systemPrompt
	if hasURLs {
		prompt += urlPlaceholderInstruction
	}
	userContent := maskedText
	if explicit {
		userContent = explicitTranslationPrompt + maskedText
		if hasURLs {
			userContent = explicitTranslationURLPrompt + maskedText
		}
	}
	payload := map[string]any{
		"model": p.Model,
		"messages": []map[string]string{
			{"role": "system", "content": prompt},
			{"role": "user", "content": userContent},
		},
		"temperature": p.Temperature,
		"stream":      false,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", &invalidResponseError{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("authorization", "Bearer "+p.APIKey)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("Origin", "https://gemini.google.com")
	req.Header.Set("X-Origin", "https://gemini.google.com")
	resp, err := t.httpClient(entry).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &httpStatusError{status: resp.StatusCode, retryAfterHeader: resp.Header.Get("Retry-After")}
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
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", &invalidResponseError{}
	}
	if len(result.Choices) == 0 {
		return "", rejectTranslationOutput(ctx, validationCodeEmptyTranslation, "empty translation", text, "", len(urls))
	}
	choice := result.Choices[0]
	output := strings.TrimSpace(choice.Message.Content)
	if strings.EqualFold(strings.TrimSpace(choice.FinishReason), "length") {
		return "", rejectTranslationOutput(ctx, validationCodeOutputTruncated, "translation truncated", text, output, len(urls))
	}
	if output == "" {
		return "", rejectTranslationOutput(ctx, validationCodeEmptyTranslation, "empty translation", text, "", len(urls))
	}
	if responseHasFrameworkPrefix(text, output) {
		return "", rejectTranslationOutput(ctx, validationCodePromptEcho, "prompt echo rejected", text, output, len(urls))
	}
	restored, err := restoreURLs(output, urls)
	if err != nil {
		code := "url_placeholder"
		var validation *outputValidationError
		if errors.As(err, &validation) {
			code = validation.safeCode()
		}
		logOutputRejected(ctx, code, text, output, len(urls))
		return "", err
	}
	output = restored
	if responseLeaksPrompt(output) {
		return "", rejectTranslationOutput(ctx, validationCodePromptEcho, "prompt echo rejected", text, output, len(urls))
	}
	if len([]rune(output)) > maxInt(4000, len([]rune(text))*6) {
		return "", rejectTranslationOutput(ctx, validationCodeTooLong, "translation too long", text, output, len(urls))
	}
	// A translation shown next to its source must actually be in Chinese. The
	// upstream model sometimes echoes English back (or only annotates a term),
	// which produced a duplicate English block labelled 翻译.
	if validation := translationScriptError(text, output); validation != nil {
		return "", rejectTranslationOutput(ctx, validation.code, validation.reason, text, output, len(urls))
	}
	return output, nil
}

const promptEchoMinRunes = 12

var promptEchoSources = []string{
	systemPrompt,
	systemPrompt + urlPlaceholderInstruction,
	urlPlaceholderInstruction,
	explicitTranslationPrompt,
	explicitTranslationURLPrompt,
}

var promptEchoFragments = func() map[string]struct{} {
	fragments := make(map[string]struct{})
	for _, prompt := range promptEchoSources {
		runes := []rune(prompt)
		for start := 0; start+promptEchoMinRunes <= len(runes); start++ {
			fragments[string(runes[start:start+promptEchoMinRunes])] = struct{}{}
		}
	}
	return fragments
}()

// Short instruction fragments are shorter than promptEchoMinRunes but still
// unmistakable prompt leakage when they appear verbatim in the output.
var promptEchoShortFragments = []string{
	"只输出译文",
	"逐句对照",
}

type frameworkPrefix struct {
	text string
	lang string
}

// frameworkPrefixes classify provider commentary prefixes by the language of
// the label. "en-label" prefixes are bare translation labels such as
// "Translation:"; "en-here" prefixes are commentary wrappers such as
// "Here is the translation:"; "zh" prefixes are their Chinese equivalents.
var frameworkPrefixes = []frameworkPrefix{
	{"here is the translation", "en-here"},
	{"here's the translation", "en-here"},
	{"here is your translation", "en-here"},
	{"translation:", "en-label"},
	{"the translation is", "en-label"},
	{"译文：", "zh"},
	{"译文:", "zh"},
	{"翻译：", "zh"},
	{"翻译:", "zh"},
	{"以下是翻译", "zh"},
	{"以下是译文", "zh"},
	{"中文翻译：", "zh"},
	{"中文翻译:", "zh"},
}

// responseHasFrameworkPrefix rejects provider commentary that wraps the
// translation in a framework prefix such as "Translation:". The translator's
// target language is always Chinese, so:
//   - a Chinese label group (翻译：/译文：/以下是翻译) is allowed only when the
//     source itself starts with any framework prefix (the prefix is part of
//     the source text being translated);
//   - an English label group (Translation:/The translation is/Here is the
//     translation) is allowed only when the source starts with the exact same
//     English prefix.
//
// Unrelated wrappers still fail.
func responseHasFrameworkPrefix(source, output string) bool {
	outputPrefix := lookupFrameworkPrefix(output)
	if outputPrefix.lang == "" {
		return false
	}
	sourcePrefix := lookupFrameworkPrefix(source)
	if outputPrefix.lang == "zh" {
		return sourcePrefix.lang == ""
	}
	return sourcePrefix.text != outputPrefix.text
}

// frameworkPrefixWrappers are Markdown emphasis, code ticks and ASCII/CJK
// quotation marks that providers sometimes wrap around a commentary label.
const frameworkPrefixWrappers = "*_`\"'“”‘’「」『』"

// normalizeFrameworkPrefix strips surrounding whitespace and wrapper characters
// so labels such as "**Translation:**", "`翻译：`" or quoted source text are
// recognized by lookupFrameworkPrefix.
func normalizeFrameworkPrefix(value string) string {
	for {
		trimmed := strings.TrimSpace(value)
		trimmed = strings.TrimLeft(trimmed, frameworkPrefixWrappers)
		trimmed = strings.TrimRight(trimmed, frameworkPrefixWrappers)
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == value {
			return trimmed
		}
		value = trimmed
	}
}

func lookupFrameworkPrefix(value string) frameworkPrefix {
	lowered := strings.ToLower(normalizeFrameworkPrefix(value))
	for _, prefix := range frameworkPrefixes {
		if strings.HasPrefix(lowered, prefix.text) {
			return prefix
		}
	}
	return frameworkPrefix{}
}

// responseLeaksPrompt rejects output that contains a long verbatim fragment of
// the system or explicit retry prompt. It runs after URL placeholders are
// restored so a legitimate placeholder never looks like the prompt's own
// placeholder instruction.
func responseLeaksPrompt(output string) bool {
	for _, fragment := range promptEchoShortFragments {
		if strings.Contains(output, fragment) {
			return true
		}
	}
	runes := []rune(strings.TrimSpace(output))
	for start := 0; start+promptEchoMinRunes <= len(runes); start++ {
		if _, ok := promptEchoFragments[string(runes[start:start+promptEchoMinRunes])]; ok {
			return true
		}
	}
	return false
}

// rejectTranslationOutput records only fixed codes and sizes, never the source,
// output or URL text, then returns the validation error unchanged.
func rejectTranslationOutput(ctx context.Context, code, reason, source, output string, urls int) error {
	logOutputRejected(ctx, code, source, output, urls)
	return &outputValidationError{reason: reason, code: code}
}

func logOutputRejected(ctx context.Context, code, source, output string, urls int) {
	sourceRunes := len([]rune(source))
	outputRunes := len([]rune(output))
	han := hanCount(output)
	needHan := translationNeedHan(source)
	trace.Log(ctx, "translate", "output_rejected code=%s source_runes=%d output_runes=%d han=%d need_han=%d urls=%d",
		code, sourceRunes, outputRunes, han, needHan, urls)
	logging.Warn(ctx, "translate output rejected",
		"code", code,
		"source_runes", sourceRunes,
		"output_runes", outputRunes,
		"han", han,
		"need_han", needHan,
		"urls", urls,
	)
}

// isTranslation rejects outputs that are not a Chinese rendering of the source.
func isTranslation(source, output string) bool {
	return translationScriptError(source, output) == nil
}

// translationScriptError classifies why an output is not a Chinese rendering.
// Japanese and Korean sources are not exempt: an exact echo or leftover
// hiragana/hangul means the model did not translate, while katakana names may
// survive a Chinese rendering.
func translationScriptError(source, output string) *outputValidationError {
	sourceProse := strings.TrimSpace(stripMetadata(source))
	outputProse := strings.TrimSpace(stripMetadata(output))
	_, kana, hangul, _ := scriptCounts(sourceProse)
	if kana > 0 || hangul > 0 {
		if sourceProse == outputProse ||
			containsHiragana(outputProse) || containsHangul(outputProse) {
			return &outputValidationError{reason: "untranslated output", code: validationCodeUntranslated}
		}
	}
	if shortUnchangedEcho(source, output) {
		return nil
	}
	// A single-character source has no translation to validate (see below).
	if len([]rune(sourceProse)) > 1 && untranslatedStopWords(sourceProse, outputProse) {
		return &outputValidationError{reason: "untranslated output", code: validationCodeUntranslated}
	}
	need := translationNeedHan(source)
	if need == 0 {
		return nil
	}
	if hanCount(output) < need {
		return &outputValidationError{reason: "translation not in Chinese", code: validationCodeNotChinese}
	}
	if untranslatedContentWords(sourceProse, outputProse) {
		return &outputValidationError{reason: "untranslated output", code: validationCodeUntranslated}
	}
	return nil
}

// englishStopWords are English function words whose survival in the output
// proves the source was not translated, regardless of how many Han characters
// the output contains.
var englishStopWords = map[string]struct{}{
	"and": {}, "for": {}, "with": {}, "of": {}, "to": {}, "in": {}, "on": {},
	"at": {}, "by": {}, "from": {}, "as": {}, "the": {}, "a": {}, "an": {},
	"is": {}, "are": {}, "was": {}, "were": {}, "be": {}, "been": {},
	"that": {}, "this": {}, "these": {}, "those": {}, "or": {}, "but": {},
	"not": {}, "it": {}, "its": {}, "their": {}, "you": {}, "your": {},
	"we": {}, "our": {},
}

// untranslatedContentWords rejects an output that leaves the source's English
// function words (for example "for" or "and") in place: retaining at least 80%
// of them is proof of untranslated residue even when the output contains
// plenty of Han characters. Such words are matched as independent Latin runs
// so residue glued to Chinese (新模型for开发者) is still seen.
//
// Otherwise it rejects only when at least 80% of ordinary lowercase content
// words survive AND the output has fewer Han characters than an eighth of the
// source's letters (floor one). Capitalized names, camelCase brands
// (iPhone/macOS/iOS/eBay), all-caps acronyms and tokens with digits are
// proper-name candidates and are excluded. Sources without content words use
// the same total-letter threshold.
func untranslatedContentWords(sourceProse, outputProse string) bool {
	overallNeed := letterCount(sourceProse) / 8
	if overallNeed < 1 {
		overallNeed = 1
	}
	outputWords := latinWords(outputProse)
	content := contentWords(sourceProse)
	if len(content) == 0 {
		return hanCount(outputProse) < overallNeed
	}
	matched := 0
	for word := range content {
		if _, ok := outputWords[word]; ok {
			matched++
		}
	}
	if matched*5 < len(content)*4 {
		return false
	}
	return hanCount(outputProse) < overallNeed
}

// untranslatedStopWords rejects an output that keeps the source's lowercase
// English function words (for example "for" or "and"): retaining at least 80%
// of them is proof of untranslated residue regardless of how many Han
// characters the output contains. Matching uses independent Latin runs, so
// residue glued to Chinese (新模型for开发者) is still seen.
func untranslatedStopWords(sourceProse, outputProse string) bool {
	stopWords := make(map[string]struct{})
	for _, token := range contentTokenPattern.FindAllString(sourceProse, -1) {
		if !contentWordToken(token) {
			continue
		}
		lowered := strings.ToLower(token)
		if _, ok := englishStopWords[lowered]; ok {
			stopWords[lowered] = struct{}{}
		}
	}
	if len(stopWords) == 0 {
		return false
	}
	outputWords := latinWords(outputProse)
	retained := 0
	for word := range stopWords {
		if _, ok := outputWords[word]; ok {
			retained++
		}
	}
	return retained*5 >= len(stopWords)*4
}

// latinWords collects the contiguous Latin runs of value in lowercase.
func latinWords(value string) map[string]struct{} {
	words := make(map[string]struct{})
	for _, word := range latinWordPattern.FindAllString(strings.ToLower(value), -1) {
		words[word] = struct{}{}
	}
	return words
}

// contentWords collects the lowercase non-proper-name words of prose.
func contentWords(prose string) map[string]struct{} {
	content := make(map[string]struct{})
	for _, token := range contentTokenPattern.FindAllString(prose, -1) {
		if !contentWordToken(token) {
			continue
		}
		content[strings.ToLower(token)] = struct{}{}
	}
	return content
}

func contentWordToken(token string) bool {
	hasLetter := false
	for _, r := range token {
		if unicode.IsDigit(r) || !unicode.IsLetter(r) {
			return false
		}
		if unicode.Is(unicode.Han, r) {
			return false
		}
		hasLetter = true
	}
	if !hasLetter {
		return false
	}
	if properNameToken(token) {
		return false
	}
	if !isLatinLetters(token) {
		for _, r := range token {
			if unicode.IsUpper(r) {
				return false
			}
			break
		}
	}
	return true
}

func isLatinLetters(token string) bool {
	if token == "" {
		return false
	}
	for _, r := range token {
		if !unicode.IsLetter(r) || !unicode.Is(unicode.Latin, r) {
			return false
		}
	}
	return true
}

func containsHiragana(value string) bool {
	for _, r := range value {
		if unicode.Is(unicode.Hiragana, r) {
			return true
		}
	}
	return false
}

func containsHangul(value string) bool {
	for _, r := range value {
		if unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

// shortUnchangedEcho accepts an exact provider echo for short brand/proper-noun
// snippets only; long English posts still need Han characters, and Japanese or
// Korean echoes are never accepted.
func shortUnchangedEcho(source, output string) bool {
	han, kana, hangul, _ := scriptCounts(stripMetadata(source))
	if han > 0 || kana > 0 || hangul > 0 {
		return false
	}
	prose := urlPlaceholderPattern.ReplaceAllString(source, " ")
	prose = stripURLs(prose)
	trimmed := strings.TrimSpace(prose)
	sourceLength := len([]rune(trimmed))
	if sourceLength < 2 || sourceLength > 32 || !containsLetter(trimmed) {
		return false
	}
	return strings.TrimSpace(output) == strings.TrimSpace(source)
}

// translationNeedHan returns the Han characters a translation must contain, or
// zero when the source needs no script validation. Pure Han sources stay
// exempt; kana/hangul sources and other scripts are measured by their
// translatable prose with obvious proper-name tokens excluded.
func translationNeedHan(source string) int {
	// Links dominate short posts ("OpenMouse Desktop 1.0.0 is out!\n\nhttps://…")
	// and mentions are metadata: measure the translatable prose only.
	prose := urlPlaceholderPattern.ReplaceAllString(source, " ")
	prose = strings.TrimSpace(stripMetadata(prose))
	if prose == "" {
		return 0
	}
	// Numbers, emoji, punctuation and symbols translate to themselves.
	if !containsLetter(prose) {
		return 0
	}
	han, kana, hangul, _ := scriptCounts(prose)
	if han > 0 && kana == 0 && hangul == 0 {
		return 0
	}
	// A single character has no translation to validate; the provider may
	// legitimately return it unchanged.
	if len([]rune(prose)) == 1 {
		return 0
	}
	// Chinese is far denser than English, so a good translation runs about a
	// third of the source length. Demand at least an eighth of the translatable
	// content in Han characters, with a floor of one so short words like
	// "water" → "水" pass: enough to reject an English echo or a single bracket
	// annotation, loose enough to accept a short idiomatic rendering.
	need := translatableContentLength(prose) / 8
	if need < 1 {
		need = 1
	}
	return need
}

var contentTokenPattern = regexp.MustCompile(`[\p{L}\p{N}]+`)

// latinWordPattern extracts contiguous Latin letter runs from the output so a
// word touching Han characters (模型for开发者) is still collected.
var latinWordPattern = regexp.MustCompile(`\p{Latin}+`)

// translatableContentLength counts the prose runes left after removing
// obvious proper-name tokens, so brand lists like "Claude Opus, GPT-5, Gemini
// Pro, Grok and Llama" only need Han for the connective words.
func translatableContentLength(prose string) int {
	matches := contentTokenPattern.FindAllStringIndex(prose, -1)
	kept := prose
	if len(matches) > 0 {
		var out strings.Builder
		out.Grow(len(prose))
		last := 0
		for _, match := range matches {
			if !properNameToken(prose[match[0]:match[1]]) {
				continue
			}
			out.WriteString(prose[last:match[0]])
			last = match[1]
		}
		if last > 0 {
			out.WriteString(prose[last:])
			kept = out.String()
		}
	}
	kept = strings.TrimSpace(kept)
	// When every content token looks like a proper name (for example a
	// capitalized English sentence), nothing translatable remains. Fall back to
	// the full letter count so a single bracket annotation cannot pass as a
	// translation.
	if !containsLetter(kept) {
		return letterCount(prose)
	}
	return len([]rune(kept))
}

func letterCount(value string) int {
	count := 0
	for _, r := range value {
		if unicode.IsLetter(r) {
			count++
		}
	}
	return count
}

// properNameToken reports whether a Latin token is an obvious proper name:
// capitalized, camelCase with an internal capital (iPhone, macOS, iOS, eBay),
// all uppercase, or containing digits (for example GPT-5).
func properNameToken(token string) bool {
	hasLatin := false
	hasDigit := false
	allUpper := true
	hasInnerUpper := false
	for _, r := range token {
		if unicode.IsDigit(r) {
			hasDigit = true
		}
		if unicode.IsLetter(r) {
			if unicode.Is(unicode.Latin, r) {
				if hasLatin && unicode.IsUpper(r) {
					hasInnerUpper = true
				}
				hasLatin = true
			}
			if !unicode.IsUpper(r) {
				allUpper = false
			}
		}
	}
	if !hasLatin {
		return false
	}
	if hasDigit || allUpper || hasInnerUpper {
		return true
	}
	for _, r := range token {
		return unicode.IsUpper(r)
	}
	return false
}

func containsLetter(value string) bool {
	for _, r := range value {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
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

// metadataPattern matches non-prose tokens that should not influence the
// source script: @mentions, #hashtags and $cashtags. URLs are detected with
// textutil.SplitURLs so boundary punctuation is not swallowed.
var metadataPattern = regexp.MustCompile(`@[A-Za-z0-9_]+|#[\p{L}\p{N}_]+|\$[A-Za-z][A-Za-z0-9_.]*`)

func stripMetadata(value string) string {
	return metadataPattern.ReplaceAllString(stripURLs(value), " ")
}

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
