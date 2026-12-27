package rich

import (
	"html"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/abadojack/whatlanggo"

	"xpost/internal/model"
	"xpost/internal/textutil"
)

type Options struct {
	CardURL string
	// NoFoldCardURL is the card whose omission hint points to the source post.
	// Use it when rendering a fold without its full set of original media.
	NoFoldCardURL string
	VideoBase     string
	IncludeMedia  bool
	Comment       string
	// AllowMedia filters individual media items (by owner tweet id and index).
	// The Telegram handler uses it to drop URLs that Telegram could not fetch,
	// instead of losing every image in the message.
	AllowMedia func(tweetID string, index int) bool
	// VideoAsCover degrades playable videos to their thumbnail. It is used
	// when Telegram rejects a video URL, so the post keeps its cover instead of
	// silently losing the clip.
	VideoAsCover bool
	// VideoMaxHeight picks the best rendition at or below this height (720 by
	// default). It lets a rejected 720p URL fall back to 480p before cover.
	VideoMaxHeight int
	// DirectVideo points <video> at the X CDN instead of streaming the bytes
	// through this service; it avoids the free tier's outbound video cost.
	DirectVideo bool
	// TraceID is printed under the via line so a report can name one parse.
	TraceID string
	// Safe drops every structural tag Telegram might reject (blockquote,
	// figure, figcaption, aside, h3/h4, tg-slideshow) and keeps the content as
	// plain paragraphs. It is the last downgrade tier, not a style.
	Safe bool

	// rootID identifies the thread used to resolve cards on nested posts.
	rootID string

	// Set only while rendering a card-bearing fold; writeMedia records when
	// even one source media item cannot appear in that fold.
	mediaOmitted *bool
}

// Build returns a Telegram Rich Message HTML document: export card, source
// link, and the folded post/quote tree.
func Build(tweet *model.Tweet, cardURL, videoBase string) string {
	return BuildWith(tweet, Options{CardURL: cardURL, VideoBase: videoBase, IncludeMedia: true})
}

func BuildWithoutMedia(tweet *model.Tweet, cardURL, videoBase string) string {
	return BuildWith(tweet, Options{CardURL: cardURL, VideoBase: videoBase})
}

// BuildWith renders the thread in reading order: the replied-to posts oldest
// first, the quoted posts deepest first, and the main post last (matching the
// export card). Reply parents stay plain paragraphs with an "↑ 上文 N" label;
// quotes use a blockquote container with a "引用 N" first line, so the two
// levels of context stay distinguishable without arrows or colour.
//
// The message is rendered at full size first. If it breaks a Telegram budget it
// is rebuilt without media, then without translations, and only as a last
// resort cut at an element boundary. The footer and its trace id always survive.
func BuildWith(tweet *model.Tweet, options Options) string {
	if tweet == nil {
		return ""
	}
	html := buildMessage(tweet, options)
	if richFits(html) {
		return html
	}
	if options.IncludeMedia {
		options.IncludeMedia = false
		if html = buildMessage(tweet, options); richFits(html) {
			return html
		}
	}
	if html = buildMessage(stripTranslations(tweet), options); richFits(html) {
		return html
	}
	return truncateMessage(html)
}

func buildMessage(tweet *model.Tweet, options Options) string {
	options.rootID = tweet.ID
	mediaRemaining := maxRichMedia
	mediaOmitted := false
	if options.CardURL != "" {
		mediaRemaining--
		if options.NoFoldCardURL != "" {
			options.mediaOmitted = &mediaOmitted
		}
	}

	seen := map[string]bool{}
	if tweet.ID != "" {
		seen[tweet.ID] = true
	}
	parents, omitted := parentChain(tweet, seen)
	quotes, quoteOmitted := quoteChain(tweet, seen)
	if tweet.QuoteOmitted > quoteOmitted {
		quoteOmitted = tweet.QuoteOmitted
	}

	var body strings.Builder
	writeParentChain(&body, parents, omitted, options, &mediaRemaining)
	if body.Len() > 0 && len(quotes) > 0 {
		body.WriteString(`<hr/>`)
	}
	if quoteOmitted > 0 && len(quotes) > 0 {
		// The model drops levels past the third; say so instead of silently
		// shortening the quote chain.
		body.WriteString(`<p><i>引用超过 3 层，仅显示最深 3 层</i></p>`)
	}
	// Quotes, deepest first; each layer is a labelled paragraph with one more
	// arrow, and a rule separates the layers.
	for i := len(quotes) - 1; i >= 0; i-- {
		if i != len(quotes)-1 {
			body.WriteString(`<hr/>`)
		}
		writeQuoteBlock(&body, quotes[i], i+1, options, &mediaRemaining)
	}
	if body.Len() > 0 {
		// Exactly one rule above the main post; the fold never opens or closes
		// with one.
		body.WriteString(`<hr/>`)
	}
	writeAuthor(&body, tweet)
	writePostBody(&body, tweet, options, &mediaRemaining)

	var out strings.Builder
	if cardURL := options.CardURL; cardURL != "" {
		if options.NoFoldCardURL != "" && (!options.IncludeMedia || mediaOmitted) {
			cardURL = options.NoFoldCardURL
		}
		if options.Safe {
			out.WriteString(`<img src="` + html.EscapeString(cardURL) + `"/>`)
		} else {
			out.WriteString(`<figure><img src="` + html.EscapeString(cardURL) + `"/></figure>`)
		}
	}
	if source := sourceURL(tweet); source != "" {
		out.WriteString(`<footer>via: <a href="` + html.EscapeString(source) + `">` + html.EscapeString(source) + `</a>`)
		if trace := strings.TrimSpace(options.TraceID); trace != "" {
			// Same block, second line: one id the user can quote back to us.
			out.WriteString(`<br/>#` + html.EscapeString(trace))
		}
		out.WriteString(`</footer>`)
	}
	if body.Len() > 0 {
		out.WriteString(`<details><summary>` + summaryText(len(parents), len(quotes)) + `</summary>`)
		out.WriteString(body.String())
		out.WriteString(`</details>`)
	}
	if comment := strings.TrimSpace(options.Comment); comment != "" {
		if !options.Safe {
			out.WriteString(`<blockquote>`)
		}
		out.WriteString(formattedLines(comment))
		if !options.Safe {
			out.WriteString(`</blockquote>`)
		}
	}
	return out.String()
}

const (
	// maxParents caps the reply context at the same depth as the export card.
	maxParents = 3
	// maxQuotes caps how many quoted posts are shown at all.
	maxQuotes = 3
)

// parentChain lists the replied-to posts, direct parent first, so the renderer
// can label them from 1 upward while printing the oldest first. omitted counts
// replies beyond the cap.
func parentChain(tweet *model.Tweet, seen map[string]bool) (chain []*model.Tweet, omitted int) {
	for cursor := tweet; cursor != nil; {
		next := cursor.Parent
		if next == nil || (next.ID != "" && seen[next.ID]) {
			break
		}
		if next.ID != "" {
			seen[next.ID] = true
		}
		if len(chain) == maxParents {
			omitted++
		} else {
			chain = append(chain, next)
		}
		cursor = next
	}
	return chain, omitted
}

// quoteChain lists the quoted posts, direct quote first, deepest last. omitted
// counts levels past the render cap.
func quoteChain(tweet *model.Tweet, seen map[string]bool) (quotes []*model.Tweet, omitted int) {
	for cursor := tweet.Quote; cursor != nil; cursor = cursor.Quote {
		if cursor.ID != "" && seen[cursor.ID] {
			break
		}
		if cursor.ID != "" {
			seen[cursor.ID] = true
		}
		if len(quotes) == maxQuotes {
			omitted++
			continue
		}
		quotes = append(quotes, cursor)
	}
	return quotes, omitted
}

// writeParentChain prints the replied-to posts oldest first, numbered from the
// direct parent (1) upward. Layers are separated by a rule; the group never
// starts with one.
func writeParentChain(out *strings.Builder, chain []*model.Tweet, omitted int, options Options, mediaRemaining *int) {
	if omitted > 0 {
		out.WriteString(`<p><i>另有 ` + strconv.Itoa(omitted) + ` 条更早的回复未显示</i></p>`)
	}
	for index := len(chain) - 1; index >= 0; index-- {
		if index != len(chain)-1 {
			out.WriteString(`<hr/>`)
		}
		writeLabeledAuthor(out, chain[index], "⤷ 上文 "+strconv.Itoa(index+1))
		writePostBody(out, chain[index], options, mediaRemaining)
	}
}

// writeQuoteBlock prints one quoted post as a labelled paragraph. The arrow
// repeated per level carries the depth without a blockquote container.
func writeQuoteBlock(out *strings.Builder, tweet *model.Tweet, level int, options Options, mediaRemaining *int) {
	writeLabeledAuthor(out, tweet,
		strings.Repeat("⤷", level)+" 引用 "+strconv.Itoa(level))
	writePostBody(out, tweet, options, mediaRemaining)
}

func sourceURL(tweet *model.Tweet) string {
	candidate := strings.TrimSpace(tweet.URL)
	if parsed, err := url.Parse(candidate); err == nil {
		switch strings.ToLower(parsed.Hostname()) {
		case "x.com", "www.x.com", "mobile.x.com", "twitter.com", "www.twitter.com":
			return "https://x.com" + parsed.Path + parsed.RawQuery
		}
	}
	screen := tweet.Author.ScreenName
	if screen == "" {
		screen = "i"
	}
	if tweet.ID == "" {
		return ""
	}
	return "https://x.com/" + url.PathEscape(screen) + "/status/" + url.PathEscape(tweet.ID)
}

// postURL is the canonical x.com status link built from the author and id. The
// article footer always uses this shape: an article carrier sometimes arrives
// with an /i/status/ URL, which does not name the author's post.
func postURL(tweet *model.Tweet) string {
	screen := strings.TrimSpace(tweet.Author.ScreenName)
	if screen == "" {
		screen = "i"
	}
	if tweet.ID == "" {
		return ""
	}
	return "https://x.com/" + url.PathEscape(screen) + "/status/" + url.PathEscape(tweet.ID)
}

func writeAuthor(out *strings.Builder, tweet *model.Tweet) {
	writeLabeledAuthor(out, tweet, "")
}

// writeLabeledAuthor prints the bold author line, optionally prefixed by the
// context label ("↑ 上文 1", "引用 2"). The separator belongs to the label, so
// the main-post line keeps its plain "Name (@handle)" shape.
func writeLabeledAuthor(out *strings.Builder, tweet *model.Tweet, label string) {
	identity := authorIdentity(tweet)
	if identity == "" {
		return
	}
	if label != "" {
		identity = label + " · " + identity
	}
	out.WriteString(`<p><b>` + html.EscapeString(textutil.SpaceCJK(identity)) + `</b></p><p>&nbsp;</p>`)
}

func authorIdentity(tweet *model.Tweet) string {
	name := strings.TrimSpace(tweet.Author.Name)
	if name == "" {
		name = strings.TrimSpace(tweet.Author.ScreenName)
	}
	screen := strings.TrimSpace(tweet.Author.ScreenName)
	switch {
	case name != "" && screen != "":
		return name + " (@" + screen + ")"
	case screen != "":
		return "@" + screen
	default:
		return name
	}
}

const (
	// bodyTextRunes is a safety cap, not a display budget: a normal post,
	// reply or quote is shown in full; only a body past 20000 runes is cut,
	// with a notice saying how much was omitted.
	bodyTextRunes = 20000
)

// writeText prints the translation first and the original below it: the reader
// sees the rendering before the source, matching the user's decision that
// overrides design v2's original-first order. Both go through the same URL
// deletion as the export card: the link card and article block below already
// carry the destination, so the body must not repeat it as a URL. A post
// that did not require translation keeps the plain body and no labels.
func writeText(out *strings.Builder, tweet *model.Tweet, limit int) {
	original := strings.TrimSpace(stripBodyLinks(tweet.Text, tweet))
	translated := strings.TrimSpace(stripBodyLinks(tweet.Translation, tweet))
	if translated == "" || translated == original {
		if tweet.TranslationFailed && original != "" {
			out.WriteString(`<p><b>原文 · ` + model.TranslationUnavailable + `</b></p>`)
		}
		writeBodyText(out, original, limit)
		return
	}
	label := "译文"
	if tweet.TranslationPending {
		label = "译文 · 可能不完整"
	}
	out.WriteString(`<p><b>` + html.EscapeString(label) + `</b></p>`)
	writeBodyText(out, translated, limit)
	if original == "" {
		return
	}
	// The blank paragraph is the gap between the two blocks; the 原文 label
	// stays tight against its body.
	out.WriteString(`<p>&nbsp;</p><p><b>原文</b></p>`)
	writeBodyText(out, original, limit)
}

func writeBodyText(out *strings.Builder, value string, limit int) {
	formatted, cut := formatLongText(value, limit)
	out.WriteString(formattedLines(formatted))
	if cut {
		out.WriteString(`<p><i>正文共 ` + strconv.Itoa(len([]rune(value))) +
			` 字，此处显示前 ` + strconv.Itoa(limit) + ` 字</i></p>`)
	}
}

// formatLongText caps one body at limit runes and reports whether it was cut.
func formatLongText(value string, limit int) (string, bool) {
	runes := []rune(value)
	if limit <= 0 || len(runes) <= limit {
		return value, false
	}
	return string(runes[:limit]), true
}

// stripBodyLinks deletes the destinations the message already carries as a
// panel: the link card URL and the article link. Deletion, not a domain
// substitution, so the panel is the only place the domain appears.
func stripBodyLinks(value string, tweet *model.Tweet) string {
	return stripArticleURL(stripLinkCardURL(value, tweet.LinkCard), tweet.Article)
}

func stripLinkCardURL(value string, card *model.LinkCard) string {
	if card == nil || strings.TrimSpace(card.URL) == "" {
		return value
	}
	stripped := stripMatchingURL(value, card.URL)
	if stripped == value {
		return value
	}
	return collapseBlankLines(stripped)
}

// stripMatchingURL deletes every body copy of a destination the panel already
// carries, so the same link cannot survive with a different tracking query.
func stripMatchingURL(value, target string) string {
	for {
		next, found := textutil.StripURL(value, target)
		if !found {
			return value
		}
		value = next
	}
}

// writePostBody prints one post's content in the order both ends share: text,
// media, link card, article, poll, community note. A node whose payload holds
// nothing says so instead of leaving an empty author line behind.
func writePostBody(out *strings.Builder, tweet *model.Tweet, options Options, mediaRemaining *int) {
	if tweet.Tombstone {
		out.WriteString(`<p><i>原帖不可用（已删除/受限）</i></p>`)
		return
	}
	if emptyPost(tweet) {
		out.WriteString(`<p><i>原帖不可用</i></p>`)
		return
	}
	bodyStart := out.Len()
	writeText(out, tweet, bodyTextRunes)
	if options.IncludeMedia {
		*mediaRemaining -= writeMedia(out, tweet, options, *mediaRemaining)
	}
	linkOptions := options
	if *mediaRemaining == 0 {
		linkOptions.IncludeMedia = false
	}
	if writeLinkCard(out, tweet, linkOptions) {
		*mediaRemaining--
	}
	// The author line already ends with a blank paragraph. Only add another
	// gap before the article when the post has body content between them, or
	// when there is no author line to provide the separator.
	articleGap := out.Len() > bodyStart || authorIdentity(tweet) == ""
	writeArticle(out, tweet.Article, options, articleGap)
	writePoll(out, tweet.Poll)
	writeCommunityNote(out, tweet.CommunityNote, options)
}

// emptyPost reports whether a thread node carries no payload at all: a
// tombstone or a failed upstream fetch.
func emptyPost(tweet *model.Tweet) bool {
	return authorIdentity(tweet) == "" &&
		strings.TrimSpace(tweet.Text) == "" &&
		strings.TrimSpace(tweet.Translation) == "" &&
		len(tweet.Media) == 0 &&
		tweet.LinkCard == nil &&
		tweet.Article == nil &&
		tweet.Poll == nil &&
		tweet.CommunityNote == nil
}

// writePoll renders the vote as text: a bold total and status line, then one
// list item per option with its share and count.
func writePoll(out *strings.Builder, poll *model.Poll) {
	if poll == nil || len(poll.Options) == 0 {
		return
	}
	out.WriteString(`<p><b>投票 · 共 ` + formatCount(poll.TotalVotes) + ` 票 · ` + pollStatus(poll) + `</b></p><ul>`)
	for index, option := range poll.Options {
		label := strings.TrimSpace(textutil.SpaceCJK(option.Label))
		if label == "" {
			label = "选项 " + strconv.Itoa(index+1)
		}
		out.WriteString(`<li>` + html.EscapeString(label) + ` — ` +
			strconv.FormatFloat(option.Percentage, 'f', -1, 64) + `% · ` +
			formatCount(option.Votes) + ` 票</li>`)
	}
	out.WriteString(`</ul>`)
}

func pollStatus(poll *model.Poll) string {
	switch strings.ToLower(strings.TrimSpace(poll.Status)) {
	case "ended", "closed", "final":
		return "已结束"
	}
	if ends := strings.TrimSpace(poll.EndsAt); ends != "" {
		return "进行中 · " + html.EscapeString(ends) + " 截止"
	}
	return "进行中"
}

// communityNoteRunes caps the note text; the aside must not outweigh the post
// it annotates.
const communityNoteRunes = 600

// writeCommunityNote is the crowd-sourced context under a post. The cite
// element is the native attribution, so no dash is written by hand; the safe
// tier keeps the text and turns the aside into a labelled paragraph.
func writeCommunityNote(out *strings.Builder, note *model.CommunityNote, options Options) {
	if note == nil {
		return
	}
	text := strings.TrimSpace(textutil.SpaceCJK(note.Text))
	if text == "" {
		return
	}
	formatted, cut := formatLongText(text, communityNoteRunes)
	if !options.Safe {
		out.WriteString(`<aside>`)
	}
	out.WriteString(formattedLines(formatted))
	if cut {
		out.WriteString(`<p><i>笔记共 ` + strconv.Itoa(len([]rune(text))) +
			` 字，此处显示前 ` + strconv.Itoa(communityNoteRunes) + ` 字</i></p>`)
	}
	if options.Safe {
		out.WriteString(`<p><i>社区笔记</i></p>`)
	} else {
		out.WriteString(`<cite>社区笔记</cite></aside>`)
	}
}

// formatCount adds thousands separators: a vote total reads 12,480, not 12480.
func formatCount(value int64) string {
	sign := ""
	if value < 0 {
		sign, value = "-", -value
	}
	digits := strconv.FormatInt(value, 10)
	var out strings.Builder
	for index, digit := range digits {
		if index > 0 && (len(digits)-index)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(digit)
	}
	return sign + out.String()
}

// articleURL is the link the article block points at: the payload URL, or the
// canonical x.com path derived from its id.
func articleURL(article *model.Article) string {
	if article == nil {
		return ""
	}
	if link := httpLink(article.URL); link != "" {
		return link
	}
	if id := strings.TrimSpace(article.ID); id != "" {
		return httpLink("https://x.com/i/article/" + id)
	}
	return ""
}

// stripArticleURL removes the article link the post body repeats; the article
// block below already links it. The link is matched by destination
// (textutil.LinkKey), so ?s=20 and other tracking parameters disappear with it.
// A line that only held the URL disappears too, and blank lines left adjacent
// by that removal are folded, so no empty paragraph is left in the body.
func stripArticleURL(value string, article *model.Article) string {
	// Same guard as writeArticle: without a title there is no block to carry
	// the link, so the body must keep it.
	if article == nil || strings.TrimSpace(article.Title) == "" {
		return value
	}
	link := articleURL(article)
	if link == "" {
		return value
	}
	stripped := stripMatchingURL(value, link)
	if stripped == value {
		return value
	}
	return collapseBlankLines(stripped)
}

// collapseBlankLines keeps at most one blank line between paragraphs. Two
// blank lines around a removed URL would otherwise read as a doubled gap.
func collapseBlankLines(value string) string {
	var out strings.Builder
	out.Grow(len(value))
	newlines := 0
	for _, r := range value {
		if r == '\n' {
			newlines++
			if newlines > 2 {
				continue
			}
		} else {
			newlines = 0
		}
		out.WriteRune(r)
	}
	return out.String()
}

// writeLinkCard renders an ordinary preview as one composed image with a real
// link beneath it. If the panel is unavailable, the text and link survive.
// A player card keeps its existing static cover layout.
func writeLinkCard(out *strings.Builder, tweet *model.Tweet, options Options) bool {
	card := tweet.LinkCard
	if card == nil {
		return false
	}
	if linkCardIsPlayer(card) {
		return writePlayerCard(out, tweet, card, options)
	}
	href := html.EscapeString(linkCardHTTPURL(card.URL))
	title := strings.Join(strings.Fields(textutil.SpaceCJK(card.Title)), " ")
	if href != "" {
		if source := linkPanelURL(tweet, card, options); source != "" {
			caption := "开启原链接"
			if title != "" {
				var cut bool
				caption, cut = formatLongText(title, mediaCaptionRunes)
				if cut {
					caption += "…"
				}
			}
			out.WriteString(`<figure><img src="` + html.EscapeString(source) + `"/><figcaption><a href="` +
				href + `">` + html.EscapeString(caption) + `</a></figcaption></figure>`)
			return true
		}
	}

	domain := strings.Join(strings.Fields(linkCardDomain(card)), " ")
	if domain != "" && (title != "" || href == "") {
		out.WriteString(`<p><i>` + html.EscapeString(domain) + `</i></p>`)
	}
	if title == "" && href != "" {
		title = domain
	}
	if title != "" {
		label := html.EscapeString(title)
		if href != "" {
			label = `<a href="` + href + `">` + label + `</a>`
		}
		out.WriteString(`<p><b>` + label + `</b></p>`)
	}
	for _, paragraph := range linkDescriptionParagraphs(card.Description) {
		out.WriteString(`<p>` + html.EscapeString(paragraph) + `</p>`)
	}
	return false
}

func linkPanelURL(tweet *model.Tweet, card *model.LinkCard, options Options) string {
	if !options.IncludeMedia || options.Safe || !linkPanelID(tweet.ID) || !linkPanelID(options.rootID) {
		return ""
	}
	base := linkCardHTTPURL(options.VideoBase)
	if base == "" || strings.ContainsAny(base, "?#") || linkCardHTTPURL(card.Image) == "" {
		return ""
	}
	// The thumbnail's slot follows the owner's native media, even when some
	// originals were filtered from this render.
	if options.AllowMedia != nil && !options.AllowMedia(tweet.ID, len(tweet.Media)) {
		return ""
	}
	source := strings.TrimRight(base, "/") + "/api/card/" + tweet.ID + "?panel=link"
	if options.rootID != tweet.ID {
		source += "&root=" + options.rootID
	}
	return source
}

// Match the card endpoint's decimal ID format without rewriting the IDs.
func linkPanelID(id string) bool {
	if len(id) == 0 || len(id) > 20 {
		return false
	}
	for _, digit := range id {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// Validate without serializing the parsed URL: query and path spelling from
// the original destination should be preserved in the caption and fallback.
func linkCardHTTPURL(value string) string {
	value = strings.TrimSpace(value)
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	return value
}

// writePlayerCard renders the video panel: the cover with the title as its
// caption, the title itself linking to the untouched destination. Telegram
// cannot play a watch page, so the linked title is the payload; the card
// description and a separate URL line are omitted, and no play marker or 视频
// label is invented.
func writePlayerCard(out *strings.Builder, tweet *model.Tweet, card *model.LinkCard, options Options) bool {
	title := strings.TrimSpace(textutil.SpaceCJK(card.Title))
	if title == "" {
		title = linkCardDomain(card)
	}
	if title == "" {
		if cardImageAllowed(tweet, card, options) {
			cover := linkCardCover(card)
			source := mediaURL(options.VideoBase, "/api/img", cover, imageExt(cover))
			out.WriteString(`<figure><img src="` + html.EscapeString(source) + `"/></figure>`)
			return true
		}
		return false
	}
	linked := html.EscapeString(title)
	if href := httpLink(card.URL); href != "" {
		linked = `<a href="` + html.EscapeString(href) + `">` + linked + `</a>`
	}
	if !cardImageAllowed(tweet, card, options) {
		out.WriteString(`<p>` + linked + `</p>`)
		return false
	}
	cover := linkCardCover(card)
	source := html.EscapeString(mediaURL(options.VideoBase, "/api/img", cover, imageExt(cover)))
	if options.Safe {
		out.WriteString(`<img src="` + source + `"/><p><i>` + linked + `</i></p>`)
		return true
	}
	out.WriteString(`<figure><img src="` + source + `"/><figcaption>` + linked + `</figcaption></figure>`)
	return true
}

// linkCardCover is the image the panel shows. A player card prefers YouTube's
// stable thumbnail: pbs.twimg.com card_img URLs time out, and the proxy now
// fails instead of returning a colour placeholder.
func linkCardCover(card *model.LinkCard) string {
	if card == nil {
		return ""
	}
	if linkCardIsPlayer(card) {
		if thumbnail := card.YouTubeThumbnail(); thumbnail != "" {
			return thumbnail
		}
	}
	return card.Image
}

// cardImageAllowed reports whether the card thumbnail survives the media tier
// and the per-message media filter.
func cardImageAllowed(tweet *model.Tweet, card *model.LinkCard, options Options) bool {
	if !options.IncludeMedia || strings.TrimSpace(linkCardCover(card)) == "" {
		return false
	}
	return options.AllowMedia == nil || options.AllowMedia(tweet.ID, len(tweet.Media))
}

// linkCardIsPlayer recognizes video destinations even when upstream labels
// them summary_large_image (the production F2 shape): the video panel must not
// depend on one card_name value.
func linkCardIsPlayer(card *model.LinkCard) bool {
	if card == nil {
		return false
	}
	if card.Kind == "player" {
		return true
	}
	parsed, err := url.Parse(strings.TrimSpace(card.URL))
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimPrefix(parsed.Hostname(), "www.")) {
	case "youtube.com", "m.youtube.com":
		return strings.HasPrefix(parsed.Path, "/watch") ||
			strings.HasPrefix(parsed.Path, "/shorts/") ||
			strings.HasPrefix(parsed.Path, "/live/")
	case "youtu.be":
		return strings.Trim(parsed.Path, "/") != ""
	case "vimeo.com":
		return true
	}
	return false
}

// linkDescriptionRunes caps one summary paragraph; at most two paragraphs are
// printed, so a long description cannot push the post itself out of view.
const (
	linkDescriptionRunes = 120
	linkDescriptionCount = 2
)

func linkDescriptionParagraphs(value string) []string {
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) == 0 {
		return nil
	}
	var paragraphs []string
	for start := 0; start < len(runes) && len(paragraphs) < linkDescriptionCount; start += linkDescriptionRunes {
		end := start + linkDescriptionRunes
		if end > len(runes) {
			end = len(runes)
		}
		paragraphs = append(paragraphs, string(runes[start:end]))
	}
	if len(runes) > linkDescriptionRunes*linkDescriptionCount {
		paragraphs[len(paragraphs)-1] += "…"
	}
	return paragraphs
}

// linkCardDomain is the site name the preview points at; upstream normally
// sends a display domain, the URL host is the fallback.
func linkCardDomain(card *model.LinkCard) string {
	if card == nil {
		return ""
	}
	if domain := strings.TrimSpace(card.Domain); domain != "" {
		return domain
	}
	parsed, err := url.Parse(strings.TrimSpace(card.URL))
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Host
}

// httpLink keeps only http(s) URLs in an href; any other scheme must never
// become a clickable link in the message.
func httpLink(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" {
		return ""
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	return parsed.String()
}

func formattedLines(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if strings.TrimSpace(text) == "" {
		return ""
	}
	var out strings.Builder
	blank := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			// Telegram clients fold <p><br/></p> away, collapsing paragraphs
			// into one wall; a non-breaking space survives as a visible gap.
			if !blank {
				out.WriteString(`<p>&nbsp;</p>`)
			}
			blank = true
			continue
		}
		out.WriteString(`<p>` + html.EscapeString(textutil.SpaceCJK(line)) + `</p>`)
		blank = false
	}
	return out.String()
}

const (
	mediaCaptionRunes = 100
)

// TextTranslationFoldSummary is the base label of the folded source under the
// visible translation. The long-source style appends the detected source
// language in parentheses: "原文（English）"; when no language can be
// identified the summary stays "原文".
const TextTranslationFoldSummary = "原文"

const (
	textTranslationTruncatedHTML  = `<p><i>内容过长，已截断</i></p>`
	textTranslationTruncatedPlain = "\n\n（内容过长，已截断）"
	textTranslationPlainMaxRunes  = 4096
	// textTranslationExpandMaxLines is the source-length threshold between the
	// two output styles. At or below it the translation and source are both
	// shown in full with their labels (style C): on a phone bubble that is at
	// most about 5 translation lines + 5 source lines + 2 label lines, roughly
	// 12 lines, which does not noticeably stretch the chat bubble. A longer
	// source folds behind <details> (style B) so the translation stays visible
	// without pushing the original into the reader's face.
	textTranslationExpandMaxLines = 5
	// textTranslationLineColumns is a conservative half-width column count for
	// one line of a phone chat bubble: about 22 CJK/full-width glyphs or 44
	// half-width characters.
	textTranslationLineColumns = 44
)

// BuildTextTranslation renders a translated plain-text message with no export
// card, via link, or trace id attached. Short sources show both languages in
// full (译文 label, translation, rule, 原文 label, source). Long sources keep
// the translation visible and fold the source behind a <details> block whose
// summary names the detected source language. Identical text stays a single
// copy. HTML is escaped and paragraphs follow the same rules as the rest of
// the rich renderer.
func BuildTextTranslation(source, translation string) string {
	source = strings.TrimSpace(textutil.SpaceCJK(source))
	translation = strings.TrimSpace(textutil.SpaceCJK(translation))
	if translation == "" {
		translation = source
	}
	same := translation == source
	expanded := estimatedDisplayLines(source) <= textTranslationExpandMaxLines
	summary := TextTranslationFoldSummary
	if !expanded && !same {
		if label := sourceLanguageLabel(source); label != "" {
			summary += "（" + html.EscapeString(label) + "）"
		}
	}
	render := func(visible, original string, visibleTruncated, originalTruncated bool) string {
		var out strings.Builder
		if same {
			out.WriteString(formattedLines(visible))
			if visibleTruncated {
				out.WriteString(textTranslationTruncatedHTML)
			}
			return out.String()
		}
		if expanded {
			out.WriteString(`<p><b>译文</b></p>`)
			out.WriteString(formattedLines(visible))
			if visibleTruncated {
				out.WriteString(textTranslationTruncatedHTML)
			}
			out.WriteString(`<hr/>`)
			out.WriteString(`<p><b>原文</b></p>`)
			out.WriteString(formattedLines(original))
			if originalTruncated {
				out.WriteString(textTranslationTruncatedHTML)
			}
			return out.String()
		}
		out.WriteString(formattedLines(visible))
		if visibleTruncated {
			out.WriteString(textTranslationTruncatedHTML)
		}
		out.WriteString(`<details><summary>` + summary + `</summary>`)
		out.WriteString(formattedLines(original))
		if originalTruncated {
			out.WriteString(textTranslationTruncatedHTML)
		}
		out.WriteString(`</details>`)
		return out.String()
	}
	document := render(translation, source, false, false)
	if richFits(document) {
		return document
	}
	if !same {
		// Give the source the first chance to yield: it is secondary content,
		// so a small translation should stay intact when the original is what
		// pushed the document over a limit.
		fitted := fitRenderedText(source, "…", func(candidate string) bool {
			return richFits(render(translation, candidate, false, true))
		})
		if richFits(render(translation, fitted, false, true)) {
			return render(translation, fitted, false, true)
		}
	}
	translation = fitRenderedText(translation, "…", func(candidate string) bool {
		return richFits(render(candidate, source, true, false))
	})
	sourceTruncated := false
	if !richFits(render(translation, source, true, false)) && !same {
		source = fitRenderedText(source, "…", func(candidate string) bool {
			return richFits(render(translation, candidate, true, true))
		})
		sourceTruncated = true
	}
	return render(translation, source, true, sourceTruncated)
}

// estimatedDisplayLines approximates how many lines the source occupies in a
// phone chat bubble. It accounts for explicit line breaks (including empty
// lines, which still take a row) and soft wrapping by a conservative column
// width; wide CJK glyphs and most emoji count as two columns.
func estimatedDisplayLines(value string) int {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	total := 0
	for _, line := range strings.Split(value, "\n") {
		columns := 0
		for _, r := range line {
			columns += runeDisplayColumns(r)
		}
		wrapped := (columns + textTranslationLineColumns - 1) / textTranslationLineColumns
		if wrapped < 1 {
			wrapped = 1
		}
		total += wrapped
	}
	return total
}

// runeDisplayColumns returns the chat-bubble columns one rune occupies.
// Combining marks, joiners and variation selectors attach to the previous
// glyph and take no width.
func runeDisplayColumns(r rune) int {
	switch {
	case r == '\u200d', r == '\ufe0f', r >= 0x1f3fb && r <= 0x1f3ff:
		return 0
	case unicode.Is(unicode.Mn, r), unicode.Is(unicode.Me, r), unicode.Is(unicode.Cf, r):
		return 0
	case isWideRune(r):
		return 2
	default:
		return 1
	}
}

func isWideRune(r rune) bool {
	if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Bopomofo) {
		return true
	}
	switch {
	case r >= 0x1100 && r <= 0x115f, // Hangul Jamo
		r >= 0x2e80 && r <= 0x303e, // CJK radicals and punctuation
		r >= 0x3040 && r <= 0x33ff, // Kana, Hangul compatibility and CJK symbols
		r >= 0xfe30 && r <= 0xfe4f, // CJK compatibility forms
		r >= 0xff00 && r <= 0xff60, // full-width forms
		r >= 0xffe0 && r <= 0xffe6,
		r >= 0x2600 && r <= 0x27bf,   // symbols and dingbats often rendered as emoji
		r >= 0x1f000 && r <= 0x1faff: // emoji
		return true
	}
	return false
}

// sourceLanguageLabel names the source language by its own endonym (English,
// 日本語, 한국어, Français, 中文...). URLs are ignored so a link-only source is
// treated as undetermined instead of being guessed from the domain. When no
// language can be determined it returns "", letting callers omit the
// parenthetical.
func sourceLanguageLabel(source string) string {
	sample := languageSample(source)
	if sample == "" {
		return ""
	}
	// Letters that only one or two Cyrillic languages use are stronger evidence
	// than whatlanggo's short-text trigram profile, which can confuse Russian
	// with Bulgarian on a single sentence.
	if label, ok := cyrillicLanguage(sample); ok {
		return label
	}
	info := whatlanggo.Detect(sample)
	// whatlanggo's Cyrillic trigram profiles need a full sentence to be
	// reliable, and a single quoted foreign letter can mislead short text.
	// When it is not reliable on Cyrillic-dominant text, vote by common
	// function words (the same fallback used for short Latin phrases).
	if cyrillicDominant(sample) && !info.IsReliable() {
		if label := cyrillicWordGuess(sample); label != "" {
			return label
		}
	}
	if info.Lang >= 0 && (info.IsReliable() || info.Confidence >= 0.25) {
		if name, ok := languageEndonyms[info.Lang]; ok {
			return name
		}
		if name := info.Lang.String(); name != "" {
			return name
		}
		if code := info.Lang.Iso6393(); code != "" {
			return code
		}
	}
	// whatlanggo is often unreliable on short Latin phrases ("Hello world"
	// scores 0.02 for Dutch). A small function-word vote recovers common short
	// phrases without inventing a language when nothing matches.
	return latinLanguageGuess(sample)
}

// cyrillicDominant reports whether Cyrillic letters make up the majority of
// the sample's letters. A Latin sentence quoting a Cyrillic word therefore
// keeps its Latin language.
func cyrillicDominant(sample string) bool {
	totalLetters, cyrillicLetters := 0, 0
	for _, r := range sample {
		if !unicode.IsLetter(r) {
			continue
		}
		totalLetters++
		if unicode.Is(unicode.Cyrillic, r) {
			cyrillicLetters++
		}
	}
	return totalLetters > 0 && cyrillicLetters*2 > totalLetters
}

// cyrillicLanguage recognizes only unambiguous Cyrillic letter paths before
// falling back to whatlanggo. Letters shared by several languages (ы/э/ё/і)
// are deliberately not guessed here.
func cyrillicLanguage(sample string) (string, bool) {
	if !cyrillicDominant(sample) {
		return "", false
	}
	for _, r := range sample {
		switch unicode.ToLower(r) {
		case 'ї', 'є', 'ґ':
			return "Українська", true
		case 'ў':
			return "Беларуская", true
		case 'ђ', 'ћ', 'џ', 'љ', 'њ':
			return "Српски", true
		}
	}
	return "", false
}

type cyrillicLanguageProfile struct {
	label string
	words map[string]struct{}
}

var cyrillicLanguageProfiles = []cyrillicLanguageProfile{
	{"Русский", wordSet("это", "есть", "нет", "её", "привет", "дела", "сегодня", "хорошая", "погода", "русский", "русском", "языке", "исходный", "был", "была", "были", "будет", "быть", "когда", "если", "уже", "или", "только", "тоже", "очень", "себя", "меня", "тебя", "его", "она", "они", "что", "как", "так", "все", "ещё", "еще", "для", "без", "можно", "кто", "этот", "эта", "эти", "того", "этого", "потому", "чтобы")},
	{"Беларуская", wordSet("гэта", "гэты", "гэтая", "гэтага", "гэтай", "тэкст", "беларускай", "беларуская", "беларускі", "беларусі", "беларусь", "мове", "мова", "мовы", "жывем", "жыве", "жыць", "што", "як", "які", "якая", "ёсць", "няма", "але", "або", "ці", "вельмі", "тут", "там", "дзе", "калі", "таму", "тады", "таксама", "толькі", "можа", "трэба", "быў", "была", "былі", "будзе", "сваю", "сваёй", "дзякуй", "прывітанне", "добра")},
	{"Українська", wordSet("це", "цей", "ця", "ці", "що", "як", "який", "яка", "яке", "які", "та", "є", "немає", "був", "була", "були", "буде", "нічого", "український", "українська", "українському", "мова", "мові", "мови", "привіт", "дякую", "дуже", "тому", "тоді", "також", "тільки", "може", "треба", "тебе", "мені", "його", "її", "їх", "ще", "вже", "теж")},
	{"Српски", wordSet("ово", "овај", "ова", "је", "су", "није", "што", "који", "која", "које", "српски", "али", "или", "ако", "када", "где", "зашто", "био", "била", "били", "ће", "сада", "увек", "никад", "веома", "врло", "такође", "него", "човек")},
	{"Български", wordSet("това", "този", "тази", "тези", "съм", "сме", "сте", "ще", "бил", "била", "били", "има", "няма", "много", "добре", "благодаря", "здравей", "български", "език", "който", "която", "което", "които", "защото", "когато", "където", "така", "също", "само", "сега", "винаги", "никога", "хора")},
}

// cyrillicWordGuess votes by common Cyrillic function words when whatlanggo
// cannot reliably classify a short Cyrillic text. A tie abstains.
func cyrillicWordGuess(sample string) string {
	tokens := strings.FieldsFunc(strings.ToLower(sample), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
	if len(tokens) == 0 {
		return ""
	}
	best, bestScore, tied := "", 0, false
	for _, profile := range cyrillicLanguageProfiles {
		score := 0
		for _, token := range tokens {
			if _, ok := profile.words[token]; ok {
				score++
			}
		}
		switch {
		case score > bestScore:
			best, bestScore, tied = profile.label, score, false
		case score == bestScore && score > 0:
			tied = true
		}
	}
	if tied {
		return ""
	}
	return best
}

type latinLanguageProfile struct {
	label string
	words map[string]struct{}
}

func wordSet(words ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(words))
	for _, word := range words {
		set[word] = struct{}{}
	}
	return set
}

var latinLanguageProfiles = []latinLanguageProfile{
	{"English", wordSet("a", "an", "and", "are", "as", "at", "be", "but", "by", "can", "do", "does", "for", "from", "good", "has", "have", "he", "hello", "hi", "how", "i", "in", "is", "it", "morning", "my", "not", "of", "on", "or", "she", "text", "that", "the", "this", "to", "was", "we", "were", "what", "when", "where", "who", "why", "will", "with", "world", "you", "your")},
	{"Français", wordSet("au", "aux", "avec", "bonjour", "ce", "cette", "dans", "de", "des", "du", "elle", "en", "est", "et", "français", "il", "la", "le", "les", "mais", "monde", "nous", "ou", "où", "pas", "pour", "que", "qui", "sur", "texte", "un", "une", "vous")},
	{"Deutsch", wordSet("am", "auch", "auf", "aus", "aber", "bei", "das", "dem", "den", "der", "des", "deutsch", "die", "dies", "du", "ein", "eine", "einem", "einen", "es", "für", "hallo", "ich", "im", "ist", "mit", "nach", "nicht", "oder", "sich", "sie", "text", "über", "und", "vom", "von", "welt", "wie", "wir", "zu")},
	{"Español", wordSet("al", "como", "con", "de", "del", "el", "en", "es", "español", "esta", "este", "estas", "estos", "hola", "la", "las", "lo", "los", "más", "mundo", "no", "para", "pero", "por", "que", "se", "su", "sus", "texto", "un", "una", "y")},
	{"Português", wordSet("a", "as", "com", "como", "da", "das", "de", "do", "dos", "e", "em", "é", "mais", "mas", "mundo", "não", "no", "na", "o", "olá", "os", "para", "por", "português", "que", "se", "texto", "um", "uma")},
	{"Italiano", wordSet("che", "ciao", "come", "con", "di", "è", "e", "gli", "il", "italiano", "la", "le", "lo", "ma", "mondo", "nel", "nella", "non", "per", "più", "questo", "questa", "si", "testo", "un", "una")},
	{"Nederlands", wordSet("de", "een", "en", "er", "hallo", "het", "in", "is", "maar", "met", "niet", "of", "op", "te", "van", "voor", "wereld", "zijn")},
}

// latinLanguageGuess votes by common function words. A tie abstains so an
// ambiguous phrasing stays undetermined instead of picking a random language.
func latinLanguageGuess(sample string) string {
	tokens := strings.FieldsFunc(strings.ToLower(sample), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
	if len(tokens) == 0 {
		return ""
	}
	best, bestScore, tied := "", 0, false
	for _, profile := range latinLanguageProfiles {
		score := 0
		for _, token := range tokens {
			if _, ok := profile.words[token]; ok {
				score++
			}
		}
		switch {
		case score > bestScore:
			best, bestScore, tied = profile.label, score, false
		case score == bestScore && score > 0:
			tied = true
		}
	}
	if tied {
		return ""
	}
	return best
}

// languageSample drops URLs and requires at least one letter. Digits, emoji
// and punctuation alone carry no language signal.
func languageSample(source string) string {
	var text strings.Builder
	for _, segment := range textutil.SplitURLs(source) {
		if segment.URL {
			continue
		}
		text.WriteString(segment.Text)
		text.WriteByte(' ')
	}
	sample := strings.TrimSpace(text.String())
	for _, r := range sample {
		if unicode.IsLetter(r) {
			return sample
		}
	}
	return ""
}

// languageEndonyms maps each whatlanggo language to its native name. An
// unmapped or unknown language falls back to whatlanggo's common name or ISO
// code rather than a fixed "English" placeholder.
var languageEndonyms = map[whatlanggo.Lang]string{
	whatlanggo.Afr: "Afrikaans",
	whatlanggo.Aka: "Akan",
	whatlanggo.Amh: "አማርኛ",
	whatlanggo.Arb: "العربية",
	whatlanggo.Azj: "Azərbaycan dili",
	whatlanggo.Bel: "Беларуская",
	whatlanggo.Ben: "বাংলা",
	whatlanggo.Bho: "भोजपुरी",
	whatlanggo.Bul: "Български",
	whatlanggo.Ceb: "Cebuano",
	whatlanggo.Ces: "Čeština",
	whatlanggo.Cmn: "中文",
	whatlanggo.Dan: "Dansk",
	whatlanggo.Deu: "Deutsch",
	whatlanggo.Ell: "Ελληνικά",
	whatlanggo.Eng: "English",
	whatlanggo.Epo: "Esperanto",
	whatlanggo.Est: "Eesti",
	whatlanggo.Fin: "Suomi",
	whatlanggo.Fra: "Français",
	whatlanggo.Guj: "ગુજરાતી",
	whatlanggo.Hat: "Kreyòl ayisyen",
	whatlanggo.Hau: "Hausa",
	whatlanggo.Heb: "עברית",
	whatlanggo.Hin: "हिन्दी",
	whatlanggo.Hrv: "Hrvatski",
	whatlanggo.Hun: "Magyar",
	whatlanggo.Ibo: "Igbo",
	whatlanggo.Ilo: "Ilokano",
	whatlanggo.Ind: "Bahasa Indonesia",
	whatlanggo.Ita: "Italiano",
	whatlanggo.Jav: "Basa Jawa",
	whatlanggo.Jpn: "日本語",
	whatlanggo.Kan: "ಕನ್ನಡ",
	whatlanggo.Kat: "ქართული",
	whatlanggo.Khm: "ខ្មែរ",
	whatlanggo.Kin: "Ikinyarwanda",
	whatlanggo.Kor: "한국어",
	whatlanggo.Kur: "Kurdî",
	whatlanggo.Lav: "Latviešu",
	whatlanggo.Lit: "Lietuvių",
	whatlanggo.Mai: "मैथिली",
	whatlanggo.Mal: "മലയാളം",
	whatlanggo.Mar: "मराठी",
	whatlanggo.Mkd: "Македонски",
	whatlanggo.Mlg: "Malagasy",
	whatlanggo.Mya: "မြန်မာ",
	whatlanggo.Nep: "नेपाली",
	whatlanggo.Nld: "Nederlands",
	whatlanggo.Nno: "Norsk nynorsk",
	whatlanggo.Nob: "Norsk bokmål",
	whatlanggo.Nya: "Chichewa",
	whatlanggo.Ori: "ଓଡ଼ିଆ",
	whatlanggo.Orm: "Oromoo",
	whatlanggo.Pan: "ਪੰਜਾਬੀ",
	whatlanggo.Pes: "فارسی",
	whatlanggo.Pol: "Polski",
	whatlanggo.Por: "Português",
	whatlanggo.Ron: "Română",
	whatlanggo.Run: "Ikirundi",
	whatlanggo.Rus: "Русский",
	whatlanggo.Sin: "සිංහල",
	whatlanggo.Skr: "سرائیکی",
	whatlanggo.Slv: "Slovenščina",
	whatlanggo.Sna: "chiShona",
	whatlanggo.Som: "Soomaali",
	whatlanggo.Spa: "Español",
	whatlanggo.Srp: "Српски",
	whatlanggo.Swe: "Svenska",
	whatlanggo.Tam: "தமிழ்",
	whatlanggo.Tel: "తెలుగు",
	whatlanggo.Tgl: "Tagalog",
	whatlanggo.Tha: "ไทย",
	whatlanggo.Tir: "ትግርኛ",
	whatlanggo.Tuk: "Türkmençe",
	whatlanggo.Tur: "Türkçe",
	whatlanggo.Uig: "ئۇيغۇرچە",
	whatlanggo.Ukr: "Українська",
	whatlanggo.Urd: "اردو",
	whatlanggo.Uzb: "Oʻzbekcha",
	whatlanggo.Vie: "Tiếng Việt",
	whatlanggo.Ydd: "ייִדיש",
	whatlanggo.Yor: "Yorùbá",
	whatlanggo.Zul: "isiZulu",
}

// fitRenderedText returns the longest rune prefix of value (plus suffix) that
// satisfies fits. fits must render the final document, so the result respects
// both the rune and HTML byte limits.
func fitRenderedText(value, suffix string, fits func(string) bool) string {
	runes := []rune(value)
	low, high := 0, len(runes)
	for low < high {
		mid := (low + high + 1) / 2
		if fits(string(runes[:mid]) + suffix) {
			low = mid
		} else {
			high = mid - 1
		}
	}
	return string(runes[:low]) + suffix
}

// BuildTextTranslationPlain is the text-only fallback when Telegram rejects
// the rich document. It keeps the same visible-first order, mirrors the rich
// style split (short: 译文/原文 labels; long: 原文（source language）), and
// stays within the plain message rune cap.
func BuildTextTranslationPlain(source, translation string) string {
	source = strings.TrimSpace(textutil.SpaceCJK(source))
	translation = strings.TrimSpace(textutil.SpaceCJK(translation))
	if translation == "" {
		translation = source
	}
	body := translation
	if translation != source {
		if estimatedDisplayLines(source) <= textTranslationExpandMaxLines {
			body = "译文：" + translation + "\n\n" + TextTranslationFoldSummary + "：" + source
		} else {
			marker := TextTranslationFoldSummary
			if label := sourceLanguageLabel(source); label != "" {
				marker += "（" + label + "）"
			}
			body += "\n\n" + marker + "：" + source
		}
	}
	runes := []rune(body)
	limit := textTranslationPlainMaxRunes
	suffix := []rune(textTranslationTruncatedPlain)
	if len(runes)+len(suffix) <= limit {
		return body
	}
	keep := limit - len(suffix)
	if keep < 0 {
		keep = 0
	}
	return string(runes[:keep]) + textTranslationTruncatedPlain
}

// Each original item consumes one slot, regardless of its dimensions.
// Adjacent photos share a slideshow; adjacent playable GIFs share one too, while
// ordinary videos stay independent blocks in source order.
func writeMedia(out *strings.Builder, tweet *model.Tweet, options Options, budget int) int {
	selected := make([]*model.Media, 0, min(len(tweet.Media), max(budget, 0)))
	count, photoCount, hidden := 0, 0, 0
	limit := min(budget, len(tweet.Media))
	markOmitted := func() {
		if options.mediaOmitted != nil {
			*options.mediaOmitted = true
		}
	}
	for index := range tweet.Media {
		item := &tweet.Media[index]
		photo := mediaKind(*item) == "photo"
		allowed := options.AllowMedia == nil || options.AllowMedia(tweet.ID, index)
		if !allowed {
			markOmitted()
			continue
		}
		if count == limit {
			hidden++
			markOmitted()
			continue
		}
		if !mediaAvailable(*item, options) {
			markOmitted()
			continue
		}
		if photo {
			photoCount++
		}
		selected = append(selected, item)
		count++
	}
	spoiler := ""
	if count > 0 && tweet.PossiblySensitive {
		out.WriteString(`<p><b>敏感内容</b></p>`)
		spoiler = ` tg-spoiler`
	}
	used := 0
	for i := 0; i < count; {
		item := selected[i]
		switch mediaKind(*item) {
		case "photo":
			end := i + 1
			for !options.Safe && end < count && mediaKind(*selected[end]) == "photo" {
				end++
			}
			if end == i+1 {
				writePhotoFigure(out, *item, options, spoiler)
			} else {
				// Keep the whole adjacent photo run in one slideshow. Only the
				// message-wide budget limits how many originals fit.
				out.WriteString(`<tg-slideshow>`)
				for _, photo := range selected[i:end] {
					writePhotoTag(out, *photo, options, spoiler)
				}
				out.WriteString(`</tg-slideshow>`)
			}
			used += end - i
			i = end
		case "gif":
			end := i + 1
			for !options.Safe && end < count && mediaKind(*selected[end]) == "gif" {
				end++
			}
			if end-i > 1 {
				used += writeGIFSlideshow(out, selected[i:end], options, spoiler)
				i = end
				continue
			}
			used += writeVideo(out, *item, options, spoiler)
			i++
		default:
			used += writeVideo(out, *item, options, spoiler)
			i++
		}
	}
	if options.Safe && photoCount == count && count > 1 && count < 5 {
		out.WriteString(`<p><i>共 ` + strconv.Itoa(count) + ` 张</i></p>`)
	}
	writeHiddenMedia(out, hidden)
	return used
}

// mediaAvailable mirrors writeVideo/writeGIFSlideshow: a source-less media item
// cannot enter the fold. Missing items still switch the card to its no-fold URL
// through mediaOmitted, so the omission hint points at the source post.
func mediaAvailable(item model.Media, options Options) bool {
	if mediaKind(item) == "photo" {
		return photoSource(item) != ""
	}
	if options.VideoAsCover {
		return item.Thumb != ""
	}
	return videoSource(item, options.VideoMaxHeight) != ""
}

// videoProxyURL mirrors writeVideo's source selection and proxy policy for one
// playable video/GIF element.
func videoProxyURL(item model.Media, options Options) string {
	source := videoSource(item, options.VideoMaxHeight)
	if source == "" {
		return ""
	}
	if options.DirectVideo {
		return source
	}
	return mediaURL(options.VideoBase, "/api/video", source, "mp4")
}

// writeGIFSlideshow groups adjacent GIFs into one swipeable block, keeping the
// label once and every item in source order. Safe mode never calls this.
func writeGIFSlideshow(out *strings.Builder, items []*model.Media, options Options, spoiler string) int {
	links := make([]string, 0, len(items))
	if options.VideoAsCover {
		for _, item := range items {
			if item.Thumb == "" {
				continue
			}
			links = append(links, mediaURL(options.VideoBase, "/api/img", item.Thumb, imageExt(item.Thumb)))
		}
	} else {
		for _, item := range items {
			if link := videoProxyURL(*item, options); link != "" {
				links = append(links, link)
			}
		}
	}
	if len(links) == 0 {
		return 0
	}
	out.WriteString(`<p><i>GIF</i></p>`)
	if len(links) == 1 {
		if options.VideoAsCover {
			out.WriteString(`<figure><img src="` + html.EscapeString(links[0]) + `"` + spoiler + `/>`)
			out.WriteString(`</figure>`)
		} else {
			out.WriteString(`<figure><video src="` + html.EscapeString(links[0]) + `"` + spoiler + `></video></figure>`)
		}
		return 1
	}
	out.WriteString(`<tg-slideshow>`)
	for _, link := range links {
		if options.VideoAsCover {
			out.WriteString(`<img src="` + html.EscapeString(link) + `"` + spoiler + `/>`)
		} else {
			out.WriteString(`<video src="` + html.EscapeString(link) + `"` + spoiler + `></video>`)
		}
	}
	out.WriteString(`</tg-slideshow>`)
	return len(links)
}

// writeVideo prints the label line and the playable video; the element has no
// caption slot, so the label carries the kind and length.
func writeVideo(out *strings.Builder, item model.Media, options Options, spoiler string) int {
	label := "视频"
	if mediaKind(item) == "gif" {
		label = "GIF"
	} else if duration := formatMediaDuration(item.Duration); duration != "" {
		label += " · " + duration
	}
	if options.VideoAsCover {
		writeVideoCover(out, item, options.VideoBase, label)
		if item.Thumb != "" {
			return 1
		}
		return 0
	}
	videoURL := videoProxyURL(item, options)
	if videoURL == "" {
		return 0
	}
	out.WriteString(`<p><i>` + html.EscapeString(label) + `</i></p><figure><video src="` + html.EscapeString(videoURL) + `"` + spoiler + `></video></figure>`)
	return 1
}

// videoSource picks the best rendition for Telegram. The default is 720p;
// if that height is unavailable, use the closest lower rendition, then the
// lowest available one. DirectVideo keeps the selected X CDN URL instead of
// proxying every byte through the free-tier container.
func videoSource(item model.Media, maxHeight int) string {
	if maxHeight <= 0 {
		maxHeight = 720
	}
	if len(item.Qualities) > 0 {
		best, bestHeight := "", int64(0)
		lowest, lowestHeight := "", int64(0)
		for _, quality := range item.Qualities {
			if quality.URL == "" {
				continue
			}
			height := quality.Height
			if height == 0 {
				height = quality.Width * 9 / 16
			}
			if lowest == "" || height < lowestHeight {
				lowest, lowestHeight = quality.URL, height
			}
			if height > int64(maxHeight) {
				continue
			}
			if height > bestHeight {
				best, bestHeight = quality.URL, height
			}
		}
		if best != "" {
			return best
		}
		if lowest != "" {
			return lowest
		}
	}
	if item.VideoURL != "" {
		return item.VideoURL
	}
	return item.URL
}

func writeVideoCover(out *strings.Builder, item model.Media, base, label string) {
	out.WriteString(`<p><i>` + label + `</i></p>`)
	if item.Thumb != "" {
		out.WriteString(`<figure><img src="` + html.EscapeString(mediaURL(base, "/api/img", item.Thumb, imageExt(item.Thumb))) + `"/></figure>`)
	}
}

func writePhotoTag(out *strings.Builder, item model.Media, options Options, spoiler string) {
	source := photoSource(item)
	link := mediaURL(options.VideoBase, "/api/img", source, imageExt(source))
	out.WriteString(`<img src="` + html.EscapeString(link) + `"` + spoiler + `/>`)
}

// writePhotoFigure prints one photo with its alt caption. The figure wrapper is
// the rich form; the safe tier keeps only the allowed `img` element and turns
// the caption into an italic line.
func writePhotoFigure(out *strings.Builder, item model.Media, options Options, spoiler string) {
	if !options.Safe {
		out.WriteString(`<figure>`)
	}
	writePhotoTag(out, item, options, spoiler)
	if alt := mediaAlt(item.Alt); alt != "" {
		if options.Safe {
			out.WriteString(`<p><i>` + html.EscapeString(alt) + `</i></p>`)
		} else {
			out.WriteString(`<figcaption>` + html.EscapeString(alt) + `</figcaption>`)
		}
	}
	if !options.Safe {
		out.WriteString(`</figure>`)
	}
}

func photoSource(item model.Media) string {
	if item.URL != "" {
		return item.URL
	}
	return item.Thumb
}

func mediaKind(item model.Media) string {
	switch item.Type {
	case "video":
		return "video"
	case "gif":
		return "gif"
	default:
		return "photo"
	}
}

// mediaAlt keeps an alt line short and on one line; Telegram ignores an empty
// figcaption.
func mediaAlt(value string) string {
	alt := []rune(strings.Join(strings.Fields(value), " "))
	if len(alt) > mediaCaptionRunes {
		alt = alt[:mediaCaptionRunes]
	}
	return string(alt)
}

// writeHiddenMedia counts the items a tier or the per-post cap left out, so the
// reader knows the post carries more than the message shows.
func writeHiddenMedia(out *strings.Builder, hidden int) {
	if hidden <= 0 {
		return
	}
	out.WriteString(`<p><i>另有 ` + strconv.Itoa(hidden) + ` 张媒体见网页</i></p>`)
}

// formatMediaDuration renders seconds as m:ss; a zero duration stays empty so
// the label does not claim "0:00".
func formatMediaDuration(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	total := int(seconds + 0.5)
	part := strconv.Itoa(total % 60)
	if len(part) < 2 {
		part = "0" + part
	}
	return strconv.Itoa(total/60) + ":" + part
}

// mediaURL keeps a file extension in the path: Telegram's media fetcher is
// unreliable for extension-less URLs, which silently dropped images.
func mediaURL(base, endpoint, source, ext string) string {
	if base == "" {
		return source
	}
	path := endpoint + "/" + ext
	return strings.TrimRight(base, "/") + path + "?u=" + url.QueryEscape(source)
}

func imageExt(source string) string {
	lower := strings.ToLower(source)
	if index := strings.Index(lower, "?"); index >= 0 {
		lower = lower[:index]
	}
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "media.png"
	case strings.HasSuffix(lower, ".webp"):
		return "media.webp"
	case strings.HasSuffix(lower, ".gif"):
		return "media.gif"
	default:
		return "media.jpg"
	}
}

// articleTeaserRunes caps how much of a long-form article goes into the
// message. X articles can run to tens of thousands of characters; inlining them
// makes Telegram collapse the whole message behind "显示更多" and buries the
// post itself. The export card already shows a longer visual preview, so the
// message only needs the title, a short lead-in, and the link.
const articleTeaserRunes = 240

// foldLabel names the folded section after what it actually holds, so the
// summary is not misleading on a plain post with no thread.
const foldLabel = "点我看全文"

// summaryText appends what the fold holds, skipping any count that is zero:
// the reader can decide whether to open it from the line itself.
func summaryText(parents, quotes int) string {
	summary := foldLabel
	if parents > 0 {
		summary += " · " + strconv.Itoa(parents) + " 条上文"
	}
	if quotes > 0 {
		summary += " · " + strconv.Itoa(quotes) + " 层引用"
	}
	return summary
}

// writeArticle quotes a long-form article instead of inlining it: the fold
// carries the label, the clickable title, a 240-rune lead-in and the full-text
// link, while the post body above stays readable on its own.
func writeArticle(out *strings.Builder, article *model.Article, options Options, gap bool) {
	if article == nil || strings.TrimSpace(article.Title) == "" {
		return
	}
	link := articleURL(article)
	if gap {
		out.WriteString(`<p>&nbsp;</p>`)
	}
	if !options.Safe {
		out.WriteString(`<blockquote>`)
	}
	out.WriteString(`<p><b>长文章</b></p><p>&nbsp;</p>`)
	title := html.EscapeString(textutil.SpaceCJK(strings.TrimSpace(article.Title)))
	switch {
	case options.Safe && link != "":
		out.WriteString(`<p><b><a href="` + html.EscapeString(link) + `">` + title + `</a></b></p>`)
	case options.Safe:
		out.WriteString(`<p><b>` + title + `</b></p>`)
	case link != "":
		out.WriteString(`<h3><a href="` + html.EscapeString(link) + `">` + title + `</a></h3>`)
	default:
		out.WriteString(`<h3>` + title + `</h3>`)
	}
	out.WriteString(`<p>&nbsp;</p>`)
	remaining := articleTeaserRunes
	inList := false
	truncated := false
	summary := false
	for _, block := range article.Body {
		text := strings.TrimSpace(textutil.SpaceCJK(block.Text))
		if text == "" {
			continue
		}
		if remaining <= 0 {
			truncated = true
			break
		}
		if runes := []rune(text); len(runes) > remaining {
			text = string(runes[:remaining]) + "…"
			truncated = true
		}
		remaining -= len([]rune(text))
		summary = true
		writeArticleBlock(out, block.Type, text, &inList, options.Safe)
	}
	if inList {
		out.WriteString(`</ul>`)
	}
	if summary {
		out.WriteString(`<p>&nbsp;</p>`)
	}
	if truncated {
		out.WriteString(`<p><i>文章共 ` + strconv.Itoa(articleBodyRunes(article.Body)) + ` 字，此处显示开头</i></p>`)
	}
	if link != "" {
		domain := "x.com"
		if parsed, err := url.Parse(link); err == nil && parsed.Host != "" {
			domain = parsed.Host
		}
		out.WriteString(`<p>全文：<a href="` + html.EscapeString(link) + `">` + html.EscapeString(domain) + `</a></p>`)
	}
	if !options.Safe {
		out.WriteString(`</blockquote>`)
	}
}

// writeArticleBlock appends one body block. Consecutive list items share one
// <ul>, which the caller closes when the list ends. The safe tier replaces the
// heading and quote tags with bold/plain paragraphs.
func writeArticleBlock(out *strings.Builder, blockType, text string, inList *bool, safe bool) {
	if blockType == "list" {
		if !*inList {
			out.WriteString(`<ul>`)
			*inList = true
		}
		out.WriteString(`<li>` + html.EscapeString(text) + `</li>`)
		return
	}
	if *inList {
		out.WriteString(`</ul>`)
		*inList = false
	}
	switch blockType {
	case "heading":
		if safe {
			out.WriteString(`<p><b>` + html.EscapeString(text) + `</b></p>`)
		} else {
			out.WriteString(`<h4>` + html.EscapeString(text) + `</h4>`)
		}
	case "quote":
		if safe {
			out.WriteString(`<p>` + html.EscapeString(text) + `</p>`)
		} else {
			out.WriteString(`<blockquote><p>` + html.EscapeString(text) + `</p></blockquote>`)
		}
	default:
		out.WriteString(`<p>` + html.EscapeString(text) + `</p>`)
	}
}

const (
	// articleInlineRunes is the whole rich message budget: Telegram clients hide
	// everything after roughly 7,350 visible runes behind "显示更多", so the
	// inline article stays well below it, including title, footer, fold tags,
	// body markup, truncation notice and comment.
	articleInlineRunes = 3000
	// articleTeaserRunes is the block-rendered opening shown in the fold.
	articleFoldTeaserRunes = 400
	// articleBlockSeparator gives adjacent blocks the paragraph gap Telegram
	// rich messages do not add by themselves.
	articleBlockSeparator = `<p>&nbsp;</p>`
	// articleOnlyMinBody is the smallest body worth keeping. When a comment
	// would push it below this, the comment is shortened instead.
	articleOnlyMinBody = 400
	// articleCommentRunes mirrors the handler's comment cap, so the renderer
	// never relies on the caller to keep the message inside Telegram's limit.
	articleCommentRunes = 3000
	// articleUnlimited lets the cost check render the full body.
	articleUnlimited = 1 << 30

	articleOnlySummary      = "展开阅读文章全文"
	articleOnlyTruncated    = "文章过长，已截断"
	articleCommentTruncated = "评论过长，已截断"

	articleTruncationHTML = articleBlockSeparator + `<p><i>` + articleOnlyTruncated + `</i> <a href="#via">查看原文 ↑</a></p>`
)

// articleRenderPlan holds the fixed parts of an inline article and the body
// budget left by the whole-message cap. ArticleNeedsTelegraph and
// BuildArticleOnly share it so "needs a teaser" matches "would truncate".
type articleRenderPlan struct {
	titleHTML    string
	footerHTML   string
	detailsOpen  string
	detailsClose string
	commentHTML  string
	bodyBudget   int
}

func articlePlan(tweet *model.Tweet, comment, traceID string) articleRenderPlan {
	plan := articleRenderPlan{
		titleHTML:    articleTitleHTML(tweet.Article),
		footerHTML:   articleFooterHTML(tweet, traceID),
		detailsOpen:  `<details><summary>` + articleOnlySummary + `</summary>`,
		detailsClose: `</details>`,
	}
	commentRunes := []rune(strings.TrimSpace(comment))
	commentCut := len(commentRunes) > articleCommentRunes
	if commentCut {
		commentRunes = commentRunes[:articleCommentRunes]
	}
	plan.commentHTML = articleCommentHTML(string(commentRunes), commentCut)
	fixed := func() int {
		return len([]rune(plan.titleHTML)) + len([]rune(plan.footerHTML)) +
			len([]rune(plan.detailsOpen)) + len([]rune(plan.detailsClose)) +
			len([]rune(plan.commentHTML)) + len([]rune(articleTruncationHTML))
	}
	plan.bodyBudget = articleInlineRunes - fixed()
	if plan.bodyBudget < articleOnlyMinBody && len(commentRunes) > 0 {
		// Cut the comment enough to restore the smallest useful body. The notice
		// costs a line of its own, so it is part of the deficit.
		shortfall := articleOnlyMinBody - plan.bodyBudget + len([]rune(articleCommentTruncated)) + 24
		keep := len(commentRunes) - shortfall
		if keep < 0 {
			keep = 0
		}
		commentRunes = commentRunes[:keep]
		plan.commentHTML = articleCommentHTML(string(commentRunes), true)
		plan.bodyBudget = articleInlineRunes - fixed()
	}
	return plan
}

// BuildArticleOnly renders a long-form article as the message itself: the title
// above the fold, the full body inside one fold, and the source post below. No
// export card and no media: the article is the subject, the post only carries
// it, so the card would compete with the text it summarises.
//
// The entire message shares one 7,000-rune budget. When the full body does not
// fit, it is cut and the truncation notice (already charged by articlePlan) is
// appended, so the result never crosses the cap.
func BuildArticleOnly(tweet *model.Tweet, options Options) string {
	if tweet == nil || tweet.Article == nil {
		return ""
	}
	plan := articlePlan(tweet, options.Comment, options.TraceID)
	var out strings.Builder
	out.WriteString(plan.titleHTML)
	out.WriteString(plan.footerHTML)
	out.WriteString(plan.detailsOpen)
	if writeArticleFull(&out, tweet.Article, plan.bodyBudget) {
		out.WriteString(articleTruncationHTML)
	}
	out.WriteString(plan.detailsClose)
	out.WriteString(plan.commentHTML)
	return out.String()
}

// ArticleNeedsTelegraph reports whether the full article cannot fit the inline
// budget. It runs the same writer BuildArticleOnly uses with the same plan, so
// the answer is true exactly when BuildArticleOnly would truncate.
func ArticleNeedsTelegraph(tweet *model.Tweet, comment, traceID string) bool {
	if tweet == nil || tweet.Article == nil {
		return false
	}
	plan := articlePlan(tweet, comment, traceID)
	var body strings.Builder
	return writeArticleFull(&body, tweet.Article, plan.bodyBudget)
}

// BuildArticleTelegraph renders a long article as a folded teaser: title,
// source line, the opening blocks and the full-text link. It no longer
// publishes to Telegraph; the caller passes the x.com article URL.
func BuildArticleTelegraph(tweet *model.Tweet, articleURL string, options Options) string {
	if tweet == nil || tweet.Article == nil {
		return ""
	}
	var out strings.Builder
	out.WriteString(articleTitleHTML(tweet.Article))
	out.WriteString(articleFooterHTML(tweet, options.TraceID))
	out.WriteString(`<details><summary>` + articleOnlySummary + `</summary>`)
	var teaser strings.Builder
	writeArticleTeaser(&teaser, tweet.Article, articleFoldTeaserRunes)
	if teaser.Len() > 0 {
		out.WriteString(teaser.String())
		out.WriteString(articleBlockSeparator)
	}
	if link := strings.TrimSpace(articleURL); link != "" {
		linkText := link
		if parsed, err := url.Parse(link); err == nil && strings.EqualFold(parsed.Hostname(), "telegra.ph") {
			linkText = parsed.Hostname()
		}
		out.WriteString(`<p>全文：<a href="` + html.EscapeString(link) + `">` +
			html.EscapeString(linkText) + `</a></p>`)
	}
	out.WriteString(`</details>`)
	commentRunes := []rune(strings.TrimSpace(options.Comment))
	commentCut := len(commentRunes) > articleCommentRunes
	if commentCut {
		commentRunes = commentRunes[:articleCommentRunes]
	}
	out.WriteString(articleCommentHTML(string(commentRunes), commentCut))
	return out.String()
}

// writeArticleTeaser renders the opening blocks of an article, in order, until
// the rune budget would be exceeded. It stops at a block boundary: a block is
// either rendered whole (with its list closing tag) or not at all.
func writeArticleTeaser(out *strings.Builder, article *model.Article, budget int) {
	if article == nil || budget <= 0 {
		return
	}
	inList := false
	wrote := false
	for _, block := range article.Body {
		text := strings.TrimSpace(textutil.SpaceCJK(block.Text))
		if text == "" {
			continue
		}
		separator := ""
		closeList := false
		if wrote && !(inList && block.Type == "list") {
			if inList {
				separator += `</ul>`
				closeList = true
			}
			separator += articleBlockSeparator
		}
		var chunk strings.Builder
		chunkList := inList && !closeList
		writeArticleBlock(&chunk, block.Type, text, &chunkList, false)
		value := separator + chunk.String()
		reserve := 0
		if chunkList {
			reserve = len(`</ul>`)
		}
		if runes := len([]rune(value)); runes+reserve > budget {
			break
		}
		out.WriteString(value)
		budget -= len([]rune(value))
		inList = chunkList
		wrote = true
	}
	if inList {
		out.WriteString(`</ul>`)
	}
}

// articleTitleHTML is the heading above the fold, or "" for an untitled article.
func articleTitleHTML(article *model.Article) string {
	title := strings.TrimSpace(textutil.SpaceCJK(article.Title))
	if title == "" {
		return ""
	}
	return `<h2>` + html.EscapeString(title) + `</h2>`
}

// articleFooterHTML names the carrying post and the trace id. The name anchor
// precedes the footer so a truncated article can jump back to it.
func articleFooterHTML(tweet *model.Tweet, traceID string) string {
	source := ""
	if tweet.Article != nil {
		source = httpLink(tweet.Article.URL)
	}
	if source == "" {
		source = postURL(tweet)
	}
	if source == "" {
		return ""
	}
	escaped := html.EscapeString(source)
	var out strings.Builder
	out.WriteString(`<a name="via"></a><footer id="via">via: <a href="` + escaped + `">` + escaped + `</a>`)
	if trace := strings.TrimSpace(traceID); trace != "" {
		out.WriteString(`<br/>#` + html.EscapeString(trace))
	}
	out.WriteString(`</footer>`)
	return out.String()
}

// articleCommentHTML is the user's comment under the fold, or "" when absent.
func articleCommentHTML(comment string, truncated bool) string {
	if comment == "" && !truncated {
		return ""
	}
	var out strings.Builder
	out.WriteString(`<blockquote>`)
	out.WriteString(formattedLines(comment))
	if truncated {
		out.WriteString(`<p><i>` + articleCommentTruncated + `</i></p>`)
	}
	out.WriteString(`</blockquote>`)
	return out.String()
}

// writeArticleFull renders every block until the rune budget runs out, and
// reports whether anything was left over. Adjacent blocks carry an explicit
// blank paragraph because Telegram rich messages do not add a gap between them.
func writeArticleFull(out *strings.Builder, article *model.Article, budget int) bool {
	inList := false
	truncated := false
	wrote := false
	for _, block := range article.Body {
		text := strings.TrimSpace(textutil.SpaceCJK(block.Text))
		if text == "" {
			continue
		}
		if budget <= 0 {
			truncated = true
			break
		}
		separator := ""
		closeList := false
		if wrote && !(inList && block.Type == "list") {
			if inList {
				separator += `</ul>`
				closeList = true
			}
			separator += articleBlockSeparator
		}
		var chunk strings.Builder
		chunkList := inList && !closeList
		writeArticleBlock(&chunk, block.Type, text, &chunkList, false)
		value := separator + chunk.String()
		reserve := 0
		if chunkList {
			reserve = len(`</ul>`)
		}
		if runes := len([]rune(value)); runes+reserve > budget {
			truncated = true
			// A single block larger than the whole budget must still leave some
			// text: cut it into the space that is left instead of dropping it.
			markup := runes - len([]rune(text))
			if keep := budget - reserve - markup - 1; keep > 0 {
				cut := string([]rune(text)[:keep]) + "…"
				var partial strings.Builder
				partialList := inList && !closeList
				writeArticleBlock(&partial, block.Type, cut, &partialList, false)
				if part := separator + partial.String(); len([]rune(part))+reserve <= budget {
					out.WriteString(part)
					inList = partialList
				}
			}
			break
		} else {
			budget -= runes
		}
		out.WriteString(value)
		inList = chunkList
		wrote = true
	}
	if inList {
		out.WriteString(`</ul>`)
	}
	return truncated
}

// articleBodyRunes counts the characters a truncated article actually holds,
// so the notice can say how much was left out.
func articleBodyRunes(body []model.ArticleBlock) int {
	total := 0
	for _, block := range body {
		total += len([]rune(strings.TrimSpace(block.Text)))
	}
	return total
}

const (
	// maxRichRunes and maxRichBytes are Telegram's ceilings for one rich
	// message; both are checked, the byte cap being the stricter one.
	maxRichRunes = 32768
	maxRichBytes = 32 * 1024
	// maxRichBlocks caps the element count of one message.
	maxRichBlocks = 500
	// maxRichMedia caps images and videos in one message.
	maxRichMedia = 50
	// maxRichDepth caps element nesting; the fold holds at most four levels.
	maxRichDepth = 16
)

// richFits reports whether a document stays inside every Telegram budget the
// renderer can control. The caller degrades content, never truncates markup.
func richFits(document string) bool {
	if len([]rune(document)) > maxRichRunes || len(document) > maxRichBytes {
		return false
	}
	blocks, media, depth := htmlStats(document)
	return blocks <= maxRichBlocks && media <= maxRichMedia && depth <= maxRichDepth
}

// htmlStats counts elements, media elements and the deepest open-tag level.
func htmlStats(document string) (blocks, media, depth int) {
	level := 0
	for index := 0; index < len(document); {
		lt := strings.IndexByte(document[index:], '<')
		if lt < 0 {
			break
		}
		start := index + lt
		gt := strings.IndexByte(document[start:], '>')
		if gt < 0 {
			break
		}
		tag := document[start+1 : start+gt]
		index = start + gt + 1
		if tag == "" || tag[0] == '!' || tag[0] == '?' {
			continue
		}
		closing := tag[0] == '/'
		name := tag
		if closing {
			name = name[1:]
		}
		selfClosing := strings.HasSuffix(name, "/")
		name = strings.TrimSuffix(name, "/")
		if space := strings.IndexAny(name, " \t\r\n"); space >= 0 {
			name = name[:space]
		}
		switch {
		case name == "":
			continue
		case closing:
			if level > 0 {
				level--
			}
		default:
			blocks++
			if name == "img" || name == "video" {
				media++
			}
			if !selfClosing && name != "br" && name != "hr" {
				level++
				if level > depth {
					depth = level
				}
			}
		}
	}
	return blocks, media, depth
}

// stripTranslations copies the thread without translations, so the second
// degrade tier can drop them without touching the caller's tweet. Nodes past
// the render cap are not copied; nothing reads them.
func stripTranslations(tweet *model.Tweet) *model.Tweet {
	return stripTranslationsAt(tweet, 0)
}

func stripTranslationsAt(tweet *model.Tweet, depth int) *model.Tweet {
	if tweet == nil {
		return nil
	}
	copied := *tweet
	copied.Translation = ""
	copied.TranslationPending = false
	if depth < 8 {
		copied.Parent = stripTranslationsAt(tweet.Parent, depth+1)
		copied.Quote = stripTranslationsAt(tweet.Quote, depth+1)
	}
	return &copied
}

// truncateMessage is the last resort: cut whole top-level elements out of the
// fold until the document fits, keeping the footer (and its trace id) intact.
func truncateMessage(document string) string {
	const notice = `<p><i>内容过长，已截断</i></p>`
	open := strings.Index(document, "</summary>")
	closeAt := strings.LastIndex(document, "</details>")
	if open < 0 || closeAt < open {
		return document
	}
	head := document[:open+len("</summary>")]
	body := document[open+len("</summary>") : closeAt]
	tail := document[closeAt:]
	units := topLevelUnits(body)
	for keep := len(units); keep >= 0; keep-- {
		candidate := head + strings.Join(units[:keep], "") + notice + tail
		if richFits(candidate) {
			return candidate
		}
	}
	return head + notice + tail
}

// topLevelUnits splits a body into balanced top-level elements. The renderer
// only emits well-formed markup, so each unit can be dropped without leaving a
// dangling tag.
func topLevelUnits(body string) []string {
	var units []string
	depth, start := 0, 0
	for index := 0; index < len(body); {
		lt := strings.IndexByte(body[index:], '<')
		if lt < 0 {
			break
		}
		tagStart := index + lt
		gt := strings.IndexByte(body[tagStart:], '>')
		if gt < 0 {
			break
		}
		tag := body[tagStart+1 : tagStart+gt]
		index = tagStart + gt + 1
		if tag == "" || tag[0] == '!' || tag[0] == '?' {
			continue
		}
		closing := tag[0] == '/'
		name := strings.TrimSuffix(tag, "/")
		if closing {
			name = name[1:]
		}
		name = strings.TrimSuffix(name, "/")
		if space := strings.IndexAny(name, " \t\r\n"); space >= 0 {
			name = name[:space]
		}
		if closing {
			depth--
			if depth == 0 {
				units = append(units, body[start:index])
				start = index
			}
			continue
		}
		if depth == 0 && (name == "br" || name == "hr" || strings.HasSuffix(tag, "/")) {
			units = append(units, body[start:index])
			start = index
			continue
		}
		if name != "br" && name != "hr" {
			depth++
		}
	}
	if start < len(body) {
		units = append(units, body[start:])
	}
	return units
}
