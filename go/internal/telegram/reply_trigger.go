package telegram

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"

	"xpost/internal/logging"
	"xpost/internal/trace"
)

const unsupportedReplyText = "暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。"

type messageAction int

const (
	messageIgnore messageAction = iota
	messageHelp
	messageDirect
	messageTranslateDirect
	messageTranslateReply
	messageReplyParse
	messageReplyReject
)

type messagePlan struct {
	action    messageAction
	chatID    string
	messageID string
	chatType  string
	link      supportedXLink
	reason    string
}

var (
	directStatusQueryPattern  = regexp.MustCompile(`/status/\d+`)
	directArticleQueryPattern = regexp.MustCompile(`/i/article/\d{5,}`)
	directDigitsQueryPattern  = regexp.MustCompile(`^\d{5,}$`)
)

func mapField(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func directMessageText(message map[string]any) string {
	raw := text(message["text"])
	if raw == "" {
		raw = text(message["caption"])
	}
	return raw
}

// directMessageQuery keeps the legacy non-reply parsing behavior. It is also
// used to ignore group replies that are not addressed to the bot unless the
// trigger message itself contains a direct link/id.
func directMessageQuery(raw string) (query, comment string, flags queryFlags, ok bool) {
	if strings.TrimSpace(raw) == "" {
		return "", "", queryFlags{}, false
	}
	query, comment, flags = splitQueryFlags(strings.TrimSpace(raw))
	if query == "" {
		return "", "", queryFlags{}, false
	}
	if looksLikeTweetLink(query) ||
		directStatusQueryPattern.MatchString(query) ||
		directArticleQueryPattern.MatchString(query) ||
		directDigitsQueryPattern.MatchString(query) {
		return query, comment, flags, true
	}
	return query, comment, flags, false
}

func fieldPresent(message map[string]any, key string) bool {
	value, ok := message[key]
	if !ok || value == nil {
		return false
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case bool:
		return typed
	case []any:
		return len(typed) > 0
	case []map[string]any:
		return len(typed) > 0
	case []string:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	case json.Number:
		return typed.String() != "" && typed.String() != "0"
	case int:
		return typed != 0
	case int64:
		return typed != 0
	case float64:
		return typed != 0
	default:
		return true
	}
}

func isBotMessage(message map[string]any) bool {
	from := mapField(message["from"])
	if from == nil {
		return false
	}
	bot, _ := from["is_bot"].(bool)
	return bot
}

func messageHasReply(message map[string]any) bool {
	if value, ok := message["reply_to_message"]; ok && value != nil {
		return true
	}
	if value, ok := message["external_reply"]; ok && value != nil {
		return true
	}
	return false
}

var mediaMessageFields = []string{
	"photo", "video", "animation", "audio", "voice", "document",
	"video_note", "sticker", "live_photo", "paid_media", "story", "widget",
	"caption", "caption_entities", "media_group_id", "poll", "location",
	"venue", "contact", "dice", "checklist", "game",
}

func hasMediaFields(message map[string]any) bool {
	for _, key := range mediaMessageFields {
		if fieldPresent(message, key) {
			return true
		}
	}
	return false
}

var serviceMessageFields = []string{
	"new_chat_members", "left_chat_member", "new_chat_title", "new_chat_photo",
	"delete_chat_photo", "group_chat_created", "supergroup_chat_created",
	"channel_chat_created", "migrate_to_chat_id", "migrate_from_chat_id",
	"pinned_message", "invoice", "successful_payment", "refunded_payment",
	"users_shared", "chat_shared", "connected_website", "write_access_allowed",
	"passport_data", "proximity_alert_triggered", "boost_added",
	"chat_background_set", "message_auto_delete_timer_changed",
	"forum_topic_created", "forum_topic_edited", "forum_topic_closed",
	"forum_topic_reopened", "general_forum_topic_hidden",
	"general_forum_topic_unhidden", "video_chat_scheduled", "video_chat_started",
	"video_chat_ended", "video_chat_participants_invited", "web_app_data",
	"giveaway", "giveaway_created", "giveaway_winners", "giveaway_completed",
	"gift", "unique_gift", "chat_boost", "removed_chat_boost",
	"paid_message_price_changed", "direct_message_price_changed",
	"direct_messages_topic", "checklist_tasks_done", "checklist_tasks_added",
}

func isServiceMessage(message map[string]any) bool {
	for _, key := range serviceMessageFields {
		if fieldPresent(message, key) {
			return true
		}
	}
	return false
}

func isForwardedOrAnonymous(message map[string]any) bool {
	for _, key := range []string{
		"forward_origin", "forward_from", "forward_from_chat",
		"forward_from_message_id", "forward_sender_name", "forward_date",
		"forward_signature", "sender_chat",
	} {
		if fieldPresent(message, key) {
			return true
		}
	}
	if automatic, _ := message["is_automatic_forward"].(bool); automatic {
		return true
	}
	return false
}

func replyTriggerMessageRejectReason(message map[string]any, chatType string) string {
	if chatType == "channel" {
		return "channel"
	}
	if isServiceMessage(message) {
		return "service"
	}
	if hasMediaFields(message) {
		return "media"
	}
	if isForwardedOrAnonymous(message) {
		return "forward"
	}
	if fieldPresent(message, "external_reply") {
		return "external_reply"
	}
	if fieldPresent(message, "via_bot") {
		return "via_bot"
	}
	if fieldPresent(message, "guest_bot_caller_user") || fieldPresent(message, "guest_bot_caller_chat") {
		return "guest_bot_caller"
	}
	if fieldPresent(message, "rich_message") {
		return "rich_message"
	}
	if strings.TrimSpace(text(message["text"])) == "" {
		return "empty_text"
	}
	return ""
}

func replyTargetRejectReason(target map[string]any) string {
	// Media/caption checks take precedence over any text that happens to be
	// present so a media message can never fall through to link parsing.
	if isServiceMessage(target) {
		return "service"
	}
	if hasMediaFields(target) {
		return "media"
	}
	if isForwardedOrAnonymous(target) {
		return "forward"
	}
	if fieldPresent(target, "external_reply") {
		return "external_reply"
	}
	if fieldPresent(target, "via_bot") {
		return "via_bot"
	}
	if fieldPresent(target, "guest_bot_caller_user") || fieldPresent(target, "guest_bot_caller_chat") {
		return "guest_bot_caller"
	}
	if fieldPresent(target, "guest_query_id") {
		return "guest_message"
	}
	if isBotMessage(target) {
		return "bot"
	}
	if fieldPresent(target, "rich_message") {
		return "rich_message"
	}
	if chat := mapField(target["chat"]); chat != nil &&
		strings.EqualFold(strings.TrimSpace(text(chat["type"])), "channel") {
		return "channel"
	}
	if strings.TrimSpace(text(target["text"])) == "" {
		return "empty_text"
	}
	return ""
}

func classifyReplyTrigger(message map[string]any, plan messagePlan) messagePlan {
	plan.action = messageReplyReject
	if reason := replyTriggerMessageRejectReason(message, plan.chatType); reason != "" {
		plan.reason = reason
		return plan
	}
	if fieldPresent(message, "external_reply") {
		plan.reason = "external_reply"
		return plan
	}
	target := mapField(message["reply_to_message"])
	if target == nil {
		plan.reason = "reply_missing"
		return plan
	}
	if targetChat := mapField(target["chat"]); targetChat != nil {
		if targetChatID := botID(targetChat["id"]); targetChatID != "" && targetChatID != plan.chatID {
			plan.reason = "chat_mismatch"
			return plan
		}
	}
	if triggerThread := botID(message["message_thread_id"]); triggerThread != "" {
		if targetThread := botID(target["message_thread_id"]); targetThread != "" && targetThread != triggerThread {
			plan.reason = "thread_mismatch"
			return plan
		}
	}
	if reason := replyTargetRejectReason(target); reason != "" {
		plan.reason = reason
		return plan
	}
	links := extractSupportedXLinks(text(target["text"]), target["entities"])
	if len(links) != 1 {
		plan.reason = "links"
		return plan
	}
	plan.action = messageReplyParse
	plan.link = links[0]
	plan.reason = ""
	return plan
}

// sentViaThisBot reports a message that a user sent from this bot's own inline
// results. Telegram delivers it back, but it is output: usage hints and help
// must not be translated or answered as if the user had typed them. The bot id
// is the public part of the token before the colon.
func (h *Handler) sentViaThisBot(message map[string]any) bool {
	id, _, ok := strings.Cut(h.cfg.Token, ":")
	return ok && id != "" && botID(mapField(message["via_bot"])["id"]) == id
}

func (h *Handler) classifyMessage(ctx context.Context, message map[string]any) messagePlan {
	chat := mapField(message["chat"])
	plan := messagePlan{
		chatID:    botID(chat["id"]),
		messageID: botID(message["message_id"]),
		chatType:  strings.ToLower(strings.TrimSpace(text(chat["type"]))),
	}
	if plan.chatID == "" || isBotMessage(message) || h.sentViaThisBot(message) {
		return plan
	}
	raw := directMessageText(message)
	hasReply := messageHasReply(message)
	if !hasReply && isServiceMessage(message) {
		return plan
	}
	if isHelpCommand(raw) {
		plan.action = messageHelp
		return plan
	}
	// `/fy` only works as an explicit reply to a message, in private chats and
	// groups alike; `/fy@botusername` must target this bot.
	if h.isTargetedFYReplyCommand(ctx, raw) {
		if hasReply && plan.chatType != "channel" {
			plan.action = messageTranslateReply
		}
		return plan
	}
	isPrivate := plan.chatType == "" || plan.chatType == "private"
	if hasReply && isPrivate {
		return classifyReplyTrigger(message, plan)
	}
	if hasReply && !isPrivate {
		if h.messageMentionsBot(ctx, message) {
			return classifyReplyTrigger(message, plan)
		}
		// Group reply without an explicit mention never enters reply-trigger
		// handling; preserve legacy direct parsing only when the trigger
		// message itself carries a link/id.
		if _, _, _, ok := directMessageQuery(raw); ok {
			plan.action = messageDirect
		}
		return plan
	}
	if _, _, _, ok := directMessageQuery(raw); ok {
		plan.action = messageDirect
		return plan
	}
	// Private text/caption messages that are neither commands nor valid X
	// queries translate automatically; unrecognized slash commands and all
	// group messages stay ignored.
	if trimmed := strings.TrimSpace(raw); isPrivate && !h.cfg.DisablePrivateAutoTranslate && trimmed != "" && !strings.HasPrefix(trimmed, "/") {
		plan.action = messageTranslateDirect
	}
	return plan
}

func (h *Handler) rejectUnsupportedReply(ctx context.Context, message map[string]any, plan messagePlan) error {
	messageKey := ""
	if plan.chatID != "" && plan.messageID != "" {
		messageKey = "message:" + plan.chatID + ":" + plan.messageID
	}
	groupKey := ""
	if plan.chatID != "" {
		if groupID := text(message["media_group_id"]); groupID != "" {
			groupKey = "reply-group:" + plan.chatID + ":" + groupID
		}
	}
	if messageKey != "" && !h.begin(messageKey) {
		logging.Debug(ctx, "unsupported reply suppressed", "reason", plan.reason)
		return ErrUpdateReplay
	}
	messageHeld := messageKey != ""
	if groupKey != "" && !h.begin(groupKey) {
		if messageHeld {
			h.end(messageKey, true)
		}
		logging.Debug(ctx, "unsupported reply suppressed", "reason", plan.reason)
		return ErrUpdateReplay
	}
	groupHeld := groupKey != ""
	logging.Emit(ctx, slog.LevelInfo, "unsupported reply rejected", logging.Event{
		Name: "telegram_update", Stage: "reply", Outcome: "rejected", ErrorCode: "UPDATE_REPLY_REJECTED",
	}, slog.String("reason", plan.reason))
	_, err := h.sendMessage(trace.WithoutRecorder(ctx), plan.chatID, plan.messageID, unsupportedReplyText)
	if messageHeld {
		h.end(messageKey, err == nil)
	}
	if groupHeld {
		h.end(groupKey, err == nil)
	}
	if err != nil {
		logging.Warn(ctx, "unsupported reply send failed", "error_class", richErrorClass(err))
		return err
	}
	return nil
}
