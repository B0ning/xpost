package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

const (
	guestPlaceholderText = "正在解析…"
	guestPlaceholderID   = "xpost-guest-placeholder"
	guestErrorID         = "xpost-guest-error"
	guestErrorLabel      = "暂不支持该消息"
)

var (
	errGuestPlaceholderFailed = errors.New("guest placeholder was not accepted")
	errGuestRejectFailed      = errors.New("guest rejection was not accepted")
)

type guestAction int

const (
	guestIgnore guestAction = iota
	guestReject
	guestParse
)

type guestPlan struct {
	action    guestAction
	chatID    string
	messageID string
	chatType  string
	link      supportedXLink
	reason    string
}

func guestArticleResult(id, title, description, messageText string) map[string]any {
	return map[string]any{
		"type":        "article",
		"id":          id,
		"title":       title,
		"description": description,
		"input_message_content": map[string]any{
			"message_text":         messageText,
			"link_preview_options": map[string]any{"is_disabled": true},
		},
	}
}

// EnableGuestQueries asks Telegram to enable Guest Mode for this bot. Calling
// it repeatedly is safe: the requested setting is idempotent.
func (h *Handler) EnableGuestQueries(ctx context.Context) error {
	if h.cfg.Token == "" || h.cfg.DisableGuestQueries {
		return nil
	}
	return h.request(trace.WithoutRecorder(ctx), "setMySettings", map[string]any{
		"supports_guest_queries": true,
	})
}

// GuestQueriesSupported verifies BotFullInfo.supports_guest_queries through a
// fresh getMe call. It deliberately bypasses the mention username cache and
// TELEGRAM_BOT_USERNAME override.
func (h *Handler) GuestQueriesSupported(ctx context.Context) (bool, error) {
	if h.cfg.Token == "" {
		return false, fmt.Errorf("telegram token missing")
	}
	reqCtx, cancel := context.WithTimeout(trace.WithoutRecorder(ctx), botIdentityTimeout)
	defer cancel()
	result, err := h.requestResult(reqCtx, "getMe", map[string]any{})
	if err != nil {
		return false, err
	}
	supported, _ := result["supports_guest_queries"].(bool)
	return supported, nil
}

var (
	guestErrorURLPattern      = regexp.MustCompile(`(?i)https?://[^\s"']+`)
	guestErrorBotTokenPattern = regexp.MustCompile(`/bot[^/\s"']+`)
)

func sanitizeGuestErrorDescription(description, token string) string {
	description = strings.TrimSpace(description)
	if description == "" {
		return ""
	}
	if token != "" {
		description = strings.ReplaceAll(description, token, "[redacted]")
	}
	description = guestErrorURLPattern.ReplaceAllString(description, "[url]")
	description = guestErrorBotTokenPattern.ReplaceAllString(description, "/bot[redacted]")
	description = strings.Join(strings.Fields(description), " ")
	if runes := []rune(description); len(runes) > 240 {
		description = string(runes[:240]) + "…"
	}
	return description
}

// GuestErrorSummary returns a log-safe summary of a Guest Mode API failure.
// It includes status and a sanitized description for Telegram API errors, or
// a coarse outcome for other failures; it never includes request URLs, tokens,
// payloads, or raw identifiers.
func (h *Handler) GuestErrorSummary(err error) string {
	if err == nil {
		return ""
	}
	var api *apiError
	if errors.As(err, &api) {
		description := sanitizeGuestErrorDescription(api.description, h.cfg.Token)
		if description == "" {
			return fmt.Sprintf("api_error status=%d", api.status)
		}
		return fmt.Sprintf("api_error status=%d description=%s", api.status, description)
	}
	return "outcome=" + botOutcome(0, nil, err)
}

// ErrorSummary returns a public-health-safe error summary. Transport errors
// are reduced to an outcome code and API errors keep only status plus a
// sanitized description; tokens, URLs and request details never pass through.
func (h *Handler) ErrorSummary(err error) string {
	return h.GuestErrorSummary(err)
}

// RedactText sanitizes an arbitrary upstream diagnostic string using the same
// URL/token rules as GuestErrorSummary.
func (h *Handler) RedactText(value string) string {
	return sanitizeGuestErrorDescription(value, h.cfg.Token)
}

func guestPlaceholderResult() map[string]any {
	return guestArticleResult(guestPlaceholderID, "XPost", guestPlaceholderText, guestPlaceholderText)
}

func guestErrorResult() map[string]any {
	return guestArticleResult(guestErrorID, "XPost", guestErrorLabel, unsupportedReplyText)
}

// answerGuestQuery answers a guest query exactly once. The caller is
// responsible for making sure this method is never retried for one query.
func (h *Handler) answerGuestQuery(ctx context.Context, queryID string, result map[string]any) (string, error) {
	return h.answerGuestQueryWithContext(trace.WithoutRecorder(ctx), queryID, result)
}

func (h *Handler) answerGuestQueryTracked(ctx context.Context, queryID string, result map[string]any) (string, error) {
	return h.answerGuestQueryWithContext(ctx, queryID, result)
}

func (h *Handler) answerGuestQueryWithContext(ctx context.Context, queryID string, result map[string]any) (string, error) {
	if strings.TrimSpace(queryID) == "" {
		return "", nil
	}
	response, err := h.requestResult(ctx, "answerGuestQuery", map[string]any{
		"guest_query_id": queryID,
		"result":         result,
	})
	if err != nil {
		return "", err
	}
	inlineMessageID, _ := response["inline_message_id"].(string)
	return strings.TrimSpace(inlineMessageID), nil
}

func guestTriggerKeys(message map[string]any, queryID string) []string {
	fingerprint := botFingerprint("guest", queryID, "")
	keys := []string{"guest-query:" + fingerprint}
	chat := mapField(message["chat"])
	chatID := botID(chat["id"])
	messageID := botID(message["message_id"])
	if chatID != "" && messageID != "" {
		keys = append(keys, "message:"+chatID+":"+messageID)
	} else {
		// Never store the bare guest_query_id in memory keys or logs.
		keys = append(keys, "guest:"+fingerprint)
	}
	if chatID != "" {
		if groupID := text(message["media_group_id"]); groupID != "" {
			keys = append(keys, "reply-group:"+chatID+":"+groupID)
		}
	}
	return keys
}

func (h *Handler) classifyGuestMessage(ctx context.Context, message map[string]any) guestPlan {
	chat := mapField(message["chat"])
	plan := guestPlan{
		chatID:    botID(chat["id"]),
		messageID: botID(message["message_id"]),
		chatType:  strings.ToLower(strings.TrimSpace(text(chat["type"]))),
	}
	if strings.TrimSpace(text(message["guest_query_id"])) == "" || isBotMessage(message) {
		plan.action = guestIgnore
		return plan
	}
	plan.action = guestReject
	if reason := replyTriggerMessageRejectReason(message, plan.chatType); reason != "" {
		plan.reason = reason
		return plan
	}
	// Guest V1 requires an explicit @BOT even in private chats and groups.
	if !h.messageMentionsBot(ctx, message) {
		plan.reason = "mention_required"
		return plan
	}
	reply := classifyReplyTrigger(message, messagePlan{
		chatID: plan.chatID, messageID: plan.messageID, chatType: plan.chatType,
	})
	if reply.action != messageReplyParse {
		plan.reason = reply.reason
		return plan
	}
	plan.action = guestParse
	plan.link = reply.link
	return plan
}

func (h *Handler) handleGuestUpdate(ctx context.Context, message map[string]any) error {
	queryID := strings.TrimSpace(text(message["guest_query_id"]))
	if queryID == "" || isBotMessage(message) || h.sentViaThisBot(message) {
		return ErrUpdateIgnored
	}
	keys := guestTriggerKeys(message, queryID)
	acquired := make([]string, 0, len(keys))
	for _, key := range keys {
		if !h.begin(key) {
			for _, prior := range acquired {
				h.end(prior, true)
			}
			logging.Debug(ctx, "guest trigger suppressed")
			return ErrUpdateReplay
		}
		acquired = append(acquired, key)
	}
	defer func() {
		for _, key := range acquired {
			h.end(key, true)
		}
	}()

	plan := h.classifyGuestMessage(ctx, message)
	switch plan.action {
	case guestReject:
		return h.rejectGuestMessage(ctx, plan, queryID)
	case guestParse:
		return h.handleGuestParse(ctx, message, plan, queryID)
	default:
		return ErrUpdateIgnored
	}
}

func (h *Handler) rejectGuestMessage(ctx context.Context, plan guestPlan, queryID string) error {
	logging.Emit(ctx, slog.LevelInfo, "guest query rejected", logging.Event{
		Name: "telegram_guest", Stage: "reject", Outcome: "rejected", ErrorCode: "GUEST_REJECTED",
	}, slog.String("reason", plan.reason))
	inlineMessageID, err := h.answerGuestQuery(ctx, queryID, guestErrorResult())
	if err != nil {
		logging.Emit(ctx, slog.LevelWarn, "guest answer failed", logging.Event{
			Name: "telegram_guest", Stage: "answer", Outcome: "failed", ErrorCode: "GUEST_ANSWER_FAILED",
		}, slog.String("bot_result", botOutcome(0, nil, err)))
		return errGuestRejectFailed
	}
	if inlineMessageID == "" {
		logging.Emit(ctx, slog.LevelWarn, "guest answer failed", logging.Event{
			Name: "telegram_guest", Stage: "answer", Outcome: "failed", ErrorCode: "GUEST_ANSWER_FAILED",
		}, slog.String("bot_result", "missing_inline_message_id"))
		return errGuestRejectFailed
	}
	return nil
}

func (h *Handler) handleGuestParse(ctx context.Context, message map[string]any, plan guestPlan, queryID string) error {
	traceCtx, _ := h.ensureTrace(ctx)
	logUpdateDetail(traceCtx, UpdateGuestMessage, message)
	trace.Log(traceCtx, "guest", "placeholder started")
	inlineMessageID, err := h.answerGuestQueryTracked(traceCtx, queryID, guestPlaceholderResult())
	if err != nil {
		trace.Log(traceCtx, "guest", "placeholder failed outcome=%s", botOutcome(0, nil, err))
		logging.Warn(traceCtx, "guest answer failed", "outcome", botOutcome(0, nil, err))
		return errGuestPlaceholderFailed
	}
	if inlineMessageID == "" {
		trace.Log(traceCtx, "guest", "placeholder failed outcome=missing_inline_message_id")
		logging.Warn(traceCtx, "guest answer failed", "outcome", "missing_inline_message_id")
		return errGuestPlaceholderFailed
	}
	trace.Log(traceCtx, "guest", "placeholder accepted")
	return h.deliver(traceCtx, deliveryTarget{
		inlineMessageID: inlineMessageID,
		kind:            plan.link.kind,
		id:              plan.link.id,
		link:            plan.link.link,
	})
}
