package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"xpost/internal/logging"
	"xpost/internal/progress"
	"xpost/internal/rich"
	"xpost/internal/trace"
	"xpost/internal/translate"
)

const (
	defaultTextTranslatePerMin = 6
	textTranslateWindow        = time.Minute
	textTranslateLimiterUsers  = 4096

	textTranslateUsage         = "用法：@bot <文本> 直接翻译（fy <文本> 仍兼容）；@bot X 链接可带 -T/-P 等参数解析；私聊或转发文本自动翻译，群组回复消息发送 /fy。"
	textTranslateTooLong       = "文本超过 Telegram inline 256 字符上限，请缩短后重试；也可以私聊发送、转发消息，或回复某条消息发送 /fy 翻译。"
	textTranslateRateLimited   = "翻译请求过于频繁，请稍后再试。"
	textTranslateFailed        = "翻译失败，请稍后重试。"
	textTranslateNeedsYourText = "翻译为中文"
	textTranslateDescription   = "发送后自动翻译为中文"
	textTranslateReplyEmpty    = "被回复的消息没有可翻译的文本或说明，请回复一条包含文字的消息再发送 /fy。"
	textTranslateExternalReply = "无法读取外部回复的消息内容，请直接发送或转发需要翻译的文本。"
	textTranslateInputTooLong  = "文本过长，无法翻译。"
	textTranslateChatWait      = "翻译中…"

	inlineHelpID          = "xpost-help"
	inlineHelpTitle       = "XPost · 使用说明"
	inlineHelpDescription = "发送一条完整的机器人使用说明"

	maxTextTranslateSourceRunes    = 4096
	maxCaptionTranslateSourceRunes = 1024
)

var (
	textTranslateQueryPattern = regexp.MustCompile(`(?i)^fy(?:\s+|$)`)
	fyReplyCommandPattern     = regexp.MustCompile(`(?i)^/fy(?:@([a-z0-9_]+))?(?:\s|$)`)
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

// textTranslateQuerySource resolves an inline/chosen query into its translation
// source. Explicit `fy` keeps the legacy stripping behavior; otherwise a valid
// X query never enters the text lane, and any other input is translated with
// only outer whitespace removed.
func textTranslateQuerySource(rawQuery string) (string, bool) {
	if source, fy := parseTextTranslateQuery(rawQuery); fy {
		return source, true
	}
	trimmed := strings.TrimSpace(rawQuery)
	if trimmed == "" {
		return "", true
	}
	if _, ok := parseInlineTarget(trimmed); ok {
		return "", false
	}
	return trimmed, true
}

// parseFYReplyCommand recognizes `/fy` and `/fy@botusername` and returns the
// lowercase username suffix ("" when the command has no @target).
func parseFYReplyCommand(raw string) (string, bool) {
	match := fyReplyCommandPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if match == nil {
		return "", false
	}
	return strings.ToLower(match[1]), true
}

func (h *Handler) isTargetedFYReplyCommand(ctx context.Context, raw string) bool {
	username, ok := parseFYReplyCommand(raw)
	if !ok {
		return false
	}
	if username == "" {
		return true
	}
	return h.botUsernameForMention(ctx) == username
}

const (
	translateSourceOK = iota
	translateSourceEmpty
	translateSourceTooLong
)

// translateSourceFromMessage extracts text or caption from a message, keeping
// internal whitespace and newlines while trimming only the outer boundary.
func translateSourceFromMessage(message map[string]any) (string, int) {
	if message == nil {
		return "", translateSourceEmpty
	}
	raw := text(message["text"])
	limit := maxTextTranslateSourceRunes
	if strings.TrimSpace(raw) == "" {
		raw = text(message["caption"])
		limit = maxCaptionTranslateSourceRunes
	}
	source := strings.TrimSpace(raw)
	if source == "" {
		return "", translateSourceEmpty
	}
	if len([]rune(source)) > limit {
		return "", translateSourceTooLong
	}
	return source, translateSourceOK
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
	source, matched := textTranslateQuerySource(rawQuery)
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
		results := []any{
			textTranslateHintResult("xpost-t-usage", textTranslateUsage, textTranslateDescription, textTranslateUsage),
		}
		// Only a completely empty query is a menu; a bare `fy` already asks to
		// translate.
		if strings.TrimSpace(rawQuery) == "" {
			results = append(results, textTranslateHintResult(inlineHelpID, inlineHelpTitle, inlineHelpDescription,
				inlineHelpText(h.botUsernameForMention(ctx))))
		}
		return h.answerInline(ctx, queryID, results)
	}
	if !h.fyLimiter.Allowed(updateUserKey(inline)) {
		trace.Log(ctx, "fy", "inline rate limited reason=rate_limited")
		logging.Warn(ctx, "text translate rate limited", "lane", "inline", "reason", "rate_limited")
		return h.answerInline(ctx, queryID, []any{
			textTranslateHintResult("xpost-t-limited", textTranslateNeedsYourText, textTranslateRateLimited, textTranslateRateLimited),
		})
	}

	inlineTrace := trace.ID(ctx)
	hash := textTranslateHash(source)
	h.bindTrace(ctx, inlineTarget{kind: "text", id: hash, trace: inlineTrace, actor: updateActorKey(inline)})
	message := waitingHTML("", inlineTrace)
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
		return ErrUpdateIgnored
	}
	key := "fy:" + inlineMessageID
	if !h.begin(key) {
		trace.Log(ctx, "fy", "duplicate chosen suppressed")
		return ErrUpdateReplay
	}
	delivered := false
	defer func() { h.end(key, delivered) }()
	// The session orders progress frames and the final edit of this message.
	session := h.newSession(key)
	defer func() { h.settle(ctx, session, delivered) }()

	resolveTarget := inlineTarget{kind: "text", id: target.id, actor: updateActorKey(chosen)}
	resolvedCtx, _, resolved, lineageReason := h.resolveTrace(ctx, target.trace, resolveTarget, "", inlineMessageID)
	ctx, traceID := h.ensureTrace(resolvedCtx)
	logUpdateDetail(ctx, UpdateChosenInlineResult, chosen)
	lineage := "fresh"
	if resolved {
		lineage = "bound"
	}
	trace.Log(ctx, "fy", "chosen lineage=%s reason=%s", lineage, lineageReason)
	logTraceLineage(ctx, lineage, lineageReason)

	if !h.fyLimiter.Allow(updateUserKey(chosen)) {
		trace.Log(ctx, "fy", "chosen rate limited reason=rate_limited")
		logging.Warn(ctx, "text translate rate limited", "lane", "chosen", "reason", "rate_limited")
		attempts, fallbackReason, editOutcome, err := h.editTextTranslateFailure(ctx, session, inlineMessageID, textTranslateRateLimited, traceID)
		logTextTranslateEdit(ctx, textTranslateFailureCode(textTranslateRateLimited), err, attempts, fallbackReason, editOutcome)
		delivered = err == nil || isNotModified(err)
		return err
	}
	if h.svc == nil || h.svc.Translator() == nil {
		trace.Log(ctx, "fy", "translator unavailable reason=translator_unavailable")
		logging.Warn(ctx, "text translate unavailable", "lane", "chosen", "reason", "translator_unavailable")
		attempts, fallbackReason, editOutcome, err := h.editTextTranslateFailure(ctx, session, inlineMessageID, textTranslateFailed, traceID)
		logTextTranslateEdit(ctx, textTranslateFailureCode(textTranslateFailed), err, attempts, fallbackReason, editOutcome)
		delivered = err == nil || isNotModified(err)
		return err
	}

	ctx, runner := newProgress(ctx, styleFor(target.id), "", traceID,
		h.progressEditor(ctx, session, deliveryTarget{inlineMessageID: inlineMessageID}))
	progress.From(ctx).AddUnits(1)
	trace.Log(ctx, "fy", "translate started runes=%d", len([]rune(target.textSource)))
	translated, translateErr := func() (string, error) {
		defer runner.stop()
		return h.svc.Translator().Translate(ctx, target.textSource)
	}()
	if translateErr != nil || strings.TrimSpace(translated) == "" {
		reason, errorClass := translateFailureFields(translateErr, translated)
		trace.Log(ctx, "fy", "translate failed reason=%s error_class=%s", reason, errorClass)
		logging.Warn(ctx, "text translate failed", "lane", "chosen", "reason", reason, "error_class", errorClass)
		attempts, fallbackReason, editOutcome, err := h.editTextTranslateFailure(ctx, session, inlineMessageID, textTranslateFailed, traceID)
		logTextTranslateEdit(ctx, textTranslateFailureCode(textTranslateFailed), err, attempts, fallbackReason, editOutcome)
		delivered = err == nil || isNotModified(err)
		return err
	}

	richDocument := rich.BuildTextTranslation(target.textSource, translated)
	if len(richDocument) > maxRichBytes || len([]rune(richDocument)) > maxRichChars {
		logRichOverBudget(ctx, "chosen", richDocument)
		richDocument = ""
	}
	plain := rich.BuildTextTranslationPlain(target.textSource, translated)
	attempts, fallbackReason, editOutcome, editErr := h.editTextTranslateFinal(ctx, session, inlineMessageID, richDocument, plain)
	delivered = editErr == nil || isNotModified(editErr)
	if editErr != nil {
		errorClass := translateEditErrorClass(editErr)
		trace.Log(ctx, "fy", "edit failed reason=edit_failed error_class=%s", errorClass)
		logging.Warn(ctx, "text translate edit failed", "lane", "chosen", "reason", "edit_failed", "error_class", errorClass)
		logTextTranslateEdit(ctx, "TELEGRAM_DELIVERY_FAILED", editErr, attempts, fallbackReason, "")
		return editErr
	}
	trace.Log(ctx, "fy", "delivered")
	logTextTranslateTerminal(ctx, "", editOutcome, attempts, fallbackReason)
	return nil
}

func logRichOverBudget(ctx context.Context, lane, document string) {
	bytesLen := len(document)
	runesLen := len([]rune(document))
	trace.Log(ctx, "fy", "rich output over budget reason=rich_over_budget lane=%s bytes=%d runes=%d", lane, bytesLen, runesLen)
	logging.Warn(ctx, "text translate rich over budget", "lane", lane, "reason", "rich_over_budget",
		"bytes", bytesLen, "runes", runesLen)
}

// translateFailureFields maps a translation error to fixed labels without
// exposing provider responses, URLs or post text.
func translateFailureFields(err error, translated string) (reason, errorClass string) {
	if err == nil {
		if strings.TrimSpace(translated) == "" {
			return "empty_output", "empty_output"
		}
		return "completed", "none"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "translate_failed", "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "translate_failed", "canceled"
	}
	if errors.Is(err, translate.ErrAllProvidersFailed) {
		return "translate_failed", summaryErrorClass(err.Error())
	}
	return "translate_failed", "other"
}

func summaryErrorClass(summary string) string {
	allowed := make(map[string]bool, len(translate.FailureClasses()))
	for _, class := range translate.FailureClasses() {
		allowed[class] = true
	}
	found := ""
	for _, field := range strings.Fields(summary) {
		value, ok := strings.CutPrefix(field, "error_class=")
		if !ok {
			continue
		}
		value = strings.TrimRight(value, ";,")
		if allowed[value] {
			found = value
		}
	}
	if found == "" {
		return "all_providers_failed"
	}
	return found
}

// translateEditErrorClass classifies Telegram edit errors without logging the
// raw API description.
func translateEditErrorClass(err error) string {
	if err == nil {
		return "none"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var api *apiError
	if errors.As(err, &api) {
		switch {
		case api.status == http.StatusTooManyRequests:
			return "rate_limited"
		case api.status == http.StatusBadRequest:
			return "bad_request"
		case api.status == http.StatusUnauthorized || api.status == http.StatusForbidden:
			return "auth"
		case api.status >= 500:
			return "telegram_server_error"
		default:
			return "telegram_api_error"
		}
	}
	return "telegram_error"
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
func (h *Handler) editTextTranslateFinal(ctx context.Context, session *deliverySession, inlineMessageID, richDocument, plain string) (int, string, string, error) {
	return h.editTextTranslateWith(ctx, richDocument, plain,
		func(editCtx context.Context, html string) error {
			return session.final(editCtx, func(callCtx context.Context) error { return h.editInlineRich(callCtx, inlineMessageID, html) })
		},
		func(editCtx context.Context, text string) error {
			return session.final(editCtx, func(callCtx context.Context) error { return h.editInlineText(callCtx, inlineMessageID, text) })
		})
}

func (h *Handler) editChatTextTranslateFinal(ctx context.Context, session *deliverySession, chatID, messageID, richDocument, plain string) (int, string, string, error) {
	return h.editTextTranslateWith(ctx, richDocument, plain,
		func(editCtx context.Context, html string) error {
			return session.final(editCtx, func(callCtx context.Context) error { return h.editChatRich(callCtx, chatID, messageID, html) })
		},
		func(editCtx context.Context, text string) error {
			return session.final(editCtx, func(callCtx context.Context) error { return h.editChatText(callCtx, chatID, messageID, text) })
		})
}

// editTextTranslateWith writes the final rich document and falls back to plain
// text when Telegram rejects the rich shape. Rate limits are retried once; every
// edit path clears the temporary keyboard.
func (h *Handler) editTextTranslateWith(ctx context.Context, richDocument, plain string,
	editRich, editPlain func(context.Context, string) error) (int, string, string, error) {
	attempts, fallbackReason := 0, ""
	accepted := func(err error) (string, bool) {
		if err == nil {
			return "accepted", true
		}
		if isNotModified(err) {
			return "already_applied", true
		}
		return "", false
	}
	if richDocument != "" {
		attempts++
		err := editRich(ctx, richDocument)
		if status, ok := accepted(err); ok {
			return attempts, fallbackReason, status, nil
		}
		if wait, limited := rateLimitWait(err); limited {
			if !waitTextTranslate(ctx, wait) {
				return attempts, fallbackReason, "", err
			}
			attempts++
			err = editRich(ctx, richDocument)
			if status, ok := accepted(err); ok {
				return attempts, fallbackReason, status, nil
			}
			if _, stillLimited := rateLimitWait(err); stillLimited {
				return attempts, fallbackReason, "", err
			}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !isTextTranslateRichFallback(err) {
			return attempts, fallbackReason, "", err
		}
		fallbackReason = "rich_rejected"
		trace.Log(ctx, "fy", "rich rejected, falling back to text")
	} else {
		fallbackReason = "rich_over_budget"
	}
	attempts++
	err := editPlain(ctx, plain)
	if status, ok := accepted(err); ok {
		return attempts, fallbackReason, status, nil
	}
	if wait, limited := rateLimitWait(err); limited && waitTextTranslate(ctx, wait) {
		attempts++
		err = editPlain(ctx, plain)
		if status, ok := accepted(err); ok {
			return attempts, fallbackReason, status, nil
		}
	}
	return attempts, fallbackReason, "", err
}

func (h *Handler) editInlineText(ctx context.Context, inlineMessageID, message string) error {
	return h.request(ctx, "editMessageText", map[string]any{
		"inline_message_id":    inlineMessageID,
		"text":                 message,
		"link_preview_options": map[string]any{"is_disabled": true},
		"reply_markup":         emptyMarkup(),
	})
}

func textTranslateFailureCode(message string) string {
	switch {
	case strings.Contains(message, textTranslateRateLimited):
		return "TRANSLATE_RATE_LIMITED"
	case strings.Contains(message, textTranslateFailed):
		return "TRANSLATE_FAILED"
	default:
		return "TRANSLATE_DELIVERY_FAILED"
	}
}

func textTranslateFailureText(message, traceID string) string {
	value := message + "\n错误码：" + textTranslateFailureCode(message)
	if traceID != "" {
		value += "\n\n#" + traceID
	}
	return value
}

var errTelegramMessageIDMissing = errors.New("telegram accepted send without message id")

func (h *Handler) sendTextTranslateNotice(ctx context.Context, chatID, replyTo, message string) error {
	started := time.Now()
	result, err := h.sendMessage(ctx, chatID, replyTo, message)
	outcome := "sent"
	if err != nil {
		outcome = "failed"
		if timedOut(err) || errors.Is(err, context.Canceled) {
			outcome = "unknown"
		}
	} else if botID(result["message_id"]) == "" {
		err = errTelegramMessageIDMissing
		outcome = "unknown"
	}
	code := textTranslateFailureCode(message)
	trace.Log(ctx, "delivery", "error notice outcome=%s code=%s", outcome, code)
	logging.Emit(ctx, slog.LevelInfo, "telegram translation notice", logging.Event{
		Name: "telegram_delivery", Stage: "error_notice", Outcome: outcome, ErrorCode: code,
		Duration: time.Since(started),
	})
	logTextTranslateTerminal(ctx, code, outcome, 1, "")
	return err
}

func logTextTranslateEdit(ctx context.Context, code string, err error, attempts int, fallbackReason, editOutcome string) {
	outcome := editOutcome
	if err != nil {
		outcome = "failed"
		if errors.Is(err, errTelegramMessageIDMissing) || timedOut(err) || errors.Is(err, context.Canceled) {
			outcome = "unknown"
		}
	} else if outcome == "accepted" || outcome == "" {
		outcome = "sent"
	}
	trace.Log(ctx, "delivery", "error notice outcome=%s attempts=%d fallback_reason=%s code=%s", outcome, attempts, fallbackReason, code)
	logging.Emit(ctx, slog.LevelInfo, "telegram translation notice", logging.Event{
		Name: "telegram_delivery", Stage: "error_notice", Outcome: outcome, ErrorCode: code,
	}, slog.Int("attempts", attempts), slog.String("fallback_reason", fallbackReason))
	logTextTranslateTerminal(ctx, code, outcome, attempts, fallbackReason)
}

func logTextTranslateTerminal(ctx context.Context, code, notice string, attempts int, fallbackReason string) {
	outcome, terminalCode := "failed", code
	switch notice {
	case "accepted":
		outcome, terminalCode = "accepted", ""
	case "already_applied":
		outcome, terminalCode = "already_applied", ""
	case "sent":
		outcome = "error_notified"
	case "not_modified":
		outcome, terminalCode = "already_applied", ""
	case "unknown":
		outcome, terminalCode = "delivery_unknown", "DELIVERY_UNKNOWN"
	}
	trace.Log(ctx, "delivery", "terminal outcome=%s attempts=%d fallback_reason=%s notice=%s", outcome, attempts, fallbackReason, notice)
	logging.Emit(ctx, slog.LevelInfo, "telegram translation terminal", logging.Event{
		Name: "telegram_delivery", Stage: "terminal", Outcome: outcome, ErrorCode: terminalCode,
	}, slog.Int("attempts", attempts), slog.Bool("fallback", fallbackReason != ""),
		slog.String("fallback_reason", fallbackReason), slog.String("client_result", "unknown"))
}

func (h *Handler) editTextTranslateFailure(ctx context.Context, session *deliverySession, inlineMessageID, message, traceID string) (int, string, string, error) {
	timeout := h.cfg.FailureReserve
	if timeout <= 0 {
		timeout = failureSendTimeout
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	richDocument := "<p>❌ " + html.EscapeString(message) + "（错误码：" + textTranslateFailureCode(message) + "）</p>" + progressFooter("", traceID)
	plain := textTranslateFailureText(message, traceID)
	attempts, fallbackReason, outcome, err := h.editTextTranslateFinal(failCtx, session, inlineMessageID, richDocument, plain)
	return attempts, fallbackReason, outcome, err
}

func (h *Handler) editChatTextTranslateFailure(ctx context.Context, session *deliverySession, chatID, messageID, message, traceID string) (int, string, string, error) {
	timeout := h.cfg.FailureReserve
	if timeout <= 0 {
		timeout = failureSendTimeout
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	richDocument := "<p>❌ " + html.EscapeString(message) + "（错误码：" + textTranslateFailureCode(message) + "）</p>" + progressFooter("", traceID)
	plain := textTranslateFailureText(message, traceID)
	attempts, fallbackReason, outcome, err := h.editChatTextTranslateFinal(failCtx, session, chatID, messageID, richDocument, plain)
	return attempts, fallbackReason, outcome, err
}

func (h *Handler) handleMessageTranslateDirect(ctx context.Context, message map[string]any, plan messagePlan) error {
	source, status := translateSourceFromMessage(message)
	switch status {
	case translateSourceEmpty:
		return nil
	case translateSourceTooLong:
		ctx, traceID := h.ensureTrace(ctx)
		return h.sendTextTranslateNotice(ctx, plan.chatID, plan.messageID, textTranslateFailureText(textTranslateInputTooLong, traceID))
	}
	return h.handleMessageTranslate(ctx, plan.chatID, plan.messageID, updateUserKey(message), source)
}

func (h *Handler) handleMessageTranslateReply(ctx context.Context, message map[string]any, plan messagePlan) error {
	ctx, traceID := h.ensureTrace(ctx)
	target := mapField(message["reply_to_message"])
	if target == nil && fieldPresent(message, "external_reply") {
		return h.sendTextTranslateNotice(ctx, plan.chatID, plan.messageID, textTranslateFailureText(textTranslateExternalReply, traceID))
	}
	source, status := translateSourceFromMessage(target)
	switch status {
	case translateSourceEmpty:
		return h.sendTextTranslateNotice(ctx, plan.chatID, plan.messageID, textTranslateFailureText(textTranslateReplyEmpty, traceID))
	case translateSourceTooLong:
		return h.sendTextTranslateNotice(ctx, plan.chatID, plan.messageID, textTranslateFailureText(textTranslateInputTooLong, traceID))
	}
	return h.handleMessageTranslate(ctx, plan.chatID, plan.messageID, updateUserKey(message), source)
}

// handleMessageTranslate delivers a translated text/caption into a chat. It
// sends a rich progress placeholder first, then edits that message into the
// final rich text (falling back to plain text when Telegram rejects rich).
func (h *Handler) handleMessageTranslate(ctx context.Context, chatID, replyTo, userKey, source string) error {
	if strings.TrimSpace(source) == "" {
		return nil
	}
	ctx, traceID := h.ensureTrace(ctx)
	if h.svc == nil || h.svc.Translator() == nil {
		trace.Log(ctx, "fy", "translator unavailable reason=translator_unavailable")
		logging.Warn(ctx, "text translate unavailable", "lane", "chat", "reason", "translator_unavailable")
		return h.sendTextTranslateNotice(ctx, chatID, replyTo, textTranslateFailureText(textTranslateFailed, traceID))
	}
	if !h.fyLimiter.Allow(userKey) {
		trace.Log(ctx, "fy", "chat rate limited reason=rate_limited")
		logging.Warn(ctx, "text translate rate limited", "lane", "chat", "reason", "rate_limited")
		return h.sendTextTranslateNotice(ctx, chatID, replyTo, textTranslateFailureText(textTranslateRateLimited, traceID))
	}
	placeholder, err := h.sendRich(ctx, chatID, replyTo, waitingHTML("", traceID))
	placeholderID := text(placeholder["message_id"])
	if err == nil && placeholderID == "" {
		trace.Log(ctx, "fy", "chat placeholder outcome=unknown reason=missing_message_id")
		logTextTranslateEdit(ctx, "TELEGRAM_DELIVERY_UNKNOWN", errTelegramMessageIDMissing, 1, "", "")
		return errTelegramMessageIDMissing
	}
	if err != nil {
		errorClass := translateEditErrorClass(err)
		trace.Log(ctx, "fy", "chat placeholder rich failed; trying text reason=placeholder_failed error_class=%s", errorClass)
		logging.Warn(ctx, "text translate placeholder failed", "lane", "chat", "reason", "placeholder_failed", "error_class", errorClass)
		placeholder, err = h.sendMessage(ctx, chatID, replyTo, textTranslateChatWait)
		if err != nil {
			logTextTranslateEdit(ctx, "TELEGRAM_DELIVERY_FAILED", err, 1, "", "")
			return err
		}
		placeholderID = text(placeholder["message_id"])
		if placeholderID == "" {
			logTextTranslateEdit(ctx, "TELEGRAM_DELIVERY_UNKNOWN", errTelegramMessageIDMissing, 1, "", "")
			return errTelegramMessageIDMissing
		}
	}
	delivered := false
	session := h.newSession("fy:" + chatID + ":" + placeholderID)
	defer func() { h.settle(ctx, session, delivered) }()
	ctx, runner := newProgress(ctx, styleFor(textTranslateHash(source)), "", traceID,
		h.progressEditor(ctx, session, deliveryTarget{chatID: chatID, messageID: placeholderID}))
	progress.From(ctx).AddUnits(1)
	trace.Log(ctx, "fy", "chat translate started runes=%d", len([]rune(source)))
	translated, translateErr := func() (string, error) {
		defer runner.stop()
		return h.svc.Translator().Translate(ctx, source)
	}()
	if translateErr != nil || strings.TrimSpace(translated) == "" {
		reason, errorClass := translateFailureFields(translateErr, translated)
		trace.Log(ctx, "fy", "translate failed reason=%s error_class=%s", reason, errorClass)
		logging.Warn(ctx, "text translate failed", "lane", "chat", "reason", reason, "error_class", errorClass)
		attempts, fallbackReason, editOutcome, err := h.editChatTextTranslateFailure(ctx, session, chatID, placeholderID, textTranslateFailed, traceID)
		logTextTranslateEdit(ctx, textTranslateFailureCode(textTranslateFailed), err, attempts, fallbackReason, editOutcome)
		return err
	}
	richDocument := rich.BuildTextTranslation(source, translated)
	if len(richDocument) > maxRichBytes || len([]rune(richDocument)) > maxRichChars {
		logRichOverBudget(ctx, "chat", richDocument)
		richDocument = ""
	}
	plain := rich.BuildTextTranslationPlain(source, translated)
	attempts, fallbackReason, editOutcome, editErr := h.editChatTextTranslateFinal(ctx, session, chatID, placeholderID, richDocument, plain)
	if editErr != nil {
		errorClass := translateEditErrorClass(editErr)
		trace.Log(ctx, "fy", "edit failed reason=edit_failed error_class=%s", errorClass)
		logging.Warn(ctx, "text translate edit failed", "lane", "chat", "reason", "edit_failed", "error_class", errorClass)
		logTextTranslateEdit(ctx, "TELEGRAM_DELIVERY_FAILED", editErr, attempts, fallbackReason, "")
		return editErr
	}
	delivered = true
	trace.Log(ctx, "fy", "delivered")
	logTextTranslateTerminal(ctx, "", editOutcome, attempts, fallbackReason)
	return nil
}
