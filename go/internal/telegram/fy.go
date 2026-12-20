package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"xpost/internal/logging"
	"xpost/internal/rich"
	"xpost/internal/trace"
)

const (
	defaultTextTranslatePerMin = 6
	textTranslateWindow        = time.Minute
	textTranslateLimiterUsers  = 4096

	textTranslateUsage         = "用法：@bot fy 待翻译文本"
	textTranslateTooLong       = "文本超过 Telegram inline 256 字符上限，请缩短后重试。"
	textTranslateRateLimited   = "翻译请求过于频繁，请稍后再试。"
	textTranslateFailed        = "翻译失败，请稍后重试。"
	textTranslateNeedsYourText = "翻译为中文"
	textTranslateDescription   = "发送后自动翻译为中文"
)

var (
	textTranslateQueryPattern = regexp.MustCompile(`(?i)^fy(?:\s+|$)`)
	// Candidates embed the trace id and a short source hash:
	// xpost-t<trace>.<hash> (or xpost-t.<hash> without a trace). The hash
	// binds chosen queries to the original text without copying that text
	// into the result id.
	textTranslateResultPattern = regexp.MustCompile(`^xpost-t(?:([0-9A-HJKMNP-TV-Z]{8}))?\.([0-9a-f]{8})$`)
)

// parseTextTranslateQuery recognizes the explicit `fy` command without
// collapsing internal whitespace. Only outer whitespace around the source is
// removed; newlines and repeated spaces survive for the translator.
func parseTextTranslateQuery(raw string) (string, bool) {
	if !textTranslateQueryPattern.MatchString(raw) {
		return "", false
	}
	return strings.TrimSpace(raw[2:]), true
}

func textTranslateHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:4])
}

func textTranslateResultID(traceID, hash string) string {
	if validTraceID(traceID) {
		return "xpost-t" + traceID + "." + hash
	}
	return "xpost-t." + hash
}

// IsTextTranslateChosen reports whether a chosen_inline_result belongs to the
// text translation lane. The webhook router calls this before picking a queue,
// and handleChosen uses the same predicate to dispatch.
func IsTextTranslateChosen(chosen map[string]any) bool {
	if chosen == nil {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(text(chosen["result_id"])), "xpost-t") {
		return true
	}
	_, ok := parseTextTranslateQuery(text(chosen["query"]))
	return ok
}

// textTranslateTarget validates a chosen result's id/hash/query boundary and
// returns the inlineTarget fields needed for trace resolution.
func textTranslateTarget(chosen map[string]any, resultID string) (inlineTarget, bool) {
	resultID = strings.TrimSpace(resultID)
	var traceID, declaredHash string
	match := textTranslateResultPattern.FindStringSubmatch(resultID)
	if match == nil {
		return inlineTarget{}, false
	}
	traceID, declaredHash = match[1], match[2]
	rawQuery := text(chosen["query"])
	if len([]rune(rawQuery)) >= maxInlineQuery {
		return inlineTarget{}, false
	}
	source, matched := parseTextTranslateQuery(rawQuery)
	if !matched || source == "" {
		return inlineTarget{}, false
	}
	hash := textTranslateHash(source)
	if declaredHash != hash {
		return inlineTarget{}, false
	}
	return inlineTarget{kind: "text", id: hash, trace: traceID, textSource: source}, true
}

func textTranslateHintResult(id, title, description, body string) map[string]any {
	return map[string]any{
		"type":        "article",
		"id":          id,
		"title":       title,
		"description": description,
		"input_message_content": map[string]any{
			"message_text":         body,
			"link_preview_options": map[string]any{"is_disabled": true},
		},
	}
}

func updateUserKey(object map[string]any) string {
	if from, _ := object["from"].(map[string]any); from != nil {
		if id := botID(from["id"]); id != "" {
			return id
		}
	}
	return "anonymous"
}

// textTranslateLimiter is a bounded per-user sliding-window counter. Inline
// previews only peek at it; a chosen result consumes a slot before calling the
// Provider. Typing an inline query produces many events, so charging previews
// would exhaust the allowance before the user could choose one.
type textTranslateLimiter struct {
	mu       sync.Mutex
	limit    int
	window   time.Duration
	maxUsers int
	now      func() time.Time
	hits     map[string][]time.Time
}

func newTextTranslateLimiter(limit int) *textTranslateLimiter {
	if limit <= 0 {
		limit = defaultTextTranslatePerMin
	}
	return &textTranslateLimiter{
		limit: limit, window: textTranslateWindow, maxUsers: textTranslateLimiterUsers,
		now: time.Now, hits: map[string][]time.Time{},
	}
}

func (l *textTranslateLimiter) pruneLocked(key string, now time.Time) {
	hits, ok := l.hits[key]
	if !ok {
		return
	}
	cutoff := now.Add(-l.window)
	kept := hits[:0]
	for _, at := range hits {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	if len(kept) == 0 {
		delete(l.hits, key)
	} else {
		l.hits[key] = kept
	}
}

func (l *textTranslateLimiter) Allowed(key string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.pruneLocked(key, now)
	return len(l.hits[key]) < l.limit
}

func (l *textTranslateLimiter) Allow(key string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.pruneLocked(key, now)
	if len(l.hits[key]) >= l.limit {
		return false
	}
	if _, exists := l.hits[key]; !exists && len(l.hits) >= l.maxUsers {
		cutoff := now.Add(-l.window)
		for candidate, hits := range l.hits {
			if len(hits) == 0 || !hits[len(hits)-1].After(cutoff) {
				delete(l.hits, candidate)
			}
		}
		if len(l.hits) >= l.maxUsers {
			for candidate := range l.hits {
				delete(l.hits, candidate)
				break
			}
		}
	}
	l.hits[key] = append(l.hits[key], now)
	return true
}

func (h *Handler) answerTextTranslateInline(ctx context.Context, inline map[string]any, queryID, rawQuery, source string) error {
	if queryID == "" {
		return h.answerInline(ctx, queryID, []any{})
	}
	if len([]rune(rawQuery)) >= maxInlineQuery {
		return h.answerInline(ctx, queryID, []any{
			textTranslateHintResult("xpost-t-truncated", textTranslateNeedsYourText, textTranslateTooLong, textTranslateTooLong),
		})
	}
	if source == "" {
		return h.answerInline(ctx, queryID, []any{
			textTranslateHintResult("xpost-t-usage", textTranslateUsage, textTranslateDescription, textTranslateUsage),
		})
	}
	if !h.fyLimiter.Allowed(updateUserKey(inline)) {
		trace.Log(ctx, "fy", "inline rate limited")
		return h.answerInline(ctx, queryID, []any{
			textTranslateHintResult("xpost-t-limited", textTranslateNeedsYourText, textTranslateRateLimited, textTranslateRateLimited),
		})
	}

	inlineTrace := trace.ID(ctx)
	hash := textTranslateHash(source)
	h.bindTrace(ctx, inlineTarget{kind: "text", id: hash, trace: inlineTrace})
	message := progressHTML(styleFor(hash), 0.12, "", inlineTrace)
	result := map[string]any{
		"type":                  "article",
		"id":                    textTranslateResultID(inlineTrace, hash),
		"title":                 textTranslateNeedsYourText,
		"description":           textTranslateDescription,
		"input_message_content": map[string]any{"rich_message": map[string]any{"html": message}},
		// Transport-only keyboard: chosen_inline_result only carries an
		// inline_message_id when the message has one. The first content edit
		// clears it together with the placeholder.
		"reply_markup": map[string]any{
			"inline_keyboard": [][]map[string]string{{{
				"text": "翻译中…", "callback_data": "fy:noop",
			}}},
		},
	}
	trace.Log(ctx, "inline", "answered kind=text runes=%d", len([]rune(source)))
	started := time.Now()
	err := h.answerInline(ctx, queryID, []any{result})
	logging.Info(ctx, "inline answered", "kind", "text", "bytes", len(message),
		"progress", strings.Contains(message, "%"), "duration_ms", time.Since(started).Milliseconds(), "ok", err == nil)
	if err != nil {
		logging.Warn(ctx, "inline answer failed", "kind", "text")
		trace.Log(ctx, "inline-error", "telegram request failed")
	}
	return err
}

func (h *Handler) handleChosenTextTranslate(ctx context.Context, chosen map[string]any, inlineMessageID string) error {
	target, ok := textTranslateTarget(chosen, text(chosen["result_id"]))
	if !ok {
		trace.Log(ctx, "fy", "chosen ignored invalid result")
		return nil
	}
	key := "fy:" + inlineMessageID
	if !h.begin(key) {
		trace.Log(ctx, "fy", "duplicate chosen suppressed")
		return nil
	}
	delivered := false
	defer func() { h.end(key, delivered) }()

	ctx, _, _ = h.resolveTrace(ctx, target.trace, inlineTarget{kind: "text", id: target.id}, "", inlineMessageID)
	ctx, traceID := h.ensureTrace(ctx)

	if !h.fyLimiter.Allow(updateUserKey(chosen)) {
		trace.Log(ctx, "fy", "chosen rate limited")
		err := h.editTextTranslateFailure(ctx, inlineMessageID, textTranslateRateLimited, traceID)
		delivered = err == nil || isNotModified(err)
		return err
	}
	if h.svc == nil || h.svc.Translator() == nil {
		trace.Log(ctx, "fy", "translator unavailable")
		err := h.editTextTranslateFailure(ctx, inlineMessageID, textTranslateFailed, traceID)
		delivered = err == nil || isNotModified(err)
		return err
	}

	runner := h.newProgress(ctx, styleFor(target.id), "", traceID, func(value string) error {
		editCtx, cancel := context.WithTimeout(ctx, progressEditTimeout)
		defer cancel()
		return h.editInlineRich(editCtx, inlineMessageID, value)
	})
	runner.set(0.5)
	trace.Log(ctx, "fy", "translate started runes=%d", len([]rune(target.textSource)))
	translated, translateErr := func() (string, error) {
		defer runner.stop()
		return h.svc.Translator().Translate(ctx, target.textSource)
	}()
	if translateErr != nil || strings.TrimSpace(translated) == "" {
		trace.Log(ctx, "fy", "translate failed")
		logging.Warn(ctx, "text translate failed")
		err := h.editTextTranslateFailure(ctx, inlineMessageID, textTranslateFailed, traceID)
		delivered = err == nil || isNotModified(err)
		return err
	}

	richDocument := rich.BuildTextTranslation(target.textSource, translated)
	if len(richDocument) > maxRichBytes || len([]rune(richDocument)) > maxRichChars {
		trace.Log(ctx, "fy", "rich output over budget")
		richDocument = ""
	}
	plain := rich.BuildTextTranslationPlain(target.textSource, translated)
	editErr := h.editTextTranslateFinal(ctx, inlineMessageID, richDocument, plain)
	delivered = editErr == nil || isNotModified(editErr)
	if editErr != nil {
		trace.Log(ctx, "fy", "edit failed")
		logging.Warn(ctx, "text translate edit failed")
		return editErr
	}
	trace.Log(ctx, "fy", "delivered")
	return nil
}

func waitTextTranslate(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func isTextTranslateRichFallback(err error) bool {
	if err == nil {
		return false
	}
	var api *apiError
	if errors.As(err, &api) && api.status == http.StatusBadRequest {
		return true
	}
	return isRichRetryable(err)
}

// editTextTranslateFinal replaces the placeholder with the rich document or
// falls back to plain text when Telegram rejects the rich shape. Every path
// clears the temporary keyboard.
func (h *Handler) editTextTranslateFinal(ctx context.Context, inlineMessageID, richDocument, plain string) error {
	if richDocument != "" {
		err := h.editInlineRich(ctx, inlineMessageID, richDocument)
		if err == nil || isNotModified(err) {
			return nil
		}
		if wait, limited := rateLimitWait(err); limited {
			if !waitTextTranslate(ctx, wait) {
				return err
			}
			err = h.editInlineRich(ctx, inlineMessageID, richDocument)
			if err == nil || isNotModified(err) {
				return nil
			}
			if _, stillLimited := rateLimitWait(err); stillLimited {
				return err
			}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if !isTextTranslateRichFallback(err) {
			return err
		}
		trace.Log(ctx, "fy", "rich rejected, falling back to text")
	}
	err := h.editInlineText(ctx, inlineMessageID, plain)
	if err == nil || isNotModified(err) {
		return nil
	}
	if wait, limited := rateLimitWait(err); limited && waitTextTranslate(ctx, wait) {
		err = h.editInlineText(ctx, inlineMessageID, plain)
		if err == nil || isNotModified(err) {
			return nil
		}
	}
	return err
}

func (h *Handler) editInlineText(ctx context.Context, inlineMessageID, message string) error {
	return h.request(ctx, "editMessageText", map[string]any{
		"inline_message_id":    inlineMessageID,
		"text":                 message,
		"link_preview_options": map[string]any{"is_disabled": true},
		"reply_markup":         emptyMarkup(),
	})
}

func (h *Handler) editTextTranslateFailure(ctx context.Context, inlineMessageID, message, traceID string) error {
	timeout := h.cfg.FailureReserve
	if timeout <= 0 {
		timeout = failureSendTimeout
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	richDocument := "<p>❌ " + html.EscapeString(message) + "</p>" + progressFooter("", traceID)
	plain := message
	if traceID != "" {
		plain += "\n\n#" + traceID
	}
	return h.editTextTranslateFinal(failCtx, inlineMessageID, richDocument, plain)
}
