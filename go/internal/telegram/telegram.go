package telegram

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"xpost/internal/logging"
	"xpost/internal/model"
	"xpost/internal/progress"
	"xpost/internal/rich"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/xlink"
)

var (
	// callback: parse:<kind>:<id>[-fstprn][.trace][:comment-token]
	callbackPattern      = regexp.MustCompile(`^parse:(status|article):(\d{1,20})(-[fstprn]{1,6})?(?:\.([0-9A-HJKMNP-TV-Z]{8}))?(?::([0-9a-f]{12}))?$`)
	statusResultPattern  = regexp.MustCompile(`^xpost-s(\d{1,20})(-[fstprn]{1,6})?(?:\.([0-9A-HJKMNP-TV-Z]{8}))?$`)
	articleResultPattern = regexp.MustCompile(`^xpost-a(\d{5,20})(-[fstprn]{1,6})?(?:\.([0-9A-HJKMNP-TV-Z]{8}))?$`)
	tracePattern         = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{8}$`)
	legacyResultPattern  = regexp.MustCompile(`^xpost-(\d{1,20})$`)
	numericResultPattern = regexp.MustCompile(`^(\d{1,20})$`)
	statusLinkPattern    = regexp.MustCompile(`(?i)/status/(\d{1,20})`)
	articleLinkPattern   = regexp.MustCompile(`(?i)/(?:[A-Za-z0-9_]{1,20}/)?(?:i/)?article/(\d{5,20})`)
	bareDigitsPattern    = regexp.MustCompile(`^\d{5,20}$`)
	linkToken            = regexp.MustCompile(`(?i)\S*(?:/status/|/article/)\S*`)
	helpCommandPattern   = regexp.MustCompile(`(?i)^/(?:start|help)(?:@[a-z0-9_]+)?(?:\s|$)`)
)

const maxRichBytes = 32 * 1024

const (
	// sendAttemptTimeout allows Telegram to fetch large media. It is still
	// bounded by the worker context and by the reserve kept for a failure hint.
	sendAttemptTimeout = 120 * time.Second
	failureReserve     = 10 * time.Second
	maxDeliveryBudget  = 240 * time.Second
	failureSendTimeout = 10 * time.Second
)

// articleTranslateBudget bounds the title/body translation a `-T` delivery
// performs before rendering. The translator caches by source text, so a repeat
// request is cheap.
const articleTranslateBudget = 25 * time.Second

// maxRichChars is Telegram's documented character cap for one rich message.
// The byte guard above is stricter on purpose for the card path; the
// article-only body is budgeted in runes because CJK text runs ~3 bytes each.
const maxRichChars = 32 * 1024

const recoveryHTML = `<p><i>已恢复</i></p>`

// maxInlineQuery is Telegram's hard cap on inline_query text. Clients cut the
// query at this length before sending, so anything beyond it never reaches the
// bot and cannot be recovered; longer comments must be shortened or sent with a
// direct link message instead.
const maxInlineQuery = 256

type Config struct {
	Token      string
	PublicBase string
	Client     *http.Client
	APIBase    string
	// Traces keeps one short id per parse and the events behind it, so a report
	// can name a single message.
	Traces *trace.Store
	// SendAttemptTimeout and FailureReserve are testable overrides for the
	// final-send budget. Zero uses the production defaults.
	SendAttemptTimeout time.Duration
	FailureReserve     time.Duration
	// TextTranslatePerMin bounds inline `fy` translations per Telegram user.
	// Zero uses defaultTextTranslatePerMin.
	TextTranslatePerMin int
	// BotUsername optionally overrides getMe discovery for mention/command
	// matching (TELEGRAM_BOT_USERNAME).
	BotUsername string
	// DisableGuestQueries opts out of Telegram Guest Mode
	// (TELEGRAM_GUEST_QUERIES=0). The zero value keeps guest mode enabled.
	DisableGuestQueries bool
	// DisablePrivateAutoTranslate disables only implicit private-chat text and
	// caption translation. Explicit inline fy, /fy replies, and X parsing stay enabled.
	DisablePrivateAutoTranslate bool
	// InlineReassertDelay schedules one delayed edit of a successful inline
	// final rich message with an invisible marker at the start of its footer.
	// Telegram occasionally acknowledges the first edit while the client still
	// shows the inline placeholder; the distinct second edit forces the client
	// to apply the final content without changing any media URL. Zero disables
	// it (tests).
	InlineReassertDelay time.Duration
	// PlaceholderChatID is the private chat used once to upload the fixed A2
	// placeholder and obtain a Telegram file_id. The temporary message is deleted
	// immediately; empty disables media placeholders.
	PlaceholderChatID string
	// PlaceholderPNG is the fixed placeholder image used for inline rich cards.
	PlaceholderPNG []byte
}

type Handler struct {
	cfg Config
	svc *service.Service

	mu         sync.Mutex
	edited     map[string]time.Time
	active     map[string]bool
	gates      map[string]*editGate
	generation uint64

	commentMu sync.Mutex
	comments  map[string]commentEntry

	traceMu       sync.Mutex
	traceBindings map[string]traceBinding
	recoveryMu    sync.Mutex
	recoveries    map[string]time.Time

	fyLimiter *textTranslateLimiter

	botMu       sync.Mutex
	botUsername string
	botID       string
	botFetched  bool

	placeholderMu       sync.Mutex
	placeholderFileID   string
	placeholderFailedAt time.Time
}

type traceBinding struct {
	kind      string
	id        string
	flags     string
	comment   string
	actor     string
	messageID string
	at        time.Time
}

type apiError struct {
	method      string
	status      int
	description string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("telegram %s %d: %s", e.method, e.status, e.description)
}

func New(cfg Config, svc *service.Service) *Handler {
	if cfg.Client == nil {
		// Telegram fetches every remote image/video in a rich message before it
		// answers the edit. With four or more photos that routinely exceeded 15s,
		// so the call timed out, the user saw a failure, and a duplicate update
		// then succeeded. The handler deadline still bounds a wedged call.
		cfg.Client = &http.Client{Timeout: 120 * time.Second}
	}
	if cfg.APIBase == "" {
		cfg.APIBase = "https://api.telegram.org"
	}
	return &Handler{
		cfg: cfg, svc: svc,
		edited: map[string]time.Time{}, active: map[string]bool{},
		gates:         map[string]*editGate{},
		comments:      map[string]commentEntry{},
		traceBindings: map[string]traceBinding{},
		recoveries:    map[string]time.Time{},
		fyLimiter:     newTextTranslateLimiter(cfg.TextTranslatePerMin),
	}
}

func (h *Handler) Secret() string {
	sum := sha256.Sum256([]byte(h.cfg.Token))
	return hex.EncodeToString(sum[:])
}

func (h *Handler) ensureTrace(ctx context.Context) (context.Context, string) {
	if id := trace.ID(ctx); id != "" {
		if h.cfg.Traces != nil && trace.Retention(ctx) == "not_tracked" {
			ctx = h.cfg.Traces.Track(ctx)
		}
		return ctx, id
	}
	if h.cfg.Traces == nil {
		return ctx, ""
	}
	id := h.cfg.Traces.Start()
	return h.cfg.Traces.ToContext(ctx, id), id
}

func updateActorKey(object map[string]any) string {
	from := mapField(object["from"])
	id := botID(from["id"])
	if id == "" {
		return ""
	}
	return botFingerprint("actor", id, "")
}

func (h *Handler) bindTrace(ctx context.Context, target inlineTarget) {
	id := trace.ID(ctx)
	if id == "" || h.cfg.Traces == nil {
		return
	}
	h.traceMu.Lock()
	defer h.traceMu.Unlock()
	if h.traceBindings == nil {
		h.traceBindings = map[string]traceBinding{}
	}
	if len(h.traceBindings) > 600 {
		for key, binding := range h.traceBindings {
			if time.Since(binding.at) > time.Hour {
				delete(h.traceBindings, key)
			}
		}
		if len(h.traceBindings) > 600 {
			for key := range h.traceBindings {
				delete(h.traceBindings, key)
				break
			}
			logging.Warn(ctx, "trace binding evicted", "reason", "capacity",
				"trace_retention", trace.Retention(ctx))
		}
	}
	h.traceBindings[id] = traceBinding{
		kind: target.kind, id: target.id, flags: target.flagSuffix(),
		comment: target.comment, actor: target.actor, at: time.Now(),
	}
}

func logTraceLineage(ctx context.Context, lineage, reason string) {
	if reason == "" {
		return
	}
	logging.Emit(ctx, slog.LevelInfo, "trace binding rejected", logging.Event{
		Name: "trace_lineage", Stage: "resolve", Outcome: lineage, ErrorCode: "TRACE_BINDING_REJECTED",
	}, slog.String("reason", reason), slog.String("trace_retention", trace.Retention(ctx)))
}

// resolveTrace accepts an embedded trace only when it is live and bound to the
// same actor, target, flags, comment and inline message. Rejected bindings do
// not mutate stored state; callers log only the bounded reason category.
func (h *Handler) resolveTrace(ctx context.Context, id string, target inlineTarget, tokenComment, messageID string) (context.Context, string, bool, string) {
	id = strings.TrimSpace(id)
	if !validTraceID(id) {
		ctx, _ = h.ensureTrace(ctx)
		return ctx, "", false, "invalid_reference"
	}
	h.traceMu.Lock()
	binding, ok := h.traceBindings[id]
	reason := ""
	switch {
	case !ok:
		reason = "binding_missing"
	case target.actor == "" || binding.actor == "" || binding.actor != target.actor:
		reason = "actor_mismatch"
	case binding.kind != target.kind || binding.id != target.id || binding.flags != target.flagSuffix():
		reason = "target_mismatch"
	case binding.messageID != "" && (messageID == "" || binding.messageID != messageID):
		reason = "message_mismatch"
	case tokenComment != "" && binding.comment != "" && tokenComment != binding.comment:
		reason = "comment_mismatch"
	}
	if reason == "" && h.cfg.Traces != nil {
		if _, live := h.cfg.Traces.Lookup(id); !live {
			reason = "expired"
		}
	}
	if reason == "" && binding.messageID == "" {
		if messageID == "" {
			reason = "message_missing"
		} else {
			binding.messageID = messageID
			h.traceBindings[id] = binding
		}
	}
	h.traceMu.Unlock()
	if reason != "" {
		ctx, _ = h.ensureTrace(ctx)
		return ctx, "", false, reason
	}
	if h.cfg.Traces != nil {
		ctx = h.cfg.Traces.ToContext(ctx, id)
	}
	comment := binding.comment
	if tokenComment != "" {
		comment = tokenComment
	}
	return ctx, comment, true, ""
}

func (h *Handler) beginRecoveryOwner(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active[key] {
		return false
	}
	h.active[key] = true
	return true
}

func (h *Handler) beginRecovery(key string) bool {
	h.recoveryMu.Lock()
	defer h.recoveryMu.Unlock()
	if h.recoveries == nil {
		h.recoveries = map[string]time.Time{}
	}
	if at, ok := h.recoveries[key]; ok && time.Since(at) < 10*time.Minute {
		return false
	}
	if len(h.recoveries) > 200 {
		for candidate, at := range h.recoveries {
			if time.Since(at) > 10*time.Minute {
				delete(h.recoveries, candidate)
			}
		}
		if len(h.recoveries) > 200 {
			for candidate := range h.recoveries {
				delete(h.recoveries, candidate)
				break
			}
		}
	}
	h.recoveries[key] = time.Now()
	return true
}

// Handle accepts the map format used by direct callers. Webhook workers call
// HandleUpdate with the envelope selected by DecodeUpdate.
func (h *Handler) Handle(ctx context.Context, raw map[string]any) error {
	err, outcome := h.HandleWithOutcome(ctx, raw)
	if outcome == "ignored" || outcome == "replayed" || outcome == "guest_answer_failed" {
		return nil
	}
	return err
}

// HandleWithOutcome preserves intentional worker outcomes for queue telemetry;
// Handle keeps the historical nil result for direct callers of ignored/replayed
// updates.
func (h *Handler) HandleWithOutcome(ctx context.Context, raw map[string]any) (error, string) {
	kinds := [...]UpdateKind{UpdateGuestMessage, UpdateMessage, UpdateCallbackQuery, UpdateChosenInlineResult, UpdateInlineQuery}
	for _, kind := range kinds {
		payload, _ := raw[string(kind)].(map[string]any)
		if payload != nil {
			err := h.handleUpdate(ctx, text(raw["update_id"]), kind, payload)
			switch err {
			case nil:
				return nil, "completed"
			case ErrUpdateIgnored:
				return err, "ignored"
			case ErrUpdateReplay:
				return err, "replayed"
			case errGuestPlaceholderFailed:
				return err, "guest_answer_failed"
			case errGuestRejectFailed:
				return err, "guest_reject_failed"
			default:
				return err, "failed"
			}
		}
	}
	return ErrUpdateIgnored, "ignored"
}

func (h *Handler) HandleUpdate(ctx context.Context, update Update) error {
	return h.handleUpdate(ctx, strconv.FormatInt(update.ID, 10), update.Kind, update.Payload)
}

func (h *Handler) handleUpdate(ctx context.Context, id string, kind UpdateKind, payload map[string]any) error {
	// Telegram can retry an accepted update if its HTTP response is lost.
	if id != "" {
		key := "update:" + id
		if !h.begin(key) {
			trace.Log(ctx, "dedup", "duplicate update suppressed")
			return ErrUpdateReplay
		}
		defer h.end(key, true)
	}
	switch kind {
	case UpdateGuestMessage:
		if h.cfg.DisableGuestQueries {
			return ErrUpdateIgnored
		}
		return h.handleGuestUpdate(ctx, payload)
	case UpdateMessage:
		plan := h.classifyMessage(ctx, payload)
		switch plan.action {
		case messageIgnore:
			return ErrUpdateIgnored
		case messageReplyReject:
			return h.rejectUnsupportedReply(ctx, payload, plan)
		}
		ctx, _ = h.ensureTrace(ctx)
		logUpdateDetail(ctx, kind, payload)
		return h.handleMessage(ctx, payload, plan)
	case UpdateCallbackQuery:
		return h.handleCallback(ctx, payload)
	case UpdateChosenInlineResult:
		return h.handleChosen(ctx, payload)
	case UpdateInlineQuery:
		ctx, _ = h.ensureTrace(ctx)
		logUpdateDetail(ctx, kind, payload)
		return h.handleInline(ctx, payload)
	default:
		return ErrUpdateIgnored
	}
}

// logUpdateDetail records only the update shape. Raw ids, links and user text
// stay out of the process log; the trace store carries the stage events.
func logUpdateDetail(ctx context.Context, kind UpdateKind, payload map[string]any) {
	queryLen := 0
	switch kind {
	case UpdateInlineQuery:
		queryLen = len([]rune(strings.TrimSpace(text(payload["query"]))))
	case UpdateMessage, UpdateGuestMessage:
		queryLen = len([]rune(text(payload["text"])))
	}
	trace.Log(ctx, "update", "kind=%s query_len=%d", kind, queryLen)
	logging.Debug(ctx, "webhook update", "kind", kind, "query_len", queryLen)
}

// Inline results must appear immediately: Telegram clients stop showing the
// result list when a bot waits for upstream parsing. The temporary keyboard is
// what makes chosen_inline_result carry inline_message_id; as soon as the user
// sends it, handleChosen clears the keyboard and auto-parses. Clicking the
// button remains a fallback, but is never required.
func (h *Handler) handleInline(ctx context.Context, inline map[string]any) error {
	queryID := text(inline["id"])
	rawQuery := text(inline["query"])
	// Explicit `fy` keeps its legacy behavior even for links/flags. Without it,
	// a valid X query must stay on the parse/card lane; anything else is text.
	if source, translate := textTranslateQuerySource(rawQuery); translate {
		return h.answerTextTranslateInline(ctx, inline, queryID, rawQuery, source)
	}
	raw := strings.TrimSpace(rawQuery)
	target, ok := parseInlineTarget(raw)
	if queryID == "" || !ok {
		return h.answerInline(ctx, queryID, []any{})
	}
	link := linkOnly(raw)
	if link == "" {
		link = deliveryTarget{kind: target.kind, id: target.id}.sourceLink()
	}
	inlineTrace := trace.ID(ctx)
	target.trace = inlineTrace
	target.actor = updateActorKey(inline)
	h.bindTrace(ctx, target)
	// Telegram truncates the query at 256 characters before we ever see it. Say
	// so instead of silently rendering a clipped comment.
	if len([]rune(raw)) >= maxInlineQuery {
		return h.answerInline(ctx, queryID, []any{inlineHintResult(target)})
	}
	// Start with a lightweight placeholder card, then move that same message
	// through the progress animation and finally to the full card. Telegram only
	// returns inline_message_id for inline messages with a keyboard, so the URL
	// button is transport-only and is cleared as soon as the chosen result arrives.
	message := placeholderHTML(link, inlineTrace)
	richMessage := map[string]any{"html": message}
	if fileID := h.placeholderMediaID(ctx); fileID != "" {
		message = placeholderCardHTML(link, inlineTrace)
		richMessage["html"] = message
		richMessage["media"] = placeholderMedia(fileID)
	}
	content := map[string]any{"rich_message": richMessage}
	result := map[string]any{
		"type":                  "article",
		"id":                    target.resultID(),
		"title":                 "XPost · 生成富文本消息",
		"description":           "发送后自动解析。",
		"input_message_content": content,
	}
	// Telegram rejects remote media inside inline rich messages. The A2 image is
	// uploaded once to Telegram and referenced by file_id; the same URL remains
	// the inline result thumbnail for the menu preview.
	if placeholderURL := h.placeholderCardURL(); placeholderURL != "" {
		result["thumbnail_url"] = placeholderURL
	}
	if link != "" {
		result["reply_markup"] = map[string]any{
			"inline_keyboard": [][]map[string]string{{{
				"text": "查看原帖", "url": link,
			}}},
		}
	}
	trace.Log(ctx, "inline", "answered kind=%s flags=%s comment_len=%d",
		target.kind, target.flagSuffix(), len([]rune(target.comment)))
	started := time.Now()
	err := h.answerInline(ctx, queryID, []any{result})
	logging.Info(ctx, "inline answered", "kind", target.kind, "flags", target.flagSuffix(),
		"bytes", len(message), "progress", strings.Contains(message, "%"),
		"duration_ms", time.Since(started).Milliseconds(), "ok", err == nil)
	if err != nil {
		logging.Warn(ctx, "inline answer failed", "kind", target.kind, "flags", target.flagSuffix())
		trace.Log(ctx, "inline-error", "telegram request failed")
	}
	return err
}

// inlineHintResult explains the 256-character cap. It keeps the same result id
// so the user can still send the post with a shorter comment.
func inlineHintResult(target inlineTarget) map[string]any {
	return map[string]any{
		"type":        "article",
		"id":          target.resultID(),
		"title":       "XPost · 评论过长",
		"description": "Telegram inline 输入框最多 256 字符，超出部分收不到。",
		"input_message_content": map[string]any{
			"message_text":         "评论超过 Telegram 的 256 字符上限，已截断。\n\n请缩短评论后重新发送。",
			"link_preview_options": map[string]any{"is_disabled": true},
		},
	}
}

type inlineTarget struct {
	kind            string
	id              string
	comment         string
	trace           string
	actor           string
	textSource      string
	noFather        bool
	noSon           bool
	translationOnly bool
	noMedia         bool
	photo           bool
	refresh         bool
}

// view maps the query flags onto the thread view the card and the rich message
// share, so both drop exactly the same parts.
func (t inlineTarget) view() model.View {
	return model.View{NoFather: t.noFather, NoSon: t.noSon, TranslationOnly: t.translationOnly, NoMedia: t.noMedia}
}

// cardURL points at the card variant matching this target; the query string is
// part of the URL so Telegram's own preview cache cannot serve a stale shape.
// withQuery appends a query pair, choosing ? or & for the existing URL.
func withQuery(url, pair string) string {
	if strings.Contains(url, "?") {
		return url + "&" + pair
	}
	return url + "?" + pair
}

func (h *Handler) placeholderCardURL() string {
	base := strings.TrimRight(strings.TrimSpace(h.cfg.PublicBase), "/")
	if base == "" {
		return ""
	}
	return base + "/api/card/placeholder"
}

func (h *Handler) cardURL(id string, view model.View) string {
	url := strings.TrimRight(h.cfg.PublicBase, "/") + "/api/card/" + id
	var params []string
	if view.NoFather {
		params = append(params, "noFather=1")
	}
	if view.NoSon {
		params = append(params, "noSon=1")
	}
	if view.TranslationOnly {
		params = append(params, "translationOnly=1")
	}
	if view.NoMedia {
		params = append(params, "noMedia=1")
	}
	if len(params) == 0 {
		return url
	}
	return url + "?" + strings.Join(params, "&")
}

// telegramCardURL isolates Telegram rich cards from web/OG cards. Cards
// used without a full media fold add noFold=1 to link omissions to the source.
func (h *Handler) telegramCardURL(id string, view model.View) string {
	return withQuery(h.cardURL(id, view), "telegram=album")
}

// tweetHasMultiAlbumMedia reports whether any card node hides media in the
// fold: more than one original photo or more than one GIF on any node, or a
// standalone post over the three-item media cap. Those albums are omitted from
// the export card and live only in the fold, so a timeout must try cardless rich
// with media before falling back to a no-fold single card.
func tweetHasMultiAlbumMedia(tweet *model.Tweet) bool {
	seen := map[*model.Tweet]bool{}
	var walk func(*model.Tweet) bool
	walk = func(current *model.Tweet) bool {
		if current == nil || seen[current] {
			return false
		}
		seen[current] = true
		photos, gifs := 0, 0
		for _, item := range current.Media {
			switch strings.ToLower(item.Type) {
			case "video":
			case "gif":
				gifs++
			default:
				photos++
			}
		}
		if photos > 1 || gifs > 1 || (current.Standalone && len(current.Media) > 3) {
			return true
		}
		return walk(current.Parent) || walk(current.Quote)
	}
	return walk(tweet)
}

func (t inlineTarget) resultID() string {
	prefix := "s"
	if t.kind == "article" {
		prefix = "a"
	}
	result := "xpost-" + prefix + t.id + t.flagSuffix()
	if validTraceID(t.trace) {
		result += "." + t.trace
	}
	return result
}

func validTraceID(value string) bool {
	return tracePattern.MatchString(strings.TrimSpace(value))
}

// flagSuffix keeps inline result ids distinct per view: Telegram caches results
// by id, so "-f" and plain queries must not collide.
func (t inlineTarget) flagSuffix() string {
	suffix := ""
	if t.noFather {
		suffix += "f"
	}
	if t.noSon {
		suffix += "s"
	}
	if t.translationOnly {
		suffix += "t"
	}
	if t.photo {
		suffix += "p"
	}
	if t.refresh {
		suffix += "r"
	}
	if t.noMedia {
		suffix += "n"
	}

	if suffix == "" {
		return ""
	}
	return "-" + suffix
}

func (t inlineTarget) callbackData() string {
	data := "parse:" + t.kind + ":" + t.id
	if t.noFather || t.noSon || t.translationOnly || t.photo || t.refresh || t.noMedia {
		data += t.flagSuffix()
	}
	if validTraceID(t.trace) {
		data += "." + t.trace
	}
	return data
}

func parseInlineTarget(raw string) (inlineTarget, bool) {
	query, comment, flags := splitQueryFlags(raw)
	target := inlineTarget{
		comment: comment, noFather: flags.noFather, noSon: flags.noSon,
		translationOnly: flags.translationOnly, noMedia: flags.noMedia,
		photo: flags.photo, refresh: flags.refresh,
	}
	if match := statusLinkPattern.FindStringSubmatch(query); len(match) == 2 {
		target.kind, target.id = "status", match[1]
		return target, true
	}
	if match := articleLinkPattern.FindStringSubmatch(query); len(match) == 2 {
		target.kind, target.id = "article", match[1]
		return target, true
	}
	if trimmed := strings.TrimSpace(query); bareDigitsPattern.MatchString(trimmed) {
		target.kind, target.id = "status", trimmed
		return target, true
	}
	return inlineTarget{}, false
}

type commentEntry struct {
	text string
	at   time.Time
}

func (h *Handler) rememberComment(target inlineTarget) string {
	comment := strings.TrimSpace(target.comment)
	if comment == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(target.kind + "\x00" + target.id + "\x00" + comment))
	token := hex.EncodeToString(sum[:6])
	h.commentMu.Lock()
	if h.comments == nil {
		h.comments = map[string]commentEntry{}
	}
	if len(h.comments) >= 500 {
		for key := range h.comments {
			delete(h.comments, key)
			break
		}
	}
	h.comments[token] = commentEntry{text: comment, at: time.Now()}
	h.commentMu.Unlock()
	return token
}

func (h *Handler) lookupComment(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	h.commentMu.Lock()
	defer h.commentMu.Unlock()
	entry, ok := h.comments[token]
	if !ok {
		return ""
	}
	if time.Since(entry.at) > time.Hour {
		delete(h.comments, token)
		return ""
	}
	return entry.text
}

func (h *Handler) handleCallback(ctx context.Context, callback map[string]any) error {
	callbackID := text(callback["id"])
	ack := func() {
		if callbackID != "" {
			if err := h.request(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": callbackID}); err != nil {
				logging.Warn(ctx, "callback ack failed", "error_class", richErrorClass(err))
			}
		}
	}
	match := callbackPattern.FindStringSubmatch(text(callback["data"]))
	if len(match) < 3 {
		ctx, _ = h.ensureTrace(ctx)
		logUpdateDetail(ctx, UpdateCallbackQuery, callback)
		ack()
		trace.Log(ctx, "callback", "ignored invalid callback data")
		return ErrUpdateIgnored
	}
	inlineMessageID := text(callback["inline_message_id"])
	if inlineMessageID == "" {
		ctx, _ = h.ensureTrace(ctx)
		logUpdateDetail(ctx, UpdateCallbackQuery, callback)
		ack()
		trace.Log(ctx, "callback", "ignored without inline message id")
		return ErrUpdateIgnored
	}
	token := ""
	if len(match) > 5 {
		token = match[5]
	}
	comment := ""
	if token != "" {
		comment = h.lookupComment(token)
	}
	flags := parseFlagSuffix(match[3])
	target := inlineTarget{kind: match[1], id: match[2], comment: comment, trace: match[4],
		noFather: flags.noFather, noSon: flags.noSon,
		translationOnly: flags.translationOnly, noMedia: flags.noMedia,
		photo: flags.photo, refresh: flags.refresh}
	target.actor = updateActorKey(callback)
	resolvedCtx, resolvedComment, resolved, lineageReason := h.resolveTrace(ctx, match[4], target, comment, inlineMessageID)
	ctx = resolvedCtx
	if resolved {
		target.comment = resolvedComment
	} else {
		ctx, _ = h.ensureTrace(ctx)
		target.trace = trace.ID(ctx)
		h.bindTrace(ctx, target)
	}
	lineage := "fresh"
	if resolved {
		lineage = "bound"
	}
	trace.Log(ctx, "callback", "lineage=%s reason=%s", lineage, lineageReason)
	logTraceLineage(ctx, lineage, lineageReason)
	logUpdateDetail(ctx, UpdateCallbackQuery, callback)
	ack()
	// A button carrying a comment token that has expired must not silently
	// rebuild the post without the user's comment. If the binding kept it, use
	// it; otherwise leave the existing message alone.
	if token != "" && target.comment == "" {
		trace.Log(ctx, "recovery", "comment token expired; skipped")
		return ErrUpdateIgnored
	}
	h.mu.Lock()
	_, finalAlready := h.edited[inlineMessageID]
	h.mu.Unlock()
	traceKey := match[4]
	if !validTraceID(traceKey) {
		traceKey = "legacy"
	}
	key := "recovery:" + inlineMessageID + "|" + target.kind + ":" + target.id + target.flagSuffix() + "|" + traceKey
	if !h.beginRecoveryOwner(inlineMessageID) {
		trace.Log(ctx, "recovery", "callback lost ownership")
		return ErrUpdateReplay
	}
	if !h.beginRecovery(key) {
		h.end(inlineMessageID, false)
		trace.Log(ctx, "recovery", "duplicate callback suppressed")
		return ErrUpdateReplay
	}
	trace.Log(ctx, "recovery", "callback accepted")
	err := h.deliver(ctx, deliveryTarget{
		inlineMessageID: inlineMessageID,
		kind:            target.kind,
		id:              target.id,
		comment:         target.comment,
		noFather:        target.noFather,
		noSon:           target.noSon,
		translationOnly: target.translationOnly,
		noMedia:         target.noMedia,
		photo:           target.photo,
		refresh:         target.refresh,
		quiet:           true,
		recovery:        finalAlready,
	})
	h.end(inlineMessageID, err == nil)
	return err
}

func (h *Handler) handleChosen(ctx context.Context, chosen map[string]any) error {
	inlineMessageID := text(chosen["inline_message_id"])
	if inlineMessageID == "" {
		ctx, _ = h.ensureTrace(ctx)
		logUpdateDetail(ctx, UpdateChosenInlineResult, chosen)
		trace.Log(ctx, "chosen", "ignored without inline message id")
		return ErrUpdateIgnored // Inline messages without a keyboard cannot be edited.
	}
	if IsTextTranslateChosen(chosen) {
		return h.handleChosenTextTranslate(ctx, chosen, inlineMessageID)
	}
	target, ok := chosenTarget(chosen)
	if !ok {
		ctx, _ = h.ensureTrace(ctx)
		logUpdateDetail(ctx, UpdateChosenInlineResult, chosen)
		trace.Log(ctx, "chosen", "ignored invalid result id")
		return ErrUpdateIgnored
	}
	query, _ := splitQuery(text(chosen["query"]))
	link := linkOnly(query)
	target.actor = updateActorKey(chosen)
	resolvedCtx, resolvedComment, resolved, lineageReason := h.resolveTrace(ctx, target.trace, target, target.comment, inlineMessageID)
	ctx = resolvedCtx
	if resolved {
		target.comment = resolvedComment
	} else {
		ctx, _ = h.ensureTrace(ctx)
		target.trace = trace.ID(ctx)
		h.bindTrace(ctx, target)
	}
	logUpdateDetail(ctx, UpdateChosenInlineResult, chosen)
	lineage := "fresh"
	if resolved {
		lineage = "bound"
	}
	trace.Log(ctx, "chosen", "lineage=%s reason=%s flags=%s comment_len=%d", lineage, lineageReason, target.flagSuffix(), len([]rune(target.comment)))
	logTraceLineage(ctx, lineage, lineageReason)
	return h.deliver(ctx, deliveryTarget{
		inlineMessageID: inlineMessageID, kind: target.kind, id: target.id,
		comment: target.comment, noFather: target.noFather, noSon: target.noSon,
		translationOnly: target.translationOnly, noMedia: target.noMedia,
		photo: target.photo, refresh: target.refresh, link: link,
		placeholderCard: true,
	})
}

func (h *Handler) handleMessage(ctx context.Context, message map[string]any, plan messagePlan) error {
	// The same user message can arrive twice (webhook retry, update replay).
	// Without this guard the retry sends a second 12% placeholder even though
	// the first delivery already edited the message to the final rich text.
	messageKey := "message:" + plan.chatID + ":" + plan.messageID
	if !h.begin(messageKey) {
		trace.Log(ctx, "dedup", "duplicate message suppressed")
		return ErrUpdateReplay
	}
	defer h.end(messageKey, true)
	switch plan.action {
	case messageHelp:
		_, err := h.sendMessage(ctx, plan.chatID, plan.messageID, helpText())
		return err
	case messageDirect:
		raw := directMessageText(message)
		query, comment, flags := splitQueryFlags(strings.TrimSpace(raw))
		if query == "" {
			return nil
		}
		if token := linkToken.FindString(query); token != "" {
			query = strings.TrimLeft(trimURLToken(token), "([{（【「『“‘")
		}
		return h.deliverMessageQuery(ctx, plan.chatID, plan.messageID, query, comment, flags)
	case messageTranslateDirect:
		return h.handleMessageTranslateDirect(ctx, message, plan)
	case messageTranslateReply:
		return h.handleMessageTranslateReply(ctx, message, plan)
	case messageReplyParse:
		// Reply triggers always use the default view and ignore flags in the
		// trigger message.
		return h.deliverMessageQuery(ctx, plan.chatID, plan.messageID, plan.link.link, "", queryFlags{})
	default:
		return nil
	}
}

// deliverMessageQuery reuses the existing Resolve/placeholder/deliver flow for
// direct messages and supported reply-trigger targets.
func (h *Handler) deliverMessageQuery(ctx context.Context, chatID, replyTo, query, comment string, flags queryFlags) error {
	input, _ := xlink.Parse(query)
	id, err := h.svc.Resolve(ctx, query)
	if err != nil {
		if looksLikeTweetLink(query) {
			kind := linkKind(query)
			reason := "链接中的推文 ID 无法识别"
			if kind == "article" {
				reason = "文章链接无法解析，请发送文章所在帖子的链接"
			}
			// deliver was never reached, so this failure needs a trace of its
			// own; every failure message must carry a #id the user can report.
			if h.cfg.Traces != nil && trace.ID(ctx) == "" {
				ctx = h.cfg.Traces.ToContext(ctx, h.cfg.Traces.Start())
			}
			result, noticeErr := h.sendRich(ctx, chatID, replyTo,
				failureTextWithCode(ctx, deliveryTarget{kind: kind, link: query}, reason))
			logTelegramNotice(ctx, failureCode(reason), result, noticeErr)
		}
		return nil
	}
	// Send one editable placeholder, which carries the progress frames of a slow
	// parse and is then replaced with the final Rich Message.
	if h.cfg.Traces != nil && trace.ID(ctx) == "" {
		ctx = h.cfg.Traces.ToContext(ctx, h.cfg.Traces.Start())
	}
	placeholder, err := h.sendRich(ctx, chatID, replyTo,
		waitingHTML(linkOnly(query), trace.ID(ctx)))
	if err != nil {
		return h.sendDirectRich(ctx, chatID, replyTo, input.Kind, id, comment, queryFlagsView(flags))
	}
	placeholderID := text(placeholder["message_id"])
	if placeholderID == "" {
		return h.sendDirectRich(ctx, chatID, replyTo, input.Kind, id, comment, queryFlagsView(flags))
	}
	target := deliveryTarget{
		chatID: chatID, messageID: placeholderID, kind: input.Kind, id: input.ID,
		comment: comment, noFather: flags.noFather, noSon: flags.noSon,
		translationOnly: flags.translationOnly, noMedia: flags.noMedia,
		photo: flags.photo, refresh: flags.refresh, link: query,
	}
	return h.deliver(ctx, target)
}

type deliveryTarget struct {
	inlineMessageID string
	chatID          string
	messageID       string
	kind            string
	id              string
	// link is the URL the user sent, echoed verbatim on failure so they can
	// reprocess that exact link elsewhere.
	link            string
	comment         string
	noFather        bool
	noSon           bool
	translationOnly bool
	noMedia         bool
	photo           bool
	refresh         bool
	// quiet updates an already delivered message in place: no progress
	// animation, and no 60s same-message guard (a fast reply must still apply).
	quiet bool
	// recovery is a deliberate one-shot rewrite of an already-final message.
	// It appends a visible marker so Telegram cannot answer not_modified.
	recovery bool
	// placeholderCard means the message was sent with the A2 image, so progress
	// frames keep it instead of collapsing the message to text.
	placeholderCard bool
}

func targetFlagSuffix(t deliveryTarget) string {
	return inlineTarget{
		noFather: t.noFather, noSon: t.noSon, translationOnly: t.translationOnly,
		noMedia: t.noMedia, photo: t.photo, refresh: t.refresh,
	}.flagSuffix()
}

func (t deliveryTarget) view() model.View {
	return model.View{
		NoFather: t.noFather, NoSon: t.noSon, TranslationOnly: t.translationOnly,
		NoMedia: t.noMedia,
	}
}

// deliveryMode names where the message lives, for log correlation.
func deliveryMode(target deliveryTarget) string {
	if target.inlineMessageID != "" {
		return "inline"
	}
	return "chat"
}

// isHelpCommand matches the bot commands Telegram clients send on first contact,
// including /start@bot and /help@bot.
func isHelpCommand(raw string) bool {
	return helpCommandPattern.MatchString(strings.TrimSpace(raw))
}

// helpText documents every flag. It is deliberately short: Telegram shows it in
// one message, and a wall of text is what prompts people to guess instead.
func helpText() string {
	return strings.Join([]string{
		"XPost · 把 X 帖子变成可读的卡片和文章",
		"",
		"用法：发送帖子链接（或纯数字 ID），可以附加参数：",
		"",
		"  -f  不取父帖（father）",
		"  -s  不取引用子帖（son）",
		"  -t  仅显示译文（translation，-T 同义，不区分大小写）",
		"  -n  无图模式，不显示帖子配图与预览图（no-media）",
		"  -p  只发送图片卡片（photo）",
		"  -r  跳过缓存重新解析（refresh）",
		"",
		"参数放在链接前或后都可以，空格分隔；不区分大小写，",
		"可以任意组合、顺序无关：-fs、-ft、-fn、-pt、-fst、-fpst、-r。",
		"",
		"长文章会显示折叠摘要和全文链接。",
		"链接后面的文字会成为评论，显示在消息末尾。",
		"",
		"回复一条含单个 X 链接的纯文字消息并 @我（私聊可省略 @），即可解析被回复的消息；",
		"群/超级群必须显式 @我；Guest Mode 需已开启且 Bot 已绑定 Fragment 用户名，开启后无需入群也能同样解析。",
		"直接 @我发链接、无回复，或空消息/非 X/多链接/媒体/转发/机器人等不支持的消息会返回统一提示。",
		"私聊直接发送或转发的文本/媒体说明（caption）默认自动翻译为简体中文，无需加 fy；部署者可用 TELEGRAM_PRIVATE_AUTO_TRANSLATE=0 关闭该隐式入口。",
		"群组里回复一条消息并发送 /fy（或 /fy@bot）即可翻译被回复的文本/说明。",
		"翻译正文会发送给部署者配置的第三方 Provider 回退链；各 Provider 的处理与留存按相应服务条款。服务只在进程内存保留翻译缓存、失败冷却和诊断事件，重启后清空。显式 fy、/fy 与 X 链接解析不受私聊开关影响。",
		"inline 输入 @我 <文本> 直接翻译为简体中文（fy <文本> 仍兼容）；",
		"inline 输入 @我 X 链接（可带 -T/-P 等参数，前置/后置均可）仍解析为卡片。",
		"inline 输入框最多 256 字符，超长评论会被截断，请缩短后再发；",
		"需要翻译较长文本请私聊发送、转发消息，或回复消息发送 /fy。",
	}, "\n")
}

// inlineHelpText is the /help text for a message that the user, not the bot,
// appears to send: "@我" would then point at the user, so name the bot.
func inlineHelpText(username string) string {
	if username == "" {
		username = "bot"
	}
	return strings.NewReplacer(
		"/fy@bot", "/fy@"+username,
		"@我 ", "@"+username+" ",
		"@我发", "@"+username+" 发",
		"@我", "@"+username,
	).Replace(helpText())
}

// articlePermalink is the canonical article URL used by the inline teaser.
func articlePermalink(tweet *model.Tweet, fallbackID string) string {
	if tweet != nil && tweet.Article != nil {
		if id := strings.TrimSpace(tweet.Article.ID); id != "" {
			return "https://x.com/i/article/" + id
		}
	}
	return "https://x.com/i/article/" + strings.TrimSpace(fallbackID)
}

func shortErr(err error) string {
	message := strings.TrimSpace(err.Error())
	if len([]rune(message)) > 120 {
		return string([]rune(message)[:120]) + "…"
	}
	return message
}

// errSessionClosed means a newer delivery owns this message, or the final edit
// has already replaced it. Progress callers must treat it as "drop".
var errSessionClosed = errors.New("delivery session closed")

// progressEditTimeout bounds one progress HTTP call. Telegram's client timeout
// is 120s, but a progress edit must never hold the final result for that long.
// Giving up early is not free either: Telegram may still apply an abandoned edit
// after the final one (see editGate.uncertain), so allow a slow edit to answer.
const progressEditTimeout = 5 * time.Second

// progressRepairDelays spaces the checks that undo an abandoned progress edit
// which Telegram applied after the final message. They are dense at first, when
// a late edit is most likely, and cover about 30 seconds in total.
var progressRepairDelays = []time.Duration{
	time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second, 10 * time.Second, 10 * time.Second,
}

// inlineReassertTimeout bounds the delayed confirmation edit after a final
// inline rich or photo message has already succeeded.
const inlineReassertTimeout = 10 * time.Second

// editGate serializes all writes to one Telegram message. Progress edits and
// final edits take the same write lock, so a final edit cannot race an older
// progress edit. finalizing is set before the final HTTP call; any progress
// edit that arrives afterwards is rejected, unless Telegram definitively refused
// that final edit and the message therefore still shows progress.
type editGate struct {
	mu         sync.Mutex
	write      sync.Mutex
	generation uint64
	finalizing bool
	closed     bool
	owners     int
	// uncertain is set when a progress edit ended without an answer from
	// Telegram. The lock orders our requests, not their effects: such an edit
	// can still be applied after the final one. It lives on the gate because a
	// newer delivery of the same message is exposed to it as well.
	uncertain bool
}

type deliverySession struct {
	gate          *editGate
	generation    uint64
	key           string
	stateMu       sync.Mutex
	finalAttempts int
	failureNotice string
	// lastFinal repeats the newest final edit that Telegram accepted.
	lastFinal func(context.Context) error
	// finalUnknown is set when a final edit ended without an answer.
	finalUnknown bool
}

// newSession claims the current generation for a delivery. A later delivery
// for the same message gets a newer generation; older sessions can no longer
// write, even if their progress goroutine is still alive.
func (h *Handler) newSession(key string) *deliverySession {
	h.mu.Lock()
	h.generation++
	generation := h.generation
	if h.gates == nil {
		h.gates = map[string]*editGate{}
	}
	gate := h.gates[key]
	if gate == nil {
		gate = &editGate{}
		h.gates[key] = gate
	}
	// Keep h.mu across the gate update. Two sessions for the same key must
	// install their generations in the same order as they were allocated;
	// otherwise the older session can win the gate after the newer one.
	// Lock order everywhere is h.mu -> gate.mu, then gate.write -> gate.mu.
	gate.mu.Lock()
	gate.generation = generation
	gate.finalizing = false
	gate.closed = false
	gate.owners++
	gate.mu.Unlock()
	h.mu.Unlock()
	return &deliverySession{gate: gate, generation: generation, key: key}
}

// progress sends one non-final edit. The write lock is held across the HTTP
// call, so a final edit waits for it (bounded by progressEditTimeout) instead
// of allowing Telegram to apply the two requests out of order.
func (s *deliverySession) progress(ctx context.Context, fn func(context.Context) error) error {
	if s == nil {
		return fn(ctx)
	}
	s.gate.write.Lock()
	defer s.gate.write.Unlock()

	s.gate.mu.Lock()
	open := s.gate.generation == s.generation && !s.gate.finalizing && !s.gate.closed
	s.gate.mu.Unlock()
	if !open {
		return errSessionClosed
	}

	editCtx, cancel := context.WithTimeout(ctx, progressEditTimeout)
	defer cancel()
	err := fn(editCtx)
	if editUnanswered(err) {
		s.gate.mu.Lock()
		s.gate.uncertain = true
		s.gate.mu.Unlock()
	}
	return err
}

// editRejected reports that Telegram answered and did not apply the edit.
func editRejected(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.status < http.StatusInternalServerError && !isNotModified(err)
}

// editUnanswered reports that an edit may or may not have been applied, now or
// later: a timeout, a broken connection, a gateway error or an unreadable reply.
func editUnanswered(err error) bool {
	return err != nil && !isNotModified(err) && !editRejected(err) && !isSessionClosed(err)
}

// final marks progress closed before sending the result. The final write lock is
// held across the HTTP call; a progress edit already in flight completes first,
// and every progress edit behind it is rejected by the finalizing check.
func (s *deliverySession) final(ctx context.Context, fn func(context.Context) error) error {
	if s == nil {
		return fn(ctx)
	}
	s.gate.write.Lock()
	defer s.gate.write.Unlock()

	s.gate.mu.Lock()
	if s.gate.generation != s.generation || s.gate.closed {
		s.gate.mu.Unlock()
		return errSessionClosed
	}
	s.gate.finalizing = true
	s.gate.mu.Unlock()
	s.stateMu.Lock()
	s.finalAttempts++
	s.stateMu.Unlock()
	err := fn(ctx)
	switch {
	case err == nil || isNotModified(err):
		s.setLastFinal(fn)
	case editUnanswered(err):
		s.stateMu.Lock()
		s.finalUnknown = true
		s.stateMu.Unlock()
	default:
		// Rejected, so the message still shows progress and a retry frame is
		// safe, unless an earlier final may yet be applied or Telegram asked us
		// to slow down.
		s.stateMu.Lock()
		unknown := s.finalUnknown
		s.stateMu.Unlock()
		if _, limited := rateLimitWait(err); !limited && !unknown {
			s.gate.mu.Lock()
			if s.gate.generation == s.generation {
				s.gate.finalizing = false
			}
			s.gate.mu.Unlock()
		}
	}
	return err
}

func (s *deliverySession) setLastFinal(fn func(context.Context) error) {
	s.stateMu.Lock()
	s.lastFinal = fn
	s.stateMu.Unlock()
}

// repairEdit returns the edit that restores the final message, or nil when no
// progress edit can overwrite it. A failure notice is not worth restoring when
// the real result may have been applied in the meantime.
func (s *deliverySession) repairEdit(success bool) func(context.Context) error {
	s.gate.mu.Lock()
	uncertain := s.gate.uncertain
	s.gate.mu.Unlock()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if !uncertain || (!success && s.finalUnknown) {
		return nil
	}
	return s.lastFinal
}

// settle ends a delivery's ownership of its message. If a progress edit went
// unanswered, it first repeats the final edit a few times: Telegram answers
// "message is not modified" while the final message is intact, and restores it
// if the late progress edit replaced it. A newer delivery supersedes the repair.
func (h *Handler) settle(ctx context.Context, session *deliverySession, success bool) {
	repair := session.repairEdit(success)
	if repair == nil {
		session.release(h)
		return
	}
	base := context.WithoutCancel(ctx)
	go func() {
		defer session.release(h)
		for _, delay := range progressRepairDelays {
			time.Sleep(delay)
			editCtx, cancel := context.WithTimeout(base, inlineReassertTimeout)
			err := session.reassert(editCtx, repair)
			cancel()
			switch {
			case err == nil:
				trace.Log(base, "progress-repair", "final message rewritten")
				logging.Warn(base, "final message rewritten after unanswered progress edit")
			case isNotModified(err):
				trace.Log(base, "progress-repair", "final message intact")
			case isSessionClosed(err):
				trace.Log(base, "progress-repair", "superseded")
				return
			default:
				trace.Log(base, "progress-repair", "failed outcome=%s", botOutcome(0, nil, err))
				if _, limited := rateLimitWait(err); editRejected(err) && !limited {
					return // For example, the user deleted the message.
				}
			}
		}
	}()
}

// reassert lets the owning session force one more final edit after its final
// write succeeded. A newer delivery for the same message allocates a new
// generation and makes this stale session return errSessionClosed.
func (s *deliverySession) reassert(ctx context.Context, fn func(context.Context) error) error {
	if s == nil {
		return fn(ctx)
	}
	s.gate.write.Lock()
	defer s.gate.write.Unlock()

	s.gate.mu.Lock()
	open := s.gate.generation == s.generation && s.gate.owners > 0 && !s.gate.closed
	s.gate.mu.Unlock()
	if !open {
		return errSessionClosed
	}
	return fn(ctx)
}

// release drops only this delivery's ownership. The gate is removed when the
// last owner leaves; a stale progress goroutine still holding the pointer sees
// closed and is rejected. Lock order is h.mu -> gate.mu.
func (s *deliverySession) release(h *Handler) {
	if s == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	gate := s.gate
	gate.mu.Lock()
	if gate.owners > 0 {
		gate.owners--
	}
	if gate.owners == 0 {
		gate.closed = true
		if h.gates[s.key] == gate {
			delete(h.gates, s.key)
		}
	}
	gate.mu.Unlock()
}

func isSessionClosed(err error) bool {
	return errors.Is(err, errSessionClosed)
}

func (s *deliverySession) attempts() int {
	if s == nil {
		return 0
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.finalAttempts
}

func (s *deliverySession) setFailureNotice(outcome string) {
	if s == nil {
		return
	}
	s.stateMu.Lock()
	s.failureNotice = outcome
	s.stateMu.Unlock()
}

func (s *deliverySession) noticeOutcome() string {
	if s == nil {
		return ""
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.failureNotice
}

func (h *Handler) editRichForSession(ctx context.Context, session *deliverySession, target deliveryTarget, html string) error {
	return session.final(ctx, func(editCtx context.Context) error {
		if target.inlineMessageID != "" {
			return h.editInlineRich(editCtx, target.inlineMessageID, html)
		}
		return h.editChatRich(editCtx, target.chatID, target.messageID, html)
	})
}

// reassertHTML inserts one invisible word joiner at the start of the message
// footer so Telegram sees a distinct edit instead of answering "message is not
// modified". It leaves every media and card URL untouched, so Telegram does
// not refetch images, and the marker sits before the footer source-link line instead of
// beside the trace id so copied trace codes stay clean. Messages without a
// footer are left unchanged.
func reassertHTML(html string) string {
	if html == "" {
		return html
	}
	const (
		open   = "<footer"
		marker = "\u2060"
	)
	insertAt := -1
	for search := 0; search < len(html); {
		offset := strings.Index(html[search:], open)
		if offset < 0 {
			break
		}
		index := search + offset
		after := index + len(open)
		if after >= len(html) {
			break
		}
		switch html[after] {
		case '>', '/', ' ', '\t', '\n', '\r':
		default:
			search = after
			continue
		}
		end := footerTagEnd(html, after)
		if end < 0 {
			break
		}
		search = end + 1
		if end > after && html[end-1] == '/' {
			continue // self-closing footer has no content
		}
		if strings.HasPrefix(html[end+1:], marker) {
			return html
		}
		insertAt = end + 1
	}
	if insertAt < 0 {
		return html
	}
	return html[:insertAt] + marker + html[insertAt:]
}

// footerTagEnd returns the index of the closing '>' of a footer opening tag,
// skipping quoted attribute values.
func footerTagEnd(html string, start int) int {
	var quote byte
	for i := start; i < len(html); i++ {
		c := html[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '>':
			return i
		}
	}
	return -1
}

// handoffInlineReassert keeps this delivery session's ownership while one
// delayed edit re-sends the final inline message with an invisible footer
// marker. A newer delivery for the same inline message gets a newer session
// generation, so this stale reassert is rejected instead of overwriting it.
func (h *Handler) handoffInlineReassert(ctx context.Context, session *deliverySession, target deliveryTarget, retry func(context.Context) error) bool {
	if h.cfg.InlineReassertDelay <= 0 || target.quiet || target.inlineMessageID == "" || retry == nil {
		return false
	}
	delay := h.cfg.InlineReassertDelay
	base := context.WithoutCancel(ctx)
	go func() {
		defer h.settle(base, session, true)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		<-timer.C
		editCtx, cancel := context.WithTimeout(base, inlineReassertTimeout)
		defer cancel()
		err := session.reassert(editCtx, retry)
		switch {
		case err == nil || isNotModified(err):
			session.setLastFinal(retry)
			trace.Log(base, "reassert", "inline final reasserted")
		case isSessionClosed(err):
			trace.Log(base, "reassert", "superseded")
		default:
			trace.Log(base, "reassert", "failed outcome=%s", botOutcome(0, nil, err))
			logging.Warn(base, "inline reassert failed", "err", shortErr(err))
		}
	}()
	return true
}

// finalBudget gives the final send its own deadline. The worker has 240s; keep
// a reserve so a failure hint can still be sent after a slow media attempt.
func (h *Handler) finalBudget(ctx context.Context) (context.Context, context.CancelFunc, time.Duration) {
	reserve := h.cfg.FailureReserve
	if reserve <= 0 {
		reserve = failureReserve
	}
	attempt := h.cfg.SendAttemptTimeout
	if attempt <= 0 {
		attempt = sendAttemptTimeout
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(maxDeliveryBudget)
	}
	total, cancel := context.WithDeadline(ctx, deadline.Add(-reserve))
	return total, cancel, attempt
}

// finalAttemptContext reuses the valid final budget for one attempt. The old
// code shared one 30s context across every fallback, so a slow first attempt
// left all later variants with a dead context.
func finalAttemptContext(total context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := total.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			ctx, cancel := context.WithCancel(total)
			cancel()
			return ctx, func() {}
		}
		if limit <= 0 || limit > remaining {
			limit = remaining
		}
	}
	return context.WithTimeout(total, limit)
}

func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

const (
	richErrorHTTPURLContent = "http_url_content"
	richErrorWrongFile      = "wrong_file"
	richErrorEntities       = "entities"
	richErrorRateLimited    = "rate_limited"
	richErrorTimeout        = "timeout"
	richErrorOther          = "other"
)

func richErrorClass(err error) string {
	if err == nil {
		return "none"
	}
	if _, limited := rateLimitWait(err); limited {
		return richErrorRateLimited
	}
	if timedOut(err) {
		return richErrorTimeout
	}
	var api *apiError
	if errors.As(err, &api) {
		description := strings.ToLower(api.description)
		switch {
		case strings.Contains(description, "failed to get http url") || strings.Contains(description, "http url content"):
			return richErrorHTTPURLContent
		case strings.Contains(description, "wrong file"):
			return richErrorWrongFile
		case strings.Contains(description, "entity"):
			return richErrorEntities
		}
	}
	return richErrorOther
}

func richVariantDiagnostics(index int, options rich.Options, videoBlocks int, errorClass string) string {
	return fmt.Sprintf("variant=%d video_blocks=%d direct=%t cover=%t video_max_height=%d error_class=%s",
		index, videoBlocks, options.DirectVideo, options.VideoAsCover, options.VideoMaxHeight, errorClass)
}

func (h *Handler) editRichAttempt(total context.Context, limit time.Duration, session *deliverySession, target deliveryTarget, html string) error {
	attemptCtx, cancel := finalAttemptContext(total, limit)
	defer cancel()
	return h.editRichForSession(attemptCtx, session, target, html)
}

func (h *Handler) editPhotoAttempt(total context.Context, limit time.Duration, session *deliverySession, target deliveryTarget, cardURL string) error {
	attemptCtx, cancel := finalAttemptContext(total, limit)
	defer cancel()
	return session.final(attemptCtx, func(editCtx context.Context) error {
		return h.editPhoto(editCtx, target, cardURL)
	})
}

func finalBudgetExpired(total context.Context) bool {
	deadline, ok := total.Deadline()
	return ok && !time.Now().Before(deadline)
}

func waitFinal(total context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-total.Done():
		return false
	}
}

func (h *Handler) deliver(ctx context.Context, target deliveryTarget) error {
	key := target.inlineMessageID
	if key == "" {
		key = target.chatID + ":" + target.messageID
	}
	if !target.quiet {
		if !h.begin(key) {
			trace.Log(ctx, "dedup", "delivery suppressed")
			logging.Info(ctx, "delivery suppressed")
			return ErrUpdateReplay
		}
	}
	session := h.newSession(key)
	handedOff := false
	success := false
	defer func() {
		if !handedOff {
			h.settle(ctx, session, success)
		}
	}()
	superseded := false
	terminalStatus := "accepted"
	defer func() {
		if !target.quiet {
			h.end(key, success)
		}
	}()

	// One id per parse, printed under the via line and quotable in a bug report.
	ctx, traceID := h.ensureTrace(ctx)
	trace.Log(ctx, "parse", "kind=%s flags=%s comment_len=%d quiet=%v",
		target.kind, targetFlagSuffix(target), len([]rune(target.comment)), target.quiet)
	started := time.Now()
	variant, size := -1, 0
	finalHTML := ""
	fallbackReason := ""
	logging.Info(ctx, "deliver started", "kind", target.kind, "mode", deliveryMode(target),
		"flags", targetFlagSuffix(target), "photo", target.photo, "refresh", target.refresh,
		"quiet", target.quiet, "comment_runes", len([]rune(target.comment)))
	defer func() {
		notice := session.noticeOutcome()
		noticeAttempted := notice != "" && notice != "superseded"
		if notice == "" && !success && !superseded {
			notice = "unknown"
		}
		outcome, code := "failed", "DELIVERY_FAILED"
		if superseded {
			outcome, code = "superseded", "DELIVERY_SUPERSEDED"
		} else if success {
			outcome, code = terminalStatus, ""
		} else if notice == "sent" || notice == "not_modified" {
			outcome, code = "error_notified", "DELIVERY_FAILED"
		} else if notice == "superseded" {
			outcome, code = "superseded", "DELIVERY_SUPERSEDED"
		} else if notice == "unknown" {
			outcome, code = "delivery_unknown", "DELIVERY_UNKNOWN"
		}
		trace.Log(ctx, "delivery", "terminal outcome=%s variant=%d attempts=%d fallback_reason=%s notice=%s", outcome, variant, session.attempts(), fallbackReason, notice)
		attrs := []slog.Attr{
			slog.String("kind", target.kind), slog.String("mode", deliveryMode(target)),
			slog.String("flags", targetFlagSuffix(target)),
			slog.Int("variant", variant), slog.Int("attempts", session.attempts()),
			slog.Bool("fallback", fallbackReason != "" || variant > 0 || (success && variant == -1)),
			slog.String("fallback_reason", fallbackReason), slog.String("client_result", "unknown"),
		}
		if noticeAttempted {
			attrs = append(attrs, slog.String("error_notice", notice))
		}
		logging.Emit(ctx, slog.LevelInfo, "telegram delivery terminal", logging.Event{
			Name: "telegram_delivery", Stage: "terminal", Outcome: outcome, ErrorCode: code,
			Duration: time.Since(started),
		}, attrs...)
		logging.Info(ctx, "deliver finished", "kind", target.kind, "mode", deliveryMode(target),
			"flags", targetFlagSuffix(target), "ok", success, "variant", variant, "bytes", size,
			"duration_ms", time.Since(started).Milliseconds())
	}()

	// The transport-only keyboard is cleared by the first content edit:
	// editInlineRich always carries an empty reply_markup, so a fast lookup
	// clears it with the final result and a slow one with the first progress
	// frame (within progressInterval). Do not send a separate
	// editMessageReplyMarkup first: two concurrent edits race on Telegram and
	// can restore the placeholder after the result has already been rendered.
	runner := newQuietRunner(ctx)
	if !target.quiet {
		ctx, runner = newProgress(ctx, styleFor(target.id), linkOnly(target.link), traceID, h.progressEditor(ctx, session, target))
	}
	defer runner.stop()
	tracker := progress.From(ctx)

	id := target.id
	if target.kind == "article" {
		tracker.Advance(progress.StageResolve)
		resolved, err := h.svc.Resolve(ctx, "/i/article/"+id)
		if err != nil {
			runner.stop()
			h.failure(ctx, target, "文章链接无法解析，请发送文章所在帖子的链接", session)
			return err
		}
		id = resolved
		trace.Log(ctx, "resolve", "article resolved")
	}
	if target.refresh {
		h.svc.Invalidate(id)
		if target.kind == "article" {
			h.svc.Invalidate(target.id)
		}
		trace.Log(ctx, "parse-cache", "cache=base/full outcome=refresh")
		logging.Info(ctx, "refresh requested", "kind", target.kind)
	}
	tracker.Advance(progress.StageFetch)
	view := target.view()
	// Parsing must finish, not time out: translation, parent and quote chains can
	// legitimately take a while, and a truncated result is worse than a slow one.
	lookupCtx, cancel := context.WithTimeout(ctx, 100*time.Second)
	tweet, _, err := h.svc.FullWithView(lookupCtx, id, view)
	cancel()
	if err != nil || tweet == nil {
		trace.Log(ctx, "lookup", "failed")
		runner.stop()
		h.failure(ctx, target, "推文不存在或暂时不可见", session)
		return err
	}
	trace.Log(ctx, "lookup", "ok text=%d media=%d quote=%v parent=%v translation=%v",
		len([]rune(tweet.Text)), len(tweet.Media), tweet.Quote != nil, tweet.Parent != nil, tweet.Translation != "")
	if view.TranslationOnly && tweet.Article != nil {
		h.svc.TranslateArticleWithin(ctx, tweet.Article, articleTranslateBudget)
	}
	tweet = h.svc.Present(tweet, view)
	// Stop the progress worker before any final-send work. sending() joins the
	// worker; its last HTTP call is bounded by progressEditTimeout. From here
	// on, only this goroutine may write to this message, one edit at a time.
	runner.sending()
	finalCtx, finalCancel, attemptLimit := h.finalBudget(ctx)
	defer finalCancel()
	if target.kind == "article" {
		html := ""
		if rich.ArticleNeedsTelegraph(tweet, target.comment, trace.ID(ctx)) {
			html = rich.BuildArticleTelegraph(tweet, articlePermalink(tweet, target.id), rich.Options{
				Comment: target.comment, TraceID: traceID,
			})
		}
		if html == "" {
			html = rich.BuildArticleOnly(tweet, rich.Options{Comment: target.comment, TraceID: traceID})
		}
		if html != "" && target.recovery {
			html += recoveryHTML
		}
		if html == "" {
			trace.Log(ctx, "article", "empty")
			h.failure(ctx, target, "文章内容为空", session)
			return nil
		}
		if runes := len([]rune(html)); runes > maxRichChars {
			trace.Log(ctx, "article", "too long: %d runes", runes)
			h.failure(ctx, target, "文章过长，无法发送", session)
			return nil
		}
		attemptCtx, attemptCancel := finalAttemptContext(finalCtx, attemptLimit)
		editErr := h.editRichForSession(attemptCtx, session, target, html)
		attemptCancel()
		if isSessionClosed(editErr) {
			superseded = true
			trace.Log(ctx, "article", "superseded before final edit")
			return nil
		}
		if wait, limited := rateLimitWait(editErr); limited {
			trace.Log(ctx, "article", "rate limited, waiting %s", wait)
			if !waitFinal(finalCtx, wait) {
				trace.Log(ctx, "article", "final budget exhausted during rate-limit wait")
			} else {
				attemptCtx, attemptCancel = finalAttemptContext(finalCtx, attemptLimit)
				editErr = h.editRichForSession(attemptCtx, session, target, html)
				attemptCancel()
				if isSessionClosed(editErr) {
					superseded = true
					trace.Log(ctx, "article", "superseded after rate limit")
					return nil
				}
			}
		}
		if editErr != nil && !isNotModified(editErr) {
			trace.Log(ctx, "article", "edit failed outcome=%s", botOutcome(0, nil, editErr))
			h.failure(ctx, target, "Telegram 拒绝富文本，请稍后重试或查看网页", session)
			return editErr
		}
		if isNotModified(editErr) {
			terminalStatus = "already_applied"
		}
		success = true
		variant, size = 0, len(html)
		logging.Debug(ctx, "article only sent", "runes", len([]rune(html)))
		if variantHTML := reassertHTML(html); variantHTML != html {
			inlineID := target.inlineMessageID
			handedOff = h.handoffInlineReassert(ctx, session, target, func(callCtx context.Context) error {
				return h.editInlineRich(callCtx, inlineID, variantHTML)
			})
		}
		return nil
	}
	photoCardURL := h.cardURL(tweet.ID, view)
	albumCardURL := h.telegramCardURL(tweet.ID, view)
	if target.photo {
		photoURL := photoCardURL
		if target.recovery {
			photoURL = withQuery(photoCardURL, "recover=1")
		}
		attemptCtx, attemptCancel := finalAttemptContext(finalCtx, attemptLimit)
		photoErr := session.final(attemptCtx, func(editCtx context.Context) error {
			return h.editPhoto(editCtx, target, photoURL)
		})
		attemptCancel()
		if isSessionClosed(photoErr) {
			superseded = true
			trace.Log(ctx, "photo", "superseded before final edit")
			return nil
		}
		if photoErr == nil || isNotModified(photoErr) {
			if isNotModified(photoErr) {
				terminalStatus = "already_applied"
			}
			success = true
			variant, size = 0, len(photoURL)
			trace.Log(ctx, "photo", "card sent")
			return nil
		} else {
			// A cold card endpoint can miss Telegram's fetch deadline. Keep the
			// rich fallback instead of turning -P into a hard failure.
			if timedOut(photoErr) {
				fallbackReason = "photo_card_timeout"
			} else {
				fallbackReason = "photo_card_rejected"
			}
			trace.Log(ctx, "photo", "card rejected outcome=%s", botOutcome(0, nil, photoErr))
			logging.Warn(ctx, "photo card rejected, falling back", "flags", targetFlagSuffix(target),
				"error_class", richErrorClass(photoErr))
		}
	}
	multiAlbum := !view.NoMedia && tweetHasMultiAlbumMedia(tweet)
	// Telegram fetches every remote rich-media URL and silently rejects the whole
	// message when one is too large or unavailable. Try progressively safer
	// variants instead of dropping straight to a failure message.
	noFoldURL := withQuery(albumCardURL, "noFold=1")
	coverURL := withQuery(noFoldURL, "cover=1")
	// Each tier drops one more class of remote media. A 400 on one rendition
	// says nothing about the export card, so the media is degraded first with
	// the card kept. A timeout is different: Telegram spent the whole attempt
	// fetching and the card may be what it was fetching, so the next try drops
	// the card (cardlessStart) and keeps the folded album. Only after all
	// media-bearing rich variants fail do we fall back to text-only rich with
	// the original via link.
	// tier fills in the fields every variant shares; it only takes what differs.
	tier := func(options rich.Options) rich.Options {
		options.VideoBase, options.Comment = h.cfg.PublicBase, target.comment
		return options
	}
	// withCard attaches the export card to a media downgrade.
	withCard := func(options rich.Options) rich.Options {
		options.CardURL, options.NoFoldCardURL = albumCardURL, noFoldURL
		return options
	}
	var variants []rich.Options
	cardlessStart := 1
	if view.NoMedia {
		// No-media mode is already text-only: one card variant and one
		// cardless fallback, without retrying media tiers.
		variants = []rich.Options{
			withCard(tier(rich.Options{})),
			tier(rich.Options{}),
		}
	} else {
		variants = []rich.Options{
			withCard(tier(rich.Options{IncludeMedia: true, DirectVideo: true})),
			// A 400 on one rendition says nothing about the export card: degrade the
			// media and keep it. Only a timeout drops the card (see cardlessStart).
			withCard(tier(rich.Options{IncludeMedia: true, DirectVideo: true, VideoMaxHeight: 480})),
			// Some clients/Telegram fetchers reject X's CDN even when the API
			// accepts the URL. The proxy streams the same 480p rendition; it does
			// not store the bytes.
			withCard(tier(rich.Options{IncludeMedia: true, VideoMaxHeight: 480})),
			withCard(tier(rich.Options{IncludeMedia: true, DirectVideo: true, VideoMaxHeight: 360})),
			withCard(tier(rich.Options{IncludeMedia: true, VideoMaxHeight: 360})),
			withCard(tier(rich.Options{IncludeMedia: true, VideoAsCover: true})),
			withCard(tier(rich.Options{IncludeMedia: true, AllowMedia: photosOnly(tweet)})),
		}
		// Cardless tiers keep every album photo and the fold.
		cardless := []rich.Options{
			{IncludeMedia: true, DirectVideo: true},
			{IncludeMedia: true, DirectVideo: true, VideoMaxHeight: 480},
			{IncludeMedia: true, VideoMaxHeight: 480},
			{IncludeMedia: true, DirectVideo: true, VideoMaxHeight: 360},
			{IncludeMedia: true, VideoMaxHeight: 360},
			{IncludeMedia: true, VideoAsCover: true},
			{IncludeMedia: true, AllowMedia: photosOnly(tweet)},
			// Safe keeps original photos as plain <img> (no tg-slideshow).
			{IncludeMedia: true, AllowMedia: photosOnly(tweet), Safe: true},
			// The fold has no photos in these tiers, so card omissions point to the source.
			{CardURL: noFoldURL},
			{CardURL: coverURL},
			{},
		}
		cardlessStart = len(variants)
		for _, options := range cardless {
			variants = append(variants, tier(options))
		}
	}
	var editErr error
	sent := false
	seen := map[string]bool{}
	cardRecovered := false
	playableRejected := false
	lastPlayableErrorClass := richErrorOther
	for index := 0; index < len(variants); index++ {
		options := variants[index]
		if finalBudgetExpired(finalCtx) {
			trace.Log(ctx, "rich", "final budget exhausted before variant %d", index)
			break
		}
		options.TraceID = traceID
		html := rich.BuildWith(tweet, options)
		if target.recovery {
			html += recoveryHTML
		}
		videoBlocks := strings.Count(html, "<video src=")
		trace.Log(ctx, "rich", "variant %d prepared: %d bytes %s", index, len(html), richVariantDiagnostics(index, options, videoBlocks, "none"))
		if len(html) > maxRichBytes {
			trace.Log(ctx, "rich", "variant %d skipped: %d bytes %s", index, len(html), richVariantDiagnostics(index, options, videoBlocks, richErrorOther))
			logging.Debug(ctx, "rich variant skipped", "variant", index, "bytes", len(html), "reason", "too large", "error_class", richErrorOther,
				"video_blocks", videoBlocks, "direct", options.DirectVideo, "cover", options.VideoAsCover, "video_max_height", options.VideoMaxHeight)
			continue
		}
		if seen[html] {
			trace.Log(ctx, "rich", "variant %d skipped: duplicate html %s", index, richVariantDiagnostics(index, options, videoBlocks, richErrorOther))
			continue
		}
		seen[html] = true
		if editErr != nil {
			runner.retrying(session.attempts() + 1)
		}
		editErr = h.editRichAttempt(finalCtx, attemptLimit, session, target, html)
		if isSessionClosed(editErr) {
			superseded = true
			trace.Log(ctx, "rich", "variant %d superseded before edit", index)
			return nil
		}
		if editErr == nil {
			trace.Log(ctx, "rich", "variant %d sent: %d bytes", index, len(html))
			if index > 0 && fallbackReason == "" {
				fallbackReason = "variant_degraded"
			}
			if options.VideoAsCover && playableRejected {
				fallbackReason = "playable_media_rejected"
				trace.Log(ctx, "rich", "cover_fallback reason=playable_media_rejected variant=%d error_class=%s", index, lastPlayableErrorClass)
				logging.Warn(ctx, "rich cover fallback", "variant", index, "error_class", lastPlayableErrorClass,
					"video_blocks", videoBlocks, "direct", options.DirectVideo, "cover", options.VideoAsCover, "video_max_height", options.VideoMaxHeight)
			}
			sent = true
			variant, size = index, len(html)
			finalHTML = html
			logging.Debug(ctx, "rich variant sent", "variant", index, "bytes", len(html))
			break
		}
		if isNotModified(editErr) {
			// The message already shows this exact content: a duplicate update.
			terminalStatus = "already_applied"
			trace.Log(ctx, "rich", "variant %d already applied (not modified) %s", index, richVariantDiagnostics(index, options, videoBlocks, "none"))
			if index > 0 && fallbackReason == "" {
				fallbackReason = "variant_degraded"
			}
			if options.VideoAsCover && playableRejected {
				fallbackReason = "playable_media_rejected"
				trace.Log(ctx, "rich", "cover_fallback reason=playable_media_rejected variant=%d error_class=%s", index, lastPlayableErrorClass)
				logging.Warn(ctx, "rich cover fallback", "variant", index, "error_class", lastPlayableErrorClass,
					"video_blocks", videoBlocks, "direct", options.DirectVideo, "cover", options.VideoAsCover, "video_max_height", options.VideoMaxHeight)
			}
			sent = true
			variant, size = index, len(html)
			finalHTML = html
			logging.Debug(ctx, "rich variant already applied", "variant", index, "bytes", len(html))
			break
		}
		errorClass := richErrorClass(editErr)
		if videoBlocks > 0 && !options.VideoAsCover {
			playableRejected = true
			lastPlayableErrorClass = errorClass
		}
		trace.Log(ctx, "rich", "variant %d rejected outcome=%s %s", index, botOutcome(0, nil, editErr), richVariantDiagnostics(index, options, videoBlocks, errorClass))
		logging.Debug(ctx, "rich variant rejected", "variant", index, "bytes", len(html), "error_class", errorClass,
			"video_blocks", videoBlocks, "direct", options.DirectVideo, "cover", options.VideoAsCover, "video_max_height", options.VideoMaxHeight)
		if timedOut(editErr) {
			// Multi-item albums (photos or GIFs) must try cardless rich-with-media
			// before any no-fold single card. Other messages retain the original
			// timeout card recovery because that card is the whole message.
			if !multiAlbum && !cardRecovered && !target.photo && albumCardURL != "" && !finalBudgetExpired(finalCtx) {
				cardRecovered = true
				trace.Log(ctx, "rich", "variant %d timed out; recovering with card", index)
				cardErr := h.editPhotoAttempt(finalCtx, attemptLimit, session, target, noFoldURL)
				if isSessionClosed(cardErr) {
					superseded = true
					return nil
				}
				if cardErr == nil || isNotModified(cardErr) {
					if isNotModified(cardErr) {
						terminalStatus = "already_applied"
					}
					fallbackReason = "card_timeout_recovery"
					sent = true
					variant, size = -1, len(noFoldURL)
					trace.Log(ctx, "rich", "card recovery sent after variant %d timeout", index)
					break
				}
				trace.Log(ctx, "rich", "card recovery rejected outcome=%s", botOutcome(0, nil, cardErr))
			}
			if finalBudgetExpired(finalCtx) {
				break
			}
			// The timed-out card (or the fetch it caused) is the suspect: skip
			// the remaining card-bearing downgrades to the cardless tiers.
			if index < cardlessStart {
				fallbackReason = "card_timeout"
				index = cardlessStart - 1
			}
			continue
		}
		if wait, limited := rateLimitWait(editErr); limited {
			trace.Log(ctx, "rich", "rate limited, waiting %s", wait)
			logging.Warn(ctx, "telegram rate limited", "variant", index, "wait_ms", wait.Milliseconds())
			if !waitFinal(finalCtx, wait) {
				trace.Log(ctx, "rich", "final budget exhausted during rate-limit wait")
				break
			}
			// Retry the same variant once after the wait, with a fresh attempt
			// context from the still-valid final budget.
			editErr = h.editRichAttempt(finalCtx, attemptLimit, session, target, html)
			if isSessionClosed(editErr) {
				superseded = true
				trace.Log(ctx, "rich", "variant %d superseded after rate limit", index)
				return nil
			}
			if editErr == nil || isNotModified(editErr) {
				if isNotModified(editErr) {
					terminalStatus = "already_applied"
				}
				trace.Log(ctx, "rich", "variant %d sent after rate limit", index)
				if index > 0 && fallbackReason == "" {
					fallbackReason = "variant_degraded"
				}
				if options.VideoAsCover && playableRejected {
					trace.Log(ctx, "rich", "cover_fallback reason=playable_media_rejected variant=%d error_class=%s", index, lastPlayableErrorClass)
					logging.Warn(ctx, "rich cover fallback", "variant", index, "error_class", lastPlayableErrorClass,
						"video_blocks", videoBlocks, "direct", options.DirectVideo, "cover", options.VideoAsCover, "video_max_height", options.VideoMaxHeight)
				}
				variant, size = index, len(html)
				finalHTML = html
				sent = true
				break
			}
			errorClass = richErrorClass(editErr)
			if videoBlocks > 0 && !options.VideoAsCover {
				playableRejected = true
				lastPlayableErrorClass = errorClass
			}
			trace.Log(ctx, "rich", "variant %d rejected after wait outcome=%s %s", index, botOutcome(0, nil, editErr), richVariantDiagnostics(index, options, videoBlocks, errorClass))
			logging.Debug(ctx, "rich variant rejected after wait", "variant", index, "bytes", len(html), "error_class", errorClass,
				"video_blocks", videoBlocks, "direct", options.DirectVideo, "cover", options.VideoAsCover, "video_max_height", options.VideoMaxHeight)
		}
		if !isRichRetryable(editErr) {
			break
		}
	}
	if !sent {
		if editErr == nil {
			editErr = fmt.Errorf("rich message too large")
		}
		trace.Log(ctx, "rich", "all variants failed, showing error")
		h.failure(ctx, target, "Telegram 拒绝富文本，请稍后重试或查看网页", session)
		return editErr
	}
	success = true
	if variantHTML := reassertHTML(finalHTML); variantHTML != finalHTML {
		inlineID := target.inlineMessageID
		handedOff = h.handoffInlineReassert(ctx, session, target, func(callCtx context.Context) error {
			return h.editInlineRich(callCtx, inlineID, variantHTML)
		})
	}
	return nil
}

func (h *Handler) sendDirectRich(ctx context.Context, chatID, replyTo, kind, id, comment string, view model.View) error {
	started := time.Now()
	logging.Info(ctx, "direct rich started", "kind", kind, "mode", "chat", "flags", view.Flags())
	variant, attempts := -1, 0
	success, notice := false, "unknown"
	noticeAttempted := false
	fallbackReason := ""
	defer func() {
		outcome, code := "failed", "DELIVERY_FAILED"
		if success {
			outcome, code = "accepted", ""
		} else if notice == "sent" {
			outcome = "error_notified"
		} else if notice == "unknown" {
			outcome, code = "delivery_unknown", "DELIVERY_UNKNOWN"
		}
		noticeDetail := notice
		if success && !noticeAttempted {
			noticeDetail = ""
		}
		trace.Log(ctx, "delivery", "terminal outcome=%s variant=%d attempts=%d fallback_reason=%s notice=%s", outcome, variant, attempts, fallbackReason, noticeDetail)
		attrs := []slog.Attr{
			slog.String("kind", kind), slog.String("mode", "chat"), slog.String("flags", view.Flags()),
			slog.Int("variant", variant),
			slog.Int("attempts", attempts), slog.Bool("fallback", fallbackReason != "" || variant > 0 || (success && variant == -1)),
			slog.String("fallback_reason", fallbackReason), slog.String("client_result", "unknown"),
		}
		if noticeAttempted {
			attrs = append(attrs, slog.String("error_notice", notice))
		}
		logging.Emit(ctx, slog.LevelInfo, "telegram delivery terminal", logging.Event{
			Name: "telegram_delivery", Stage: "terminal", Outcome: outcome, ErrorCode: code,
			Duration: time.Since(started),
		}, attrs...)
	}()
	if h.cfg.Traces != nil && trace.ID(ctx) == "" {
		ctx = h.cfg.Traces.ToContext(ctx, h.cfg.Traces.Start())
	}
	tweet, _, err := h.svc.FullWithView(ctx, id, view)
	if err != nil || tweet == nil {
		result, noticeErr := h.sendRich(ctx, chatID, replyTo,
			failureTextWithCode(ctx, deliveryTarget{kind: kind, id: id}, "推文不存在或暂时不可见"))
		notice = sentNoticeOutcome(result, noticeErr)
		noticeAttempted = true
		return nil
	}
	if view.TranslationOnly && tweet.Article != nil {
		h.svc.TranslateArticleWithin(ctx, tweet.Article, articleTranslateBudget)
	}
	tweet = h.svc.Present(tweet, view)

	payload := map[string]any{
		"chat_id":          chatID,
		"reply_parameters": map[string]any{"message_id": replyTo},
	}
	if kind == "article" {
		html := ""
		if rich.ArticleNeedsTelegraph(tweet, comment, trace.ID(ctx)) {
			html = rich.BuildArticleTelegraph(tweet, articlePermalink(tweet, id), rich.Options{
				Comment: comment, TraceID: trace.ID(ctx),
			})
		}
		if html == "" {
			html = rich.BuildArticleOnly(tweet, rich.Options{Comment: comment, TraceID: trace.ID(ctx)})
		}
		if html == "" || len([]rune(html)) > maxRichChars {
			result, noticeErr := h.sendRich(ctx, chatID, replyTo,
				failureTextWithCode(ctx, deliveryTarget{kind: kind, id: id}, "文章内容为空或过长"))
			notice = sentNoticeOutcome(result, noticeErr)
			noticeAttempted = true
			return nil
		}
		payload["rich_message"] = map[string]any{"html": html}
		attempts++
		if err := h.request(ctx, "sendRichMessage", payload); err != nil {
			result, noticeErr := h.sendRich(ctx, chatID, replyTo,
				failureTextWithCode(ctx, deliveryTarget{kind: kind, id: id},
					"Telegram 无法发送富文本，请稍后重试或查看网页"))
			notice = sentNoticeOutcome(result, noticeErr)
			noticeAttempted = true
			return nil
		}
		success, variant = true, 0
		return nil
	}
	// The direct-send fallback is also a rich message; use the same Telegram
	// album card policy as deliver: degrade the media with the export card kept
	// before dropping it, and keep media-bearing cardless rich before text-only.
	albumCardURL := h.telegramCardURL(tweet.ID, view)
	noFoldURL := withQuery(albumCardURL, "noFold=1")
	traceID := trace.ID(ctx)
	tier := func(options rich.Options) rich.Options {
		options.VideoBase, options.Comment = h.cfg.PublicBase, comment
		return options
	}
	withCard := func(options rich.Options) rich.Options {
		options.CardURL, options.NoFoldCardURL = albumCardURL, noFoldURL
		return options
	}
	var variants []rich.Options
	cardlessStart := 1
	if view.NoMedia {
		variants = []rich.Options{
			withCard(tier(rich.Options{})),
			tier(rich.Options{}),
		}
	} else {
		variants = []rich.Options{
			withCard(tier(rich.Options{IncludeMedia: true})),
			withCard(tier(rich.Options{IncludeMedia: true, VideoMaxHeight: 480})),
			withCard(tier(rich.Options{IncludeMedia: true, DirectVideo: true, VideoMaxHeight: 360})),
			withCard(tier(rich.Options{IncludeMedia: true, VideoMaxHeight: 360})),
			withCard(tier(rich.Options{IncludeMedia: true, VideoAsCover: true})),
			withCard(tier(rich.Options{IncludeMedia: true, AllowMedia: photosOnly(tweet)})),
		}
		cardlessStart = len(variants)
		for _, options := range []rich.Options{
			{IncludeMedia: true},
			{IncludeMedia: true, VideoMaxHeight: 480},
			{IncludeMedia: true, DirectVideo: true, VideoMaxHeight: 360},
			{IncludeMedia: true, VideoMaxHeight: 360},
			{IncludeMedia: true, VideoAsCover: true},
			{IncludeMedia: true, AllowMedia: photosOnly(tweet)},
			{IncludeMedia: true, Safe: true},
			{CardURL: noFoldURL},
			{CardURL: withQuery(noFoldURL, "cover=1")},
			{},
		} {
			variants = append(variants, tier(options))
		}
	}
	var lastErr error
	seen := map[string]bool{}
	playableRejected := false
	lastPlayableErrorClass := richErrorOther
	for index := 0; index < len(variants); index++ {
		options := variants[index]
		options.TraceID = traceID
		html := rich.BuildWith(tweet, options)
		videoBlocks := strings.Count(html, "<video src=")
		trace.Log(ctx, "send", "variant %d prepared: %d bytes %s", index, len(html), richVariantDiagnostics(index, options, videoBlocks, "none"))
		if len(html) > maxRichBytes {
			trace.Log(ctx, "send", "variant %d skipped: %d bytes %s", index, len(html), richVariantDiagnostics(index, options, videoBlocks, richErrorOther))
			continue
		}
		if seen[html] {
			trace.Log(ctx, "send", "variant %d skipped: duplicate html %s", index, richVariantDiagnostics(index, options, videoBlocks, richErrorOther))
			continue
		}
		seen[html] = true
		payload["rich_message"] = map[string]any{"html": html}
		attempts++
		lastErr = h.request(ctx, "sendRichMessage", payload)
		if lastErr == nil {
			trace.Log(ctx, "send", "variant %d ok: %d bytes", index, len(html))
			if index > 0 && fallbackReason == "" {
				fallbackReason = "variant_degraded"
			}
			if options.VideoAsCover && playableRejected {
				fallbackReason = "playable_media_rejected"
				trace.Log(ctx, "send", "cover_fallback reason=playable_media_rejected variant=%d error_class=%s", index, lastPlayableErrorClass)
				logging.Warn(ctx, "rich cover fallback", "variant", index, "error_class", lastPlayableErrorClass,
					"video_blocks", videoBlocks, "direct", options.DirectVideo, "cover", options.VideoAsCover, "video_max_height", options.VideoMaxHeight)
			}
			success, variant = true, index
			return nil
		}
		errorClass := richErrorClass(lastErr)
		if videoBlocks > 0 && !options.VideoAsCover {
			playableRejected = true
			lastPlayableErrorClass = errorClass
		}
		trace.Log(ctx, "send", "variant %d rejected outcome=%s %s", index, botOutcome(0, nil, lastErr), richVariantDiagnostics(index, options, videoBlocks, errorClass))
		// A timeout is charged to the card: skip the rest of the card-bearing
		// tiers the same way the edit ladder does.
		if timedOut(lastErr) && index < cardlessStart {
			fallbackReason = "card_timeout"
			index = cardlessStart - 1
			continue
		}
		if !isRichRetryable(lastErr) {
			break
		}
	}
	result, noticeErr := h.sendRich(ctx, chatID, replyTo,
		failureTextWithCode(ctx, deliveryTarget{kind: "status", id: id},
			"Telegram 无法发送富文本，请稍后重试或查看网页"))
	notice = sentNoticeOutcome(result, noticeErr)
	noticeAttempted = true
	return nil
}

func (h *Handler) sendMessage(ctx context.Context, chatID, replyTo, message string) (map[string]any, error) {
	return h.sendMessageMode(ctx, chatID, replyTo, message, "")
}

// sendMessageMode sends text with an optional parse mode (HTML for failures,
// empty for the progress/plain-text paths).
func (h *Handler) sendMessageMode(ctx context.Context, chatID, replyTo, message, parseMode string) (map[string]any, error) {
	payload := map[string]any{
		"chat_id":              chatID,
		"text":                 message,
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	if replyTo != "" {
		payload["reply_parameters"] = map[string]any{"message_id": replyTo}
	}
	return h.requestResult(ctx, "sendMessage", payload)
}

func (h *Handler) sendRich(ctx context.Context, chatID, replyTo, html string) (map[string]any, error) {
	payload := map[string]any{
		"chat_id":      chatID,
		"rich_message": map[string]any{"html": html},
	}
	if replyTo != "" {
		payload["reply_parameters"] = map[string]any{"message_id": replyTo}
	}
	return h.requestResult(ctx, "sendRichMessage", payload)
}

func (h *Handler) editChatText(ctx context.Context, chatID, messageID, message string) error {
	return h.request(ctx, "editMessageText", map[string]any{
		"chat_id":              chatID,
		"message_id":           messageID,
		"text":                 message,
		"link_preview_options": map[string]any{"is_disabled": true},
		"reply_markup":         emptyMarkup(),
	})
}

func (h *Handler) editInlineRich(ctx context.Context, inlineMessageID, html string) error {
	return h.request(ctx, "editMessageText", map[string]any{
		"inline_message_id": inlineMessageID,
		"rich_message":      map[string]any{"html": html},
		"reply_markup":      emptyMarkup(),
	})
}

// editInlinePlaceholder edits an inline message that keeps the A2 image.
func (h *Handler) editInlinePlaceholder(ctx context.Context, inlineMessageID, html, fileID string) error {
	return h.request(ctx, "editMessageText", map[string]any{
		"inline_message_id": inlineMessageID,
		"rich_message":      map[string]any{"html": placeholderFigure + html, "media": placeholderMedia(fileID)},
		"reply_markup":      emptyMarkup(),
	})
}

// progressEditor returns the function that writes one progress frame for a
// delivery. Calls are sequential: first from the worker, then, after it has been
// joined, from the delivery goroutine.
func (h *Handler) progressEditor(ctx context.Context, session *deliverySession, target deliveryTarget) func(string) error {
	fileID := ""
	if target.placeholderCard {
		fileID = h.cachedPlaceholderID()
	}
	return func(value string) error {
		return session.progress(ctx, func(editCtx context.Context) error {
			if target.inlineMessageID == "" {
				return h.editChatRich(editCtx, target.chatID, target.messageID, value)
			}
			if fileID != "" {
				err := h.editInlinePlaceholder(editCtx, target.inlineMessageID, value, fileID)
				if _, limited := rateLimitWait(err); limited || !editRejected(err) {
					return err
				}
				// The image is decoration; the status is the point.
				fileID = ""
			}
			return h.editInlineRich(editCtx, target.inlineMessageID, value)
		})
	}
}

func (h *Handler) editPhoto(ctx context.Context, target deliveryTarget, photoURL string) error {
	media := map[string]any{"type": "photo", "media": photoURL}
	payload := map[string]any{"media": media, "reply_markup": emptyMarkup()}
	if target.inlineMessageID != "" {
		payload["inline_message_id"] = target.inlineMessageID
	} else {
		payload["chat_id"] = target.chatID
		payload["message_id"] = target.messageID
	}
	return h.request(ctx, "editMessageMedia", payload)
}

func (h *Handler) editChatRich(ctx context.Context, chatID, messageID, html string) error {
	return h.request(ctx, "editMessageText", map[string]any{
		"chat_id":      chatID,
		"message_id":   messageID,
		"rich_message": map[string]any{"html": html},
		"reply_markup": emptyMarkup(),
	})
}

// failureText builds the user-facing error: the reason, the exact link that
// failed, and the trace id. Without the link the user cannot retry by other
// means; without the id the failure cannot be diagnosed.
// looksLikeTweetLink reports whether a message is plausibly an X/Twitter link,
// so only those failures produce a reply (comments stay silent).
func looksLikeTweetLink(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "x.com/") || strings.Contains(lower, "twitter.com/") ||
		strings.Contains(lower, "//x.com") || strings.Contains(lower, "//twitter.com")
}

// linkKind names what a user message points at: an article link must render the
// article itself, and its failure text must say so instead of blaming a tweet id.
func linkKind(raw string) string {
	if articleLinkPattern.MatchString(raw) {
		return "article"
	}
	return "status"
}

func failureCode(message string) string {
	switch {
	case strings.Contains(message, "翻译请求过于频繁"):
		return "TRANSLATE_RATE_LIMITED"
	case strings.Contains(message, "翻译失败"):
		return "TRANSLATE_FAILED"
	case strings.Contains(message, "Telegram"):
		return "TELEGRAM_DELIVERY_FAILED"
	case strings.Contains(message, "文章") || strings.Contains(message, "推文"):
		return "PARSE_FAILED"
	default:
		return "DELIVERY_FAILED"
	}
}

func sentNoticeOutcome(result map[string]any, err error) string {
	if err != nil {
		if timedOut(err) || errors.Is(err, context.Canceled) {
			return "unknown"
		}
		return "failed"
	}
	if botID(result["message_id"]) == "" {
		return "unknown"
	}
	return "sent"
}

func logTelegramNotice(ctx context.Context, code string, result map[string]any, err error) string {
	outcome := sentNoticeOutcome(result, err)
	trace.Log(ctx, "delivery", "error notice outcome=%s code=%s", outcome, code)
	logging.Emit(ctx, slog.LevelInfo, "telegram delivery error notice", logging.Event{
		Name: "telegram_delivery", Stage: "error_notice", Outcome: outcome, ErrorCode: code,
	})
	terminalOutcome, terminalCode := "failed", code
	if outcome == "sent" || outcome == "not_modified" {
		terminalOutcome = "error_notified"
	} else if outcome == "unknown" {
		terminalOutcome, terminalCode = "delivery_unknown", "DELIVERY_UNKNOWN"
	}
	logging.Emit(ctx, slog.LevelInfo, "telegram delivery terminal", logging.Event{
		Name: "telegram_delivery", Stage: "terminal", Outcome: terminalOutcome, ErrorCode: terminalCode,
	}, slog.String("client_result", "unknown"))
	return outcome
}

func failureTextWithCode(ctx context.Context, target deliveryTarget, message string) string {
	return failureText(ctx, target, message+"（错误码："+failureCode(message)+"）")
}

func failureText(ctx context.Context, target deliveryTarget, message string) string {
	var out strings.Builder
	out.WriteString("<p>❌ ")
	out.WriteString(html.EscapeString(message))
	out.WriteString("</p>")
	link := target.sourceLink()
	if link != "" || trace.ID(ctx) != "" {
		out.WriteString("<footer>")
	}
	if link != "" {
		out.WriteString(`<a href="`)
		out.WriteString(html.EscapeString(link))
		out.WriteString(`">`)
		out.WriteString(html.EscapeString(link))
		out.WriteString("</a>")
	}
	if id := trace.ID(ctx); id != "" {
		if link != "" {
			out.WriteString("<br/>")
		}
		out.WriteString("#")
		out.WriteString(html.EscapeString(id))
	}
	if link != "" || trace.ID(ctx) != "" {
		out.WriteString("</footer>")
	}
	return out.String()
}

// sourceLink prefers the URL the user sent, falling back to a canonical link
// built from the id, so every failure still names its target.
func (t deliveryTarget) sourceLink() string {
	if link := strings.TrimSpace(t.link); link != "" {
		if resolved := linkOnly(link); resolved != "" {
			return resolved
		}
	}
	switch t.kind {
	case "article":
		if t.id != "" {
			return "https://x.com/i/article/" + t.id
		}
	case "status":
		if t.id != "" {
			return "https://x.com/i/status/" + t.id
		}
	}
	return ""
}

func (h *Handler) failure(ctx context.Context, target deliveryTarget, message string, session *deliverySession) {
	if h.cfg.Traces != nil && trace.ID(ctx) == "" {
		ctx = h.cfg.Traces.ToContext(ctx, h.cfg.Traces.Start())
	}
	started := time.Now()
	logging.Warn(ctx, "delivery failed", "kind", target.kind, "mode", deliveryMode(target),
		"flags", targetFlagSuffix(target), "reason", message)
	value := failureTextWithCode(ctx, target, message)
	timeout := h.cfg.FailureReserve
	if timeout <= 0 {
		timeout = failureSendTimeout
	}
	// The worker deadline may already be gone after a slow final attempt. Keep a
	// fresh, short context so the user still gets the failure hint with the link
	// and trace id instead of silence.
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	notice := "unknown"
	if target.inlineMessageID != "" || target.messageID != "" {
		err := session.final(failCtx, func(editCtx context.Context) error {
			if target.inlineMessageID != "" {
				return h.editInlineRich(editCtx, target.inlineMessageID, value)
			}
			return h.editChatRich(editCtx, target.chatID, target.messageID, value)
		})
		notice = failureNoticeOutcome(err)
	} else if target.chatID != "" {
		result, err := h.sendRich(failCtx, target.chatID, "", value)
		notice = sentNoticeOutcome(result, err)
	}
	session.setFailureNotice(notice)
	trace.Log(ctx, "delivery", "error notice outcome=%s code=%s", notice, failureCode(message))
	logging.Emit(ctx, slog.LevelWarn, "telegram delivery error notice", logging.Event{
		Name: "telegram_delivery", Stage: "error_notice", Outcome: notice, ErrorCode: failureCode(message),
		Duration: time.Since(started),
	})
}

func failureNoticeOutcome(err error) string {
	switch {
	case err == nil:
		return "sent"
	case isNotModified(err):
		return "not_modified"
	case isSessionClosed(err):
		return "superseded"
	case timedOut(err) || errors.Is(err, context.Canceled):
		return "unknown"
	default:
		return "failed"
	}
}

func emptyMarkup() map[string]any {
	return map[string]any{"inline_keyboard": []any{}}
}

func placeholderMedia(fileID string) []any {
	return []any{map[string]any{
		"id": "placeholder", "media": map[string]any{"type": "photo", "media": fileID},
	}}
}

// cachedPlaceholderID never uploads and never waits for an upload.
func (h *Handler) cachedPlaceholderID() string {
	if !h.placeholderMu.TryLock() {
		return ""
	}
	defer h.placeholderMu.Unlock()
	return h.placeholderFileID
}

func (h *Handler) placeholderMediaID(ctx context.Context) string {
	h.placeholderMu.Lock()
	defer h.placeholderMu.Unlock()
	if h.placeholderFileID != "" {
		return h.placeholderFileID
	}
	chatID := strings.TrimSpace(h.cfg.PlaceholderChatID)
	if chatID == "" || len(h.cfg.PlaceholderPNG) == 0 {
		return ""
	}
	if !h.placeholderFailedAt.IsZero() && time.Since(h.placeholderFailedAt) < time.Minute {
		return ""
	}
	uploadCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := h.uploadPlaceholder(uploadCtx, chatID)
	if err != nil {
		h.placeholderFailedAt = time.Now()
		logging.Warn(ctx, "placeholder upload failed", "error_class", richErrorClass(err))
		return ""
	}
	if photos, _ := result["photo"].([]any); len(photos) > 0 {
		if last, _ := photos[len(photos)-1].(map[string]any); last != nil {
			h.placeholderFileID = text(last["file_id"])
		}
	}
	if messageID := botID(result["message_id"]); messageID != "" {
		if deleteErr := h.request(uploadCtx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID}); deleteErr != nil {
			logging.Warn(ctx, "placeholder upload cleanup failed", "error_class", richErrorClass(deleteErr))
		}
	}
	if h.placeholderFileID != "" {
		h.placeholderFailedAt = time.Time{}
	}
	return h.placeholderFileID
}

func (h *Handler) uploadPlaceholder(ctx context.Context, chatID string) (map[string]any, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("chat_id", chatID); err != nil {
		return nil, err
	}
	if err := writer.WriteField("disable_notification", "true"); err != nil {
		return nil, err
	}
	part, err := writer.CreateFormFile("photo", "placeholder.png")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(h.cfg.PlaceholderPNG); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	target := strings.TrimRight(h.cfg.APIBase, "/") + "/bot" + h.cfg.Token + "/sendPhoto"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", writer.FormDataContentType())
	resp, err := h.cfg.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var decoded struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("telegram sendPhoto %d: invalid response", resp.StatusCode)
	}
	if !decoded.OK {
		return nil, &apiError{method: "sendPhoto", status: resp.StatusCode, description: decoded.Description}
	}
	result := map[string]any{}
	if len(bytes.TrimSpace(decoded.Result)) > 0 {
		if err := json.Unmarshal(decoded.Result, &result); err != nil {
			return nil, fmt.Errorf("telegram sendPhoto %d: invalid result", resp.StatusCode)
		}
	}
	return result, nil
}

func (h *Handler) answerInline(ctx context.Context, queryID string, results []any) error {
	if queryID == "" {
		return nil
	}
	return h.request(ctx, "answerInlineQuery", map[string]any{
		"inline_query_id": queryID, "results": results, "cache_time": 0, "is_personal": true,
	})
}

func (h *Handler) SetWebhook(ctx context.Context, webhookURL string) error {
	if h.cfg.Token == "" || webhookURL == "" {
		return nil
	}
	allowed := []string{"message", "inline_query", "callback_query", "chosen_inline_result"}
	if !h.cfg.DisableGuestQueries {
		allowed = append(allowed, "guest_message")
	}
	return h.request(ctx, "setWebhook", map[string]any{
		"url": webhookURL, "secret_token": h.Secret(),
		"allowed_updates": allowed,
	})
}

// WebhookInfo returns Telegram's current webhook view for health diagnostics.
func (h *Handler) WebhookInfo(ctx context.Context) (map[string]any, error) {
	if h.cfg.Token == "" {
		return nil, fmt.Errorf("telegram token missing")
	}
	return h.requestResult(ctx, "getWebhookInfo", map[string]any{})
}

// SendMessage posts a plain-text operational message, used for deployment logs.
func (h *Handler) SendMessage(ctx context.Context, chatID, message string) error {
	if strings.TrimSpace(chatID) == "" || strings.TrimSpace(message) == "" {
		return nil
	}
	message = strings.TrimSpace(message)
	if runes := []rune(message); len(runes) > 4000 {
		message = string(runes[:4000])
	}
	return h.request(ctx, "sendMessage", map[string]any{
		"chat_id": chatID, "text": message, "disable_web_page_preview": true,
	})
}

func (h *Handler) request(ctx context.Context, method string, payload map[string]any) error {
	_, err := h.requestResult(ctx, method, payload)
	return err
}

func (h *Handler) requestResult(ctx context.Context, method string, payload map[string]any) (result map[string]any, err error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	target := strings.TrimRight(h.cfg.APIBase, "/") + "/bot" + h.cfg.Token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	audit := startBotCall(ctx, method, payload)
	status := 0
	defer func() { audit.finish(status, result, err) }()
	resp, err := h.cfg.Client.Do(req)
	if err != nil {
		return nil, err
	}
	status = resp.StatusCode
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var decoded struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("telegram %s %d: invalid response", method, resp.StatusCode)
	}
	if !decoded.OK {
		return nil, &apiError{method: method, status: resp.StatusCode, description: decoded.Description}
	}
	result = map[string]any{}
	trimmedResult := bytes.TrimSpace(decoded.Result)
	if len(trimmedResult) > 0 && trimmedResult[0] == '{' {
		resultDecoder := json.NewDecoder(bytes.NewReader(trimmedResult))
		resultDecoder.UseNumber()
		if err := resultDecoder.Decode(&result); err != nil {
			return nil, fmt.Errorf("telegram %s %d: invalid result", method, resp.StatusCode)
		}
	}
	return result, nil
}

func (h *Handler) begin(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if at, ok := h.edited[key]; ok {
		// Telegram can replay an update well after a slow parse finished; a
		// minute was short enough that a late replay sent a second 12% placeholder.
		if time.Since(at) < 10*time.Minute {
			return false
		}
		delete(h.edited, key)
	}
	if h.active[key] {
		return false
	}
	h.active[key] = true
	return true
}

func (h *Handler) end(key string, success bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.active, key)
	if success {
		if len(h.edited) > 200 {
			for candidate := range h.edited {
				delete(h.edited, candidate)
				break
			}
		}
		h.edited[key] = time.Now()
	}
}

func chosenTarget(chosen map[string]any) (inlineTarget, bool) {
	raw := strings.TrimSpace(text(chosen["query"]))
	_, comment := splitQuery(raw)
	resultID := strings.TrimSpace(text(chosen["result_id"]))
	if strings.HasPrefix(resultID, "xpost-t") {
		if target, ok := textTranslateTarget(chosen, resultID); ok {
			return target, true
		}
		return inlineTarget{}, false
	}
	if match := statusResultPattern.FindStringSubmatch(resultID); match != nil {
		flags := parseFlagSuffix(match[2])
		return inlineTarget{kind: "status", id: match[1], comment: comment, trace: match[3],
			noFather: flags.noFather, noSon: flags.noSon,
			translationOnly: flags.translationOnly, noMedia: flags.noMedia,
			photo: flags.photo, refresh: flags.refresh}, true
	}
	if match := articleResultPattern.FindStringSubmatch(resultID); match != nil {
		flags := parseFlagSuffix(match[2])
		return inlineTarget{kind: "article", id: match[1], comment: comment, trace: match[3],
			noFather: flags.noFather, noSon: flags.noSon,
			translationOnly: flags.translationOnly, noMedia: flags.noMedia,
			photo: flags.photo, refresh: flags.refresh}, true
	}
	if match := legacyResultPattern.FindStringSubmatch(resultID); len(match) == 2 {
		return inlineTarget{kind: "status", id: match[1], comment: comment}, true
	}
	if match := numericResultPattern.FindStringSubmatch(resultID); len(match) == 2 {
		return inlineTarget{kind: "status", id: match[1], comment: comment}, true
	}
	return parseInlineTarget(raw)
}

func splitQuery(raw string) (string, string) {
	query, comment, _ := splitQueryFlags(raw)
	return query, comment
}

func linkOnly(raw string) string {
	raw = stripLinkQuery(raw)
	if match := linkToken.FindString(raw); match != "" {
		if cut := strings.IndexByte(match, '?'); cut >= 0 {
			match = match[:cut]
		}
		return withURLScheme(trimURLToken(match))
	}
	trimmed := strings.TrimSpace(raw)
	if cut := strings.IndexByte(trimmed, '?'); cut >= 0 {
		trimmed = trimmed[:cut]
	}
	trimmed = trimURLToken(trimmed)
	if trimmed == "" || !looksLikeTweetLink(trimmed) {
		return ""
	}
	return withURLScheme(trimmed)
}

// withURLScheme makes a bare X/Twitter link usable as an href, dropdown button
// URL or footer link. Telegram rejects relative URLs in inline keyboards.
func withURLScheme(link string) string {
	if link == "" || strings.Contains(link, "://") {
		return link
	}
	if strings.HasPrefix(link, "//") {
		return "https:" + link
	}
	if !looksLikeTweetLink(link) {
		return link
	}
	return "https://" + link
}

// stripLinkQuery drops the tracking parameters X appends to copied links
// (`?s=20`, `?t=...`) while leaving any comment after the URL untouched.
func stripLinkQuery(raw string) string {
	loc := linkToken.FindStringIndex(raw)
	if loc == nil {
		return raw
	}
	token := raw[loc[0]:loc[1]]
	cut := strings.IndexByte(token, '?')
	if cut < 0 {
		return raw
	}
	return raw[:loc[0]] + token[:cut] + raw[loc[1]:]
}

type queryFlags struct {
	noFather        bool
	noSon           bool
	translationOnly bool
	noMedia         bool
	photo           bool
	refresh         bool
}

// isViewFlagLetters reports whether every byte is a known view flag letter.
func isViewFlagLetters(letters string) bool {
	for _, ch := range letters {
		if ch != 'f' && ch != 's' && ch != 't' && ch != 'p' && ch != 'r' && ch != 'n' {
			return false
		}
	}
	return letters != ""
}

// parseFlagSuffix decodes the "-f"/"-s"/"-t" suffix used by result ids and
// callback data. "" and "-" both mean "no flags".
func parseFlagSuffix(suffix string) queryFlags {
	var flags queryFlags
	for _, ch := range strings.ToLower(suffix) {
		switch ch {
		case 'f':
			flags.noFather = true
		case 's':
			flags.noSon = true
		case 't':
			flags.translationOnly = true
		case 'p':
			flags.photo = true
		case 'r':
			flags.refresh = true
		case 'n':
			flags.noMedia = true
		}
	}
	return flags
}

func queryFlagsView(flags queryFlags) model.View {
	return model.View{
		NoFather: flags.noFather, NoSon: flags.noSon, TranslationOnly: flags.translationOnly,
		NoMedia: flags.noMedia,
	}
}

// splitQueryFlags strips standalone flags (-f, -s, -T, case-insensitive) from
// both the query and the trailing comment.
func splitQueryFlags(raw string) (string, string, queryFlags) {
	raw = strings.TrimSpace(raw)
	raw = stripLinkQuery(raw)
	if raw == "" {
		return "", "", queryFlags{}
	}
	var flags queryFlags
	clean := func(text string) string {
		fields := strings.Fields(text)
		kept := fields[:0]
		for _, field := range fields {
			lower := strings.ToLower(field)
			// Accept "-f -s -T" and combined forms such as "-ft"; a token made
			// only of known flag letters is stripped so ordinary words starting
			// with '-' survive.
			if len(lower) > 1 && lower[0] == '-' && isViewFlagLetters(lower[1:]) {
				if strings.ContainsRune(lower, 'f') {
					flags.noFather = true
				}
				if strings.ContainsRune(lower, 's') {
					flags.noSon = true
				}
				if strings.ContainsRune(lower, 't') {
					flags.translationOnly = true
				}
				if strings.ContainsRune(lower, 'p') {
					flags.photo = true
				}
				if strings.ContainsRune(lower, 'r') {
					flags.refresh = true
				}
				if strings.ContainsRune(lower, 'n') {
					flags.noMedia = true
				}
				continue
			}
			kept = append(kept, field)
		}
		return strings.Join(kept, " ")
	}
	loc := linkToken.FindStringIndex(raw)
	query := clean(raw)
	if loc == nil {
		return query, "", flags
	}
	return query, clean(raw[loc[1]:]), flags
}

// photosOnly keeps every original photo on every node in the thread (main,
// parent chain and quotes), dropping videos/GIFs that Telegram tends to
// reject. The rich renderer still enforces the message-wide media budget.
func photosOnly(tweet *model.Tweet) func(string, int) bool {
	mediaByTweet := map[string][]model.Media{}
	seen := map[*model.Tweet]bool{}
	var walk func(*model.Tweet)
	walk = func(current *model.Tweet) {
		if current == nil || seen[current] {
			return
		}
		seen[current] = true
		if current.ID != "" {
			mediaByTweet[current.ID] = current.Media
		}
		walk(current.Parent)
		walk(current.Quote)
	}
	walk(tweet)
	return func(tweetID string, index int) bool {
		media, ok := mediaByTweet[tweetID]
		if !ok || index < 0 || index >= len(media) {
			return false
		}
		kind := strings.ToLower(media[index].Type)
		return kind != "video" && kind != "gif"
	}
}

// isNotModified reports the idempotent re-edit case: Telegram rejects an edit
// whose content equals what is already displayed. That is success, not failure.
func isNotModified(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "message is not modified")
}

// rateLimitWait returns how long Telegram asked us to wait, when the error is a
// 429. Editing a message repeatedly (progress animation) hits this under load.
func rateLimitWait(err error) (time.Duration, bool) {
	apiErr, ok := err.(*apiError)
	if !ok || apiErr.status != http.StatusTooManyRequests {
		return 0, false
	}
	// Description looks like: "Too Many Requests: retry after 12".
	lower := strings.ToLower(apiErr.description)
	index := strings.Index(lower, "retry after")
	if index < 0 {
		return time.Second, true
	}
	field := strings.Fields(lower[index+len("retry after"):])
	if len(field) == 0 {
		return time.Second, true
	}
	seconds, err := strconv.Atoi(strings.TrimSuffix(field[0], "."))
	if err != nil || seconds < 0 {
		return time.Second, true
	}
	if seconds > 30 {
		seconds = 30
	}
	return time.Duration(seconds) * time.Second, true
}

// isRichRetryable reports whether a Telegram error may be fixed by sending a
// lighter rich message (fewer images, no external media).
func isRichRetryable(err error) bool {
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"no_media", "rich_message", "failed to get http url", "wrong file",
		"web page", "photo", "video", "media", "too large", "too big", "entity", "entities",
		"too many requests", "retry after", "timeout", "deadline exceeded",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func text(value any) string {
	if result, ok := value.(string); ok {
		return result
	}
	if number, ok := value.(json.Number); ok {
		return number.String()
	}
	return ""
}
