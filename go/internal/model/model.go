package model

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxQuoteDepth        = 3
	MaxArticleBlocks     = 256
	MaxArticleBlockRunes = 4096
	MaxArticleRunes      = 32768
)

type Author struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ScreenName string `json:"screenName"`
	Avatar     string `json:"avatar"`
	Verified   bool   `json:"verified"`
}

type ReplyTarget struct {
	ID          string `json:"id"`
	ScreenName  string `json:"screenName"`
	DisplayName string `json:"displayName"`
	URL         string `json:"url"`
}

type Quality struct {
	URL     string `json:"url"`
	Bitrate int64  `json:"bitrate"`
	Width   int64  `json:"width"`
	Height  int64  `json:"height"`
}

type Media struct {
	Type        string    `json:"type"`
	URL         string    `json:"url"`
	VideoURL    string    `json:"videoUrl,omitempty"`
	DownloadURL string    `json:"downloadUrl,omitempty"`
	Qualities   []Quality `json:"qualities,omitempty"`
	HLSURL      string    `json:"hlsUrl,omitempty"`
	Thumb       string    `json:"thumb,omitempty"`
	Duration    float64   `json:"duration,omitempty"`
	Width       int64     `json:"width,omitempty"`
	Height      int64     `json:"height,omitempty"`
	Alt         string    `json:"alt,omitempty"`
}

// maxImagePages preserves the page limit for existing image proxy links.
const maxImagePages = 9

// ImagePages counts slices for explicit page requests, using the original
// 1.8 height-to-width ratio and page limit.
func ImagePages(width, height int64) int {
	// pages = ceil(height / (1.8*width)) = ceil(5*height / (9*width)).
	// Absurd sides from a broken payload stay one page instead of overflowing
	// the cross multiplication.
	const maxImageSide = 1 << 30
	if width <= 0 || height <= 0 || width > maxImageSide || height > maxImageSide {
		return 1
	}
	if height*5 <= width*9 {
		return 1
	}
	pages := (height*5 + width*9 - 1) / (width * 9)
	if pages > maxImagePages {
		pages = maxImagePages
	}
	return int(pages)
}

type PollOption struct {
	Label      string  `json:"label"`
	Votes      int64   `json:"votes"`
	Percentage float64 `json:"percentage"`
}

type Poll struct {
	Options    []PollOption `json:"options"`
	TotalVotes int64        `json:"totalVotes"`
	EndsAt     string       `json:"endsAt"`
	Status     string       `json:"status"`
}

type ArticleBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type Article struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	PreviewText string         `json:"previewText"`
	Cover       string         `json:"cover"`
	URL         string         `json:"url"`
	Body        []ArticleBlock `json:"body"`
	// Translation and TranslatedTitle are the Chinese rendering of the article,
	// filled in on demand. They are parallel to Body by index so a partially
	// translated article still lines up.
	Translation         []ArticleBlock          `json:"translation,omitempty"`
	TranslatedTitle     string                  `json:"translatedTitle,omitempty"`
	TranslatedPreview   string                  `json:"translatedPreview,omitempty"`
	TranslationState    ArticleTranslationState `json:"translationState,omitempty"`
	TranslationRevision uint64                  `json:"-"`
	ContentLimited      bool                    `json:"contentLimited,omitempty"`
}

type ArticleTranslationState string

const (
	ArticleTranslationComplete    ArticleTranslationState = "complete"
	ArticleTranslationPartial     ArticleTranslationState = "partial"
	ArticleTranslationUnavailable ArticleTranslationState = "unavailable"
)

// TranslationUnavailable is the explicit stand-in for a post or article that
// has no Chinese rendering. Translation-only views print it instead of quietly
// falling back to the foreign original.
const TranslationUnavailable = "译文暂不可用"

type CommunityNote struct {
	Text string `json:"text"`
}

// LinkCard is the external link preview X attaches to a post: the panel with a
// site name, article title, description and thumbnail that replaces a bare URL.
// FxTwitter reports it as status.card; vxTwitter has no equivalent.
type LinkCard struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Domain      string `json:"domain"`
	Image       string `json:"image,omitempty"`
	ImageWidth  int64  `json:"imageWidth,omitempty"`
	ImageHeight int64  `json:"imageHeight,omitempty"`
	// Kind is the X card type: summary, summary_large_image or player. All three
	// render a static panel; player is never embedded.
	Kind string `json:"kind,omitempty"`
	// Duration is the player length as m:ss, empty when the payload has none.
	Duration string `json:"duration,omitempty"`
}

// YouTubeThumbnail returns YouTube's stable thumbnail for the video the card
// points at, or "" when the URL is not a recognizable YouTube video.
func (card *LinkCard) YouTubeThumbnail() string {
	if card == nil {
		return ""
	}
	id := youtubeVideoID(card.URL)
	if id == "" {
		return ""
	}
	return "https://i.ytimg.com/vi/" + id + "/maxresdefault.jpg"
}

// youtubeVideoID extracts the 11-character video id from the YouTube URL
// shapes X cards use: watch, shorts, live, embed and youtu.be.
func youtubeVideoID(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimPrefix(parsed.Hostname(), "www."))
	switch host {
	case "youtu.be":
		raw = parsed.Path
	case "youtube.com", "m.youtube.com":
		switch {
		case strings.HasPrefix(parsed.Path, "/watch"):
			raw = parsed.Query().Get("v")
		case strings.HasPrefix(parsed.Path, "/shorts/"):
			raw = strings.TrimPrefix(parsed.Path, "/shorts/")
		case strings.HasPrefix(parsed.Path, "/live/"):
			raw = strings.TrimPrefix(parsed.Path, "/live/")
		case strings.HasPrefix(parsed.Path, "/embed/"):
			raw = strings.TrimPrefix(parsed.Path, "/embed/")
		default:
			return ""
		}
	default:
		return ""
	}
	id := strings.Trim(raw, "/")
	if slash := strings.IndexByte(id, '/'); slash >= 0 {
		id = id[:slash]
	}
	if len(id) != 11 {
		return ""
	}
	for _, char := range id {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') && char != '_' && char != '-' {
			return ""
		}
	}
	return id
}

type Tweet struct {
	ID                 string       `json:"id"`
	Standalone         bool         `json:"standalone"` // Source context before view projection.
	URL                string       `json:"url"`
	Text               string       `json:"text"`
	Translation        string       `json:"translation,omitempty"`
	TranslationPending bool         `json:"translationPending,omitempty"`
	TranslationFailed  bool         `json:"-"` // This post's own translation attempt failed.
	ReplyingTo         *ReplyTarget `json:"replyingTo,omitempty"`
	Parent             *Tweet       `json:"parent,omitempty"`
	Quote              *Tweet       `json:"quote,omitempty"`
	// QuoteOmitted counts quote levels below the third that normalize dropped.
	// It is accumulated up the chain so the root can warn once.
	QuoteOmitted     int  `json:"quoteOmitted,omitempty"`
	QuoteUnavailable bool `json:"-"` // An upstream quote was reported without a usable ID.
	HadQuote         bool `json:"-"` // Source context survives intentionally dropping a quote.
	QuoteCycle       bool `json:"-"` // The inline quote chain terminated at a repeated status.
	// Tombstone marks a post the upstream reports as deleted or restricted.
	Tombstone         bool           `json:"tombstone,omitempty"`
	CreatedAt         string         `json:"createdAt"`
	Likes             int64          `json:"likes"`
	Retweets          int64          `json:"retweets"`
	Replies           int64          `json:"replies"`
	Views             *int64         `json:"views"`
	Bookmarks         int64          `json:"bookmarks"`
	Lang              string         `json:"lang"`
	Author            Author         `json:"author"`
	Media             []Media        `json:"media"`
	Poll              *Poll          `json:"poll"`
	Article           *Article       `json:"article"`
	CommunityNote     *CommunityNote `json:"communityNote"`
	LinkCard          *LinkCard      `json:"linkCard,omitempty"`
	PossiblySensitive bool           `json:"possiblySensitive"`
}

// IsStandalone reports whether this source tweet has no thread context and is not a tombstone.
func (t *Tweet) IsStandalone() bool {
	return t != nil && !t.Tombstone && t.ReplyingTo == nil && t.Parent == nil &&
		t.Quote == nil && !t.HadQuote && !t.QuoteUnavailable && t.QuoteOmitted == 0
}

// View selects which thread nodes, body text and media are presented.
type View struct {
	NoFather        bool
	NoSon           bool
	TranslationOnly bool
	NoMedia         bool
}

// Flags is the canonical view suffix shared by message ids and card caches.
func (v View) Flags() string {
	var flags []byte
	if v.NoFather {
		flags = append(flags, 'f')
	}
	if v.NoSon {
		flags = append(flags, 's')
	}
	if v.TranslationOnly {
		flags = append(flags, 't')
	}
	if v.NoMedia {
		flags = append(flags, 'n')
	}
	return string(flags)
}

// Prune returns a copy of the tweet without the excluded parts of its thread.
// Prune does not mutate the receiver, so cached tweets stay intact.
func (t *Tweet) Prune(view View) *Tweet {
	if t == nil || (!view.NoFather && !view.NoSon) {
		return t
	}
	copy := *t
	if view.NoFather {
		copy.Parent = nil
	}
	if view.NoSon {
		copy.Quote = nil
		copy.QuoteOmitted = 0
		copy.QuoteUnavailable = false
		copy.QuoteCycle = false
	}
	return &copy
}

// Normalize converts the three upstream payload shapes into the public model.
func Normalize(raw map[string]any) *Tweet {
	var path [MaxQuoteDepth + 1]string
	return normalize(raw, path[:0])
}

func normalize(raw map[string]any, path []string) *Tweet {
	authorRaw := object(raw["author"])
	mediaRaw := slice(object(raw["media"])["all"])
	if len(mediaRaw) == 0 {
		mediaRaw = append(mediaRaw, slice(object(raw["media"])["photos"])...)
		mediaRaw = append(mediaRaw, slice(object(raw["media"])["videos"])...)
	}
	media := normalizeMedia(mediaRaw)

	var reply *ReplyTarget
	if replyRaw := object(raw["replying_to"]); len(replyRaw) > 0 {
		reply = &ReplyTarget{
			ID:          text(replyRaw["status"]),
			ScreenName:  text(replyRaw["screen_name"]),
			DisplayName: text(replyRaw["display_name"]),
			URL:         text(replyRaw["url"]),
		}
	}

	tweet := &Tweet{
		ID:                text(raw["id"]),
		URL:               text(raw["url"]),
		Text:              text(raw["text"]),
		ReplyingTo:        reply,
		CreatedAt:         text(raw["created_at"]),
		Likes:             integer(raw["likes"]),
		Retweets:          firstInteger(raw["retweets"], raw["reposts"]),
		Replies:           integer(raw["replies"]),
		Views:             nullableInteger(raw["views"]),
		Bookmarks:         integer(raw["bookmarks"]),
		Lang:              text(raw["lang"]),
		Author:            normalizeAuthor(authorRaw),
		Media:             media,
		Poll:              normalizePoll(raw["poll"]),
		Article:           normalizeArticle(raw["article"]),
		CommunityNote:     normalizeCommunityNote(first(raw["community_note"], raw["communityNote"])),
		LinkCard:          normalizeLinkCard(raw["card"], text(raw["embed_card"])),
		PossiblySensitive: boolean(raw["possibly_sensitive"]),
		Tombstone:         IsTombstone(raw),
	}
	if quoteRaw := object(raw["quote"]); len(quoteRaw) > 0 && !tweet.Tombstone {
		tweet.HadQuote = true
		id := text(quoteRaw["id"])
		if IsTombstone(quoteRaw) || digitsOnly(id) {
			path = append(path, tweet.ID)
			if id != "" {
				for _, visited := range path {
					if visited == id {
						tweet.QuoteCycle = true
						break
					}
				}
			}
			if len(path) > MaxQuoteDepth || tweet.QuoteCycle {
				tweet.QuoteOmitted = 1
			} else {
				tweet.Quote = normalize(quoteRaw, path)
				tweet.QuoteOmitted = tweet.Quote.QuoteOmitted
			}
		} else {
			tweet.QuoteUnavailable = true
		}
	}
	return tweet
}

// IsTombstone recognizes a deleted or restricted post in the FxTwitter shape:
// either an explicit type, or a reason such as "deleted". A tombstone has no
// author or text, so it must survive normalization as a placeholder instead of
// vanishing from the quote chain.
func IsTombstone(raw map[string]any) bool {
	if strings.EqualFold(strings.TrimSpace(text(raw["type"])), "tombstone") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(text(raw["reason"]))) {
	case "deleted", "removed", "unavailable", "suspended", "protected", "withheld", "not_found", "notfound":
		return true
	}
	return false
}

func normalizeAuthor(raw map[string]any) Author {
	verified := false
	if verification := object(raw["verification"]); len(verification) > 0 {
		verified = boolean(verification["verified"])
	}
	return Author{
		ID:         firstText(raw["id"], raw["user_id"], raw["rest_id"]),
		Name:       text(raw["name"]),
		ScreenName: text(raw["screen_name"]),
		Avatar:     text(raw["avatar_url"]),
		Verified:   verified,
	}
}

func normalizeMedia(raw []map[string]any) []Media {
	// X posts can carry more than four photos (mosaic posts ship up to 9). The
	// old four-item cap silently dropped the rest.
	if len(raw) > 20 {
		raw = raw[:20]
	}
	media := make([]Media, 0, len(raw))
	for _, item := range raw {
		rawType := text(item["type"])
		kind := "video"
		if rawType == "photo" || rawType == "image" {
			kind = "photo"
		} else if rawType == "gif" {
			kind = "gif"
		}
		itemURL := text(item["url"])
		videoURL, downloadURL, hlsURL := itemURL, itemURL, ""
		var qualities []Quality
		if kind != "photo" {
			formats := slice(item["formats"])
			var mp4s []map[string]any
			for _, candidate := range formats {
				format := object(candidate)
				if text(format["container"]) == "mp4" && text(format["url"]) != "" {
					mp4s = append(mp4s, format)
				}
				if text(format["container"]) == "m3u8" && text(format["url"]) != "" {
					hlsURL = text(format["url"])
				}
			}
			sortFormats(mp4s)
			if len(mp4s) > 0 {
				preferred := mp4s[0]
				for _, format := range mp4s {
					if integer(format["bitrate"]) <= 2_500_000 {
						preferred = format
					}
				}
				videoURL = text(preferred["url"])
				downloadURL = text(mp4s[len(mp4s)-1]["url"])
				for _, format := range mp4s {
					qualityURL := text(format["url"])
					width, height := videoDimensions(qualityURL)
					qualities = append(qualities, Quality{
						URL: qualityURL, Bitrate: integer(format["bitrate"]), Width: width, Height: height,
					})
				}
			}
		}
		media = append(media, Media{
			Type: kind, URL: itemURL, VideoURL: videoURL, DownloadURL: downloadURL,
			Qualities: qualities, HLSURL: hlsURL,
			Thumb: firstText(item["thumbnail_url"], itemURL), Duration: number(item["duration"]),
			Width: integer(item["width"]), Height: integer(item["height"]), Alt: text(item["altText"]),
		})
	}
	return media
}

func sortFormats(formats []map[string]any) {
	for i := 1; i < len(formats); i++ {
		for j := i; j > 0 && integer(formats[j-1]["bitrate"]) > integer(formats[j]["bitrate"]); j-- {
			formats[j-1], formats[j] = formats[j], formats[j-1]
		}
	}
}

func videoDimensions(raw string) (int64, int64) {
	// /amplify_video/123/vid/avc1/1280x720/name.mp4
	parts := strings.Split(raw, "/")
	for _, part := range parts {
		if left, right, ok := strings.Cut(part, "x"); ok {
			width, errW := strconv.ParseInt(left, 10, 64)
			height, errH := strconv.ParseInt(right, 10, 64)
			if errW == nil && errH == nil {
				return width, height
			}
		}
	}
	return 0, 0
}

func normalizePoll(value any) *Poll {
	raw := object(value)
	if len(raw) == 0 {
		return nil
	}
	optionsRaw := slice(raw["options"])
	if len(optionsRaw) == 0 {
		optionsRaw = slice(raw["choices"])
	}
	options := make([]PollOption, 0, len(optionsRaw))
	var sum int64
	for _, optionRaw := range optionsRaw {
		option := object(optionRaw)
		votes := firstInteger(option["votes"], option["count"], option["vote_count"])
		sum += votes
		options = append(options, PollOption{
			Label:      firstText(option["label"], option["text"], option["name"]),
			Votes:      votes,
			Percentage: number(first(option["percentage"], option["percent"])),
		})
	}
	total := firstInteger(raw["total_votes"], raw["totalVotes"], raw["votes"])
	if total == 0 {
		total = sum
	}
	for i := range options {
		if options[i].Percentage == 0 && total > 0 {
			options[i].Percentage = math.Round(float64(options[i].Votes)/float64(total)*1000) / 10
		}
	}
	return &Poll{
		Options: options, TotalVotes: total,
		EndsAt: firstText(raw["ends_at"], raw["endsAt"]), Status: text(raw["status"]),
	}
}

// ArticleTextPrefix limits text by characters without splitting UTF-8.
func ArticleTextPrefix(text string, limit int) (prefix string, count int, limited bool) {
	if len(text) <= limit {
		return text, utf8.RuneCountInString(text), false
	}
	for index := range text {
		if count == limit {
			return strings.Clone(text[:index]), count, true
		}
		count++
	}
	return text, count, false
}

func normalizeArticle(value any) *Article {
	if plain, ok := value.(string); ok {
		title, _, limited := ArticleTextPrefix(plain, MaxArticleBlockRunes)
		return &Article{Title: title, Body: []ArticleBlock{}, ContentLimited: limited}
	}
	raw := object(value)
	if len(raw) == 0 {
		return nil
	}
	id := text(raw["id"])
	url := firstText(raw["url"], raw["link"])
	if url == "" && id != "" {
		url = "https://x.com/i/article/" + id
	}
	title, titleRunes, titleLimited := ArticleTextPrefix(text(raw["title"]), MaxArticleBlockRunes)
	previewSource := firstText(raw["preview_text"], raw["previewText"], raw["description"])
	preview, previewRunes, previewLimited := ArticleTextPrefix(previewSource, MaxArticleBlockRunes)
	remaining := MaxArticleRunes - titleRunes - previewRunes
	blocks, _ := object(raw["content"])["blocks"].([]any)
	limited := titleLimited || previewLimited || len(blocks) > MaxArticleBlocks
	blocks = blocks[:min(len(blocks), MaxArticleBlocks)]
	body := make([]ArticleBlock, 0, len(blocks))
	for _, blockRaw := range blocks {
		block := object(blockRaw)
		source := text(block["text"])
		if len(source) == 0 {
			continue
		}
		if remaining == 0 {
			limited = true
			break
		}
		textValue, count, trimmed := ArticleTextPrefix(source, min(remaining, MaxArticleBlockRunes))
		limited = limited || trimmed
		remaining -= count
		trimmedText := strings.TrimSpace(textValue)
		if trimmedText == "" {
			continue
		}
		if len(trimmedText) != len(textValue) {
			trimmedText = strings.Clone(trimmedText)
		}
		kind := text(block["type"])
		switch {
		case kind == "blockquote":
			kind = "quote"
		case strings.HasPrefix(kind, "header-"):
			kind = "heading"
		case kind == "unordered-list-item", kind == "ordered-list-item":
			kind = "list"
		default:
			kind = "p"
		}
		body = append(body, ArticleBlock{Type: kind, Text: trimmedText})
	}
	return &Article{
		ID: id, Title: title, PreviewText: preview, ContentLimited: limited,
		Cover: firstText(raw["cover_url"], raw["coverUrl"], raw["cover"]), URL: url, Body: body,
	}
}

func normalizeCommunityNote(value any) *CommunityNote {
	if value == nil {
		return nil
	}
	if plain, ok := value.(string); ok {
		if plain == "" {
			return nil
		}
		return &CommunityNote{Text: plain}
	}
	textValue := text(object(value)["text"])
	if textValue == "" {
		return nil
	}
	return &CommunityNote{Text: textValue}
}

// normalizeLinkCard maps FxTwitter's status.card to the public model. A post
// without a preview omits the key; a preview without a title or image still
// keeps the panel (domain and description), as design §5.3 requires. Only
// http(s) URLs with a host are accepted: a card is rendered as an <a href>, so
// other schemes must not pass.
func normalizeLinkCard(value any, embedKind string) *LinkCard {
	raw := object(value)
	if len(raw) == 0 {
		return nil
	}
	link := firstText(raw["url"])
	if !isHTTPURL(link) {
		return nil
	}
	imageURL, imageWidth, imageHeight := "", int64(0), int64(0)
	switch typed := raw["image"].(type) {
	case string:
		imageURL = firstText(typed)
	case map[string]any:
		imageURL = firstText(typed["url"])
		imageWidth = integer(typed["width"])
		imageHeight = integer(typed["height"])
	}
	if imageURL != "" && !isHTTPURL(imageURL) {
		imageURL, imageWidth, imageHeight = "", 0, 0
	}
	card := &LinkCard{
		URL:         link,
		Title:       firstText(raw["title"]),
		Description: firstText(raw["description"]),
		Domain:      firstText(raw["domain"], raw["display_url"]),
		Image:       imageURL,
		ImageWidth:  imageWidth,
		ImageHeight: imageHeight,
		Kind:        linkCardKind(raw, embedKind, link, imageWidth, imageHeight),
		Duration:    linkCardDuration(raw["duration"]),
	}
	if card.Domain == "" {
		if parsed, err := url.Parse(link); err == nil {
			card.Domain = parsed.Hostname()
		}
	}
	return card
}

// linkCardKind picks the X card type. FxTwitter exposes card_name on richer
// payloads; embed_card carries it on the v1 shape. Payloads with neither (the
// F2 quote) still need a player for a video destination, so the host and path
// are checked before falling back to the thumbnail aspect ratio.
func linkCardKind(raw map[string]any, embedKind, link string, imageWidth, imageHeight int64) string {
	for _, candidate := range []string{text(raw["card_name"]), text(raw["type"]), embedKind} {
		switch strings.TrimSpace(candidate) {
		case "summary":
			return "summary"
		case "summary_large_image":
			return "summary_large_image"
		case "player":
			return "player"
		}
	}
	if isPlayerLink(link) {
		return "player"
	}
	if imageWidth > 0 && imageHeight > 0 {
		if float64(imageWidth)/float64(imageHeight) >= 1.7 {
			return "summary_large_image"
		}
		return "summary"
	}
	if imageWidth > 0 {
		return "summary_large_image"
	}
	return "summary"
}

// isPlayerLink recognizes video destinations by host and path. Whole-domain
// matching would turn a YouTube channel page into a fake player, so each host
// only accepts its video paths.
func isPlayerLink(link string) bool {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return false
	}
	host := strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
	path := strings.ToLower(parsed.EscapedPath())
	switch host {
	case "youtu.be":
		return strings.Trim(path, "/") != ""
	case "youtube.com":
		// /watch is exact: /watchlist is a channel page, not a video.
		return path == "/watch" || hasPathPrefix(path, "/shorts/", "/live/", "/embed/")
	case "vimeo.com":
		return digitsOnly(strings.Trim(path, "/"))
	case "bilibili.com":
		return hasPathPrefix(path, "/video/")
	case "b23.tv":
		return strings.Trim(path, "/") != ""
	case "twitch.tv":
		return hasPathPrefix(path, "/videos/") || strings.Contains(path, "/clip/")
	case "dailymotion.com":
		return hasPathPrefix(path, "/video/")
	case "nicovideo.jp":
		return hasPathPrefix(path, "/watch/")
	}
	return false
}

func hasPathPrefix(path string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func digitsOnly(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// linkCardDuration normalizes card.duration, which upstream sends as seconds or
// as "m:ss", to the m:ss label the panel draws. Missing or invalid is empty so
// the duration chip is simply not drawn.
func linkCardDuration(value any) string {
	if raw, ok := value.(string); ok {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return ""
		}
		if strings.Contains(raw, ":") {
			total := 0
			for _, part := range strings.Split(raw, ":") {
				number, err := strconv.Atoi(strings.TrimSpace(part))
				if err != nil || number < 0 {
					return ""
				}
				total = total*60 + number
			}
			return formatDuration(float64(total))
		}
	}
	return formatDuration(number(value))
}

func formatDuration(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	total := int(seconds + 0.5)
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

// isHTTPURL guards every URL that ends up in an href or a media fetch. The
// hostname must be non-empty: "https://" parses fine but has no destination.
func isHTTPURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	return parsed.Hostname() != ""
}

func object(value any) map[string]any {
	if result, ok := value.(map[string]any); ok {
		return result
	}
	if result, ok := value.(map[string]interface{}); ok {
		return result
	}
	return map[string]any{}
}

func slice(value any) []map[string]any {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if mapped := object(item); len(mapped) > 0 {
			result = append(result, mapped)
		}
	}
	return result
}

func text(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	default:
		return ""
	}
}

func first(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func firstText(values ...any) string {
	for _, value := range values {
		if source := text(value); source != "" {
			if result := strings.TrimSpace(source); result != "" {
				if len(result) != len(source) {
					return strings.Clone(result)
				}
				return result
			}
		}
	}
	return ""
}

func number(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case json.Number:
		result, _ := typed.Float64()
		return result
	case string:
		result, _ := strconv.ParseFloat(typed, 64)
		return result
	default:
		return 0
	}
}

func integer(value any) int64 {
	switch typed := value.(type) {
	case float64:
		return int64(typed)
	case int:
		return int64(typed)
	case int64:
		return typed
	case json.Number:
		result, _ := typed.Int64()
		return result
	case string:
		result, _ := strconv.ParseInt(typed, 10, 64)
		return result
	default:
		return 0
	}
}

func firstInteger(values ...any) int64 {
	for _, value := range values {
		if value != nil {
			return integer(value)
		}
	}
	return 0
}

func nullableInteger(value any) *int64 {
	if value == nil {
		return nil
	}
	result := integer(value)
	if result == 0 && text(value) == "" {
		return nil
	}
	return &result
}

func boolean(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return typed == "true"
	case float64:
		return typed != 0
	default:
		return false
	}
}

func (t *Tweet) String() string {
	if t == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s (%s)", t.ID, t.Author.ScreenName)
}
