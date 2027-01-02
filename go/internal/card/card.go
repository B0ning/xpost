package card

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/fogleman/gg"
	"github.com/skip2/go-qrcode"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"xpost/internal/imageutil"
	"xpost/internal/logging"
	"xpost/internal/mediahttp"
	"xpost/internal/model"
	"xpost/internal/textutil"
	"xpost/internal/trace"
)

const (
	width   = 1080
	padding = 36
	// Sizes are fixed: the main avatar is the QR's inscribed circle so both share
	// one square. Only the centre axis is shared by the two avatar sizes, which
	// keeps the connector exactly vertical without resizing either avatar.
	railX              = padding + avatarMain/2
	avatarMain         = qrSize
	avatarSub          = 72
	qrSize             = 128
	mainAvX            = padding
	subAvX             = railX - avatarSub/2
	mainTextX          = mainAvX + avatarMain + 20
	maxMedia           = 4
	maxRowPhotos       = 3
	maxStandaloneMedia = 3
	maxImageHeight     = 1600
	maxMediaRatio      = 1.8
	maxMediaHeight     = 2600.0
	subTextX           = mainTextX
	subTextW           = width - padding - subTextX
	maxCardHeight      = 6000
	// The footer and the clipped-content notice own fixed bands at the bottom
	// of the card. Truncated cards stop drawing above both bands with a gap so
	// body text never sits behind the notice or runs through the footer.
	footerHeight     = 78
	clipNoticeHeight = 92
	clipContentGap   = 16
	// Telegram fetches rich-message images by URL and silently drops photos
	// over its limits. Keep every card PNG below a conservative byte ceiling;
	// zero-text standalone photo cards also get a tighter height cap. Cards
	// over either bound are scaled as a whole so the original aspect ratio and
	// horizontal photo row stay intact without cropping or padding.
	maxCardPNGBytes    = 1_500_000
	maxPhotoCardHeight = 1600
	mediaFailureTTL    = 5 * time.Minute
	maxImage           = 12 << 20
)

// Panel component (design §4.3): one surface, one border, one radius for link
// cards and the long-article block. Only the inner layout differs.
const (
	panelPad          = 20.0
	panelRadius       = 12.0
	panelGap          = 12.0
	panelLabelSize    = 20.0
	panelLabelWeight  = 600
	panelLabelHeight  = 30.0
	panelLabelGap     = 8.0
	panelTitleSize    = 30.0
	panelTitleWeight  = 600
	panelTitleLine    = 38.0
	panelTitleSubSize = 28.0
	panelTitleSubLine = 36.0
	panelDescSize     = 26.0
	panelDescWeight   = 500
	panelDescLine     = 34.0
	panelDomainSize   = 22.0
	panelDomainWeight = 600
	panelDomainHeight = 28.0
	panelDomainGap    = 6.0
	panelTitleGap     = 8.0
	panelDescGap      = 4.0
	panelSourceSize   = 22.0
	panelSourceWeight = 600
	panelSourceHeight = 30.0
	panelSourceGap    = 10.0
	panelCoverGap     = 16.0
	articlePanelMax   = 360.0
)

// Body type scale (design §2.2): the four active sizes are 34/50, 28/42,
// 26/34 and 22/30; the post body only uses the first two.
const (
	bodySizeMain = 34.0
	bodyLineMain = 50.0
	bodySizeSub  = 28.0
	bodyLineSub  = 42.0
	// Context labels ("回复 N" / "引用 N") sit on the name baseline at the body
	// right edge; the over-limit notice uses the 26/34 meta row.
	contextLabelSize   = 22.0
	contextLabelWeight = 600
	contextHintSize    = 26.0
	contextHintLine    = 34.0
	contextHintHeight  = contextHintLine + paragraphGap
)

var (
	bgColor   = color.RGBA{0, 0, 0, 255}
	textColor = color.RGBA{231, 233, 234, 255}
	muteColor = color.RGBA{138, 145, 153, 255}
	lineColor = color.RGBA{47, 51, 54, 255}
	// The footer divider is slightly lighter and thicker than the panel border so
	// the post data reads as a separate band without becoming a heavy rule.
	dividerColor = color.RGBA{74, 80, 88, 255}
	// railColor is the avatar connector: #5A626A stays ≥3:1 on the pure black
	// background, unlike the 1px border.
	railColor = color.RGBA{90, 98, 106, 255}
	goldColor = color.RGBA{227, 179, 65, 255}
	blueColor = color.RGBA{29, 155, 240, 255}
	// dangerColor is reserved for unavailable context nodes (tombstones).
	dangerColor = color.RGBA{244, 33, 46, 255}
	// Secondary text: excerpts, translation and quote bodies.
	articleTextColor = color.RGBA{196, 200, 204, 255}
	// The one raised surface shared by every preview panel; it only reads as a
	// panel because of the 1px border below.
	panelColor = color.RGBA{22, 24, 28, 255}
)

type Config struct {
	FontFile     string
	SemiboldFile string
	EmojiFile    string
	// FallbackFiles are tried in order for glyphs missing from the primary
	// font (Korean, Arabic, Thai, Devanagari, Kannada, emoji).
	FallbackFiles []string
	Client        *http.Client
	AllowedHosts  map[string]struct{}
	// FetchConcurrency caps simultaneous media downloads on the server.
	FetchConcurrency int
	// DecodeBudget bounds estimated RGBA memory held by concurrent decoders.
	DecodeBudget *imageutil.Budget
}

// RenderOptions changes card composition without altering the default renderer.
type RenderOptions struct {
	// Standalone is derived from the source post before applying view flags.
	Standalone bool
	// TelegramAlbum retains the folded-album policy on nodes that do not
	// qualify for a standalone photo row.
	TelegramAlbum bool
	// NoFold redirects omissions to the source when a Telegram fallback has
	// no media fold. Web/OG cards always use the source hint.
	NoFold bool
	// NoMedia omits post media and link/article visual thumbnails while
	// keeping avatars, QR and all text panels.
	NoMedia bool
}

const emojiWeight = 1000

type faceKey struct {
	size   float64
	weight int
}

type Renderer struct {
	cfg         Config
	mediaPolicy mediahttp.Policy

	mu     sync.Mutex
	parsed map[string]*opentype.Font
	faces  map[faceKey]font.Face

	readyOnce sync.Once
	readyErr  error

	fetchSlots chan struct{}

	failMu    sync.Mutex
	failUntil map[string]time.Time
}

func New(cfg Config) *Renderer {
	if cfg.FontFile == "" {
		cfg.FontFile = filepath.Join("..", "assets", "fonts", "PingFangSC-Medium.ttf")
	}
	if cfg.SemiboldFile == "" {
		cfg.SemiboldFile = filepath.Join("..", "assets", "fonts", "PingFangSC-Semibold.ttf")
	}
	if cfg.FetchConcurrency <= 0 {
		cfg.FetchConcurrency = 4
	}
	policy := mediahttp.New(cfg.AllowedHosts)
	cfg.Client = policy.Client(cfg.Client, 8*time.Second)
	return &Renderer{
		cfg: cfg, mediaPolicy: policy, parsed: map[string]*opentype.Font{}, faces: map[faceKey]font.Face{},
		fetchSlots: make(chan struct{}, cfg.FetchConcurrency),
		failUntil:  map[string]time.Time{},
	}
}

// SetDecodeBudget shares the process-wide image budget with the HTTP proxy.
// It is called during app composition before any renderer work starts.
func (r *Renderer) SetDecodeBudget(budget *imageutil.Budget) {
	r.cfg.DecodeBudget = budget
}

// Ready verifies both font weights once and is safe for concurrent callers.
func (r *Renderer) Ready() error {
	r.readyOnce.Do(func() {
		for _, path := range []string{r.cfg.FontFile, r.cfg.SemiboldFile} {
			if _, err := os.Stat(path); err != nil {
				r.readyErr = fmt.Errorf("font missing: %s", path)
				return
			}
		}
		if r.face(24, 500) == nil {
			r.readyErr = fmt.Errorf("font face unavailable: %s", r.cfg.FontFile)
			return
		}
		if r.face(24, 600) == nil {
			r.readyErr = fmt.Errorf("semibold face unavailable: %s", r.cfg.SemiboldFile)
		}
	})
	return r.readyErr
}

func (r *Renderer) Render(ctx context.Context, tweet *model.Tweet, qrURL string) ([]byte, error) {
	return r.RenderWithOptions(ctx, tweet, qrURL, RenderOptions{})
}

// RenderWithOptions renders a card with an explicit media policy. The default
// Render path is identical to RenderWithOptions(..., RenderOptions{}).
func (r *Renderer) RenderWithOptions(ctx context.Context, tweet *model.Tweet, qrURL string, options RenderOptions) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.Ready(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nodes := flatten(tweet)
	if len(nodes) == 0 {
		return nil, fmt.Errorf("empty tweet")
	}
	for _, node := range nodes {
		node.telegramAlbum = options.TelegramAlbum
		node.noFold = options.NoFold
		node.noMedia = options.NoMedia
	}
	nodes[len(nodes)-1].standalone = options.Standalone
	// Fetch selected images concurrently: serial downloads with a 5s dial timeout
	// made cold long cards take 30s+.
	prepared := time.Now()
	if err := r.prepareNodes(ctx, nodes); err != nil {
		return nil, err
	}
	defer func() {
		for _, node := range nodes {
			if node.releaseMedia != nil {
				node.releaseMedia()
				node.releaseMedia = nil
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	total := float64(padding)
	for i, node := range nodes {
		node.y = total
		total += node.height
		if i < len(nodes)-1 {
			total += 24
		}
	}
	height := int(total + 16 + footerHeight)
	clipped := false
	contentLimit := float64(height)
	if height > maxCardHeight {
		height = maxCardHeight
		clipped = true
		contentLimit = float64(height - footerHeight - clipNoticeHeight - clipContentGap)
	}
	logRenderDecision(ctx, nodes, clipped, time.Since(prepared))
	drawStarted := time.Now()
	fits := func(bottom float64) bool {
		return !clipped || bottom <= contentLimit
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dc := gg.NewContext(width, height)
	dc.SetColor(bgColor)
	dc.DrawRectangle(0, 0, width, float64(height))
	dc.Fill()

	var previousBottom float64
	hasPrevious := false
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bodyX := float64(padding)
		bodyW := float64(width - padding*2)
		if !node.main {
			bodyX = float64(subTextX)
			bodyW = float64(subTextW)
		}
		avSize := float64(avatarSub)
		avX := float64(subAvX)
		if node.main {
			avSize = avatarMain
			avX = float64(mainAvX)
		}
		// The avatar is the tallest part of a header (the main name/handle and
		// QR stay inside its square), so requiring the whole header to fit
		// keeps avatars, names and QR codes either complete or skipped.
		if !fits(node.y + node.hintHeight + avSize) {
			break
		}
		top := node.y
		if node.hint != "" {
			r.drawTextWeight(dc, node.hint, bodyX, top, contextHintSize, muteColor, 500)
			top += node.hintHeight
		}
		avY := top
		// Both avatars sit on railX, so this is a pure vertical segment.
		if hasPrevious {
			dc.SetColor(railColor)
			dc.SetLineWidth(3)
			dc.DrawLine(railX, previousBottom, railX, avY+8)
			dc.Stroke()
		}
		r.drawAvatar(dc, node.avatar, avX, avY, avSize)
		previousBottom, hasPrevious = avY+avSize, true

		nameX := float64(subTextX)
		r.drawHeader(dc, node, nameX, bodyW, top)
		if node.main {
			r.drawQR(dc, qrURL, width-padding-qrSize, node.y)
		}
		y := top + node.bodyY
		stopped := false
		if node.unavailable {
			if fits(y + contextHintLine) {
				r.drawTextWeight(dc, "原帖不可用（已删除/受限）", bodyX, y, contextHintSize, dangerColor, 500)
			} else {
				stopped = true
			}
		} else {
		blockLoop:
			for index, block := range node.textBlocks() {
				if index > 0 {
					if !fits(y + paragraphGap) {
						stopped = true
						break blockLoop
					}
					y += paragraphGap
				}
				if block.label != "" {
					labelEnd := y + translationLabelHeight + translationLabelGap
					if !fits(labelEnd) {
						stopped = true
						break blockLoop
					}
					// Never leave a label orphaned at the cut: the first line
					// under it must fit too.
					if len(block.lines) > 0 && !fits(labelEnd+block.lines[0].gap+node.lineHeight) {
						stopped = true
						break blockLoop
					}
					r.drawTextWeight(dc, block.label, bodyX, y, 22, block.labelColor, 600)
					y = labelEnd
				}
				for _, line := range block.lines {
					if !fits(y + line.gap + node.lineHeight) {
						stopped = true
						break blockLoop
					}
					y += line.gap
					r.drawTextWeight(dc, line.text, bodyX, y, node.fontSize, textColor, 500)
					y += node.lineHeight
				}
			}
		}
		if !stopped && node.photoRow && len(node.media) != 0 {
			mediaTop := y + panelGap
			if fits(mediaTop + node.media[0].height) {
				x, top := int(bodyX), int(mediaTop)
				for _, media := range node.media {
					right := x + int(media.width)
					rect := image.Rect(x, top, right, top+int(media.height))
					xdraw.CatmullRom.Scale(dc.Image().(*image.RGBA), rect, media.image, media.image.Bounds(), xdraw.Over, nil)
					x = right
				}
				y = mediaTop + node.media[0].height
			} else {
				stopped = true
			}
		}
		if !stopped {
			for _, media := range node.media {
				if node.photoRow || media.height <= 0 {
					continue
				}
				mediaTop := y + panelGap
				if !fits(mediaTop + media.height) {
					stopped = true
					break
				}
				y = mediaTop
				drawW := media.width
				if drawW <= 0 || drawW > bodyW {
					drawW = bodyW
				}
				if media.image != nil {
					if scaled := fitImage(media.image, drawW, media.height); scaled != nil {
						dc.DrawImage(scaled, int(bodyX), int(y))
					}
				} else {
					dc.SetColor(panelColor)
					dc.DrawRectangle(bodyX, y, drawW, media.height)
					dc.Fill()
				}
				y += media.height
			}
		}
		if !stopped && node.omitted > 0 {
			hintTop := y + panelGap
			if fits(hintTop + 34) {
				r.drawTextWeight(dc, node.mediaHint(), bodyX, hintTop, 26, muteColor, 500)
				y = hintTop + 34
			} else {
				stopped = true
			}
		}
		if !stopped && node.linkDomain != "" {
			cardTop := y + panelGap
			if fits(cardTop + node.linkHeight) {
				r.drawLinkCard(dc, node, bodyX, cardTop, bodyW)
				y = cardTop + node.linkHeight
			} else {
				stopped = true
			}
		}
		if !stopped && len(node.articleTitle) > 0 {
			panelTop := y + panelGap
			if fits(panelTop + node.articleHeight) {
				r.drawArticlePanel(dc, node, bodyX, panelTop, bodyW)
				y = panelTop + node.articleHeight
			} else {
				stopped = true
			}
		}
	}
	if clipped {
		// Clear from the content safety line down so no body pixels can remain
		// behind the notice band or the footer.
		dc.SetColor(bgColor)
		dc.DrawRectangle(0, contentLimit, width, float64(height)-contentLimit)
		dc.Fill()
		// Silently cropping used to hand back a card that just stopped mid-sentence.
		r.drawClipNotice(dc, height)
	}
	r.drawFooter(dc, tweet, height)
	heightLimit := maxCardHeight
	if standaloneZeroTextPhoto(nodes) {
		heightLimit = maxPhotoCardHeight
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	trace.Log(ctx, "card-render", "stage=draw outcome=ready duration_ms=%d", time.Since(drawStarted).Milliseconds())
	return encodeCardPNG(ctx, dc.Image(), heightLimit)
}

func logRenderDecision(ctx context.Context, nodes []*cardNode, clipped bool, elapsed time.Duration) {
	var chosen, omitted mediaCounts
	var missingAvatars, nameFallbacks, drawn int
	for _, node := range nodes {
		for _, item := range node.tweet.Media {
			chosen.add(item)
		}
		omitted.photos += node.omittedMedia.photos
		omitted.videos += node.omittedMedia.videos
		omitted.gifs += node.omittedMedia.gifs
		if node.avatar == nil && !node.unavailable {
			missingAvatars++
		}
		if !node.unavailable && node.tweet.Author.Name != "" && node.name != node.tweet.Author.Name {
			nameFallbacks++
		}
		drawn += len(node.media)
	}
	outcome, code, level := "ready", "", slog.LevelDebug
	if clipped || missingAvatars > 0 || nameFallbacks > 0 || chosen.photos+chosen.videos+chosen.gifs-omitted.photos-omitted.videos-omitted.gifs > drawn {
		outcome, code, level = "degraded", "CARD_RENDER_DECISION", slog.LevelInfo
	}
	trace.Log(ctx, "card-render", "stage=prepare outcome=%s drawn=%d omitted=%d avatars_fallback=%d names_fallback=%d clipped=%t duration_ms=%d",
		outcome, drawn, omitted.photos+omitted.videos+omitted.gifs, missingAvatars, nameFallbacks, clipped, elapsed.Milliseconds())
	logging.Emit(ctx, level, "card layout", logging.Event{Name: "card_render", Stage: "prepare", Outcome: outcome, ErrorCode: code, Duration: elapsed},
		slog.Int("photos", chosen.photos), slog.Int("videos", chosen.videos), slog.Int("gifs", chosen.gifs), slog.Int("drawn", drawn),
		slog.Int("omitted_photos", omitted.photos), slog.Int("omitted_videos", omitted.videos), slog.Int("omitted_gifs", omitted.gifs),
		slog.Int("avatar_fallbacks", missingAvatars), slog.Int("name_fallbacks", nameFallbacks), slog.Bool("clipped", clipped))
}

func standaloneZeroTextPhoto(nodes []*cardNode) bool {
	if len(nodes) != 1 {
		return false
	}
	node := nodes[0]
	return node.photoRow && len(node.media) > 0 &&
		len(node.lines) == 0 && len(node.translation) == 0
}

// encodeCardPNG enforces the card PNG byte and height budgets. If the first
// encode is over, the whole canvas is scaled proportionally so media rows keep
// their original layout, aspect ratio, and lack of padding or cropping.
func encodeCardPNG(ctx context.Context, img image.Image, maxHeight int) (output []byte, result error) {
	started := time.Now()
	scaled := false
	defer func() {
		outcome, code, level := "ready", "", slog.LevelDebug
		if result != nil {
			outcome, code, level = "failed", "CARD_PNG", slog.LevelWarn
		} else if scaled {
			outcome, level = "scaled", slog.LevelInfo
		}
		elapsed := time.Since(started)
		trace.Log(ctx, "card-render", "stage=encode outcome=%s duration_ms=%d bytes=%d", outcome, elapsed.Milliseconds(), len(output))
		logging.Emit(ctx, level, "card PNG encoding", logging.Event{Name: "card_render", Stage: "encode", Outcome: outcome, ErrorCode: code, Duration: elapsed}, slog.Int("bytes", len(output)))
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	encode := func(src image.Image) ([]byte, error) {
		var buffer bytes.Buffer
		if err := png.Encode(&buffer, src); err != nil {
			return nil, err
		}
		return buffer.Bytes(), nil
	}
	data, err := encode(img)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if len(data) <= maxCardPNGBytes && height <= maxHeight {
		return data, nil
	}
	scaled = true
	scale := 1.0
	if height > maxHeight {
		scale = float64(maxHeight) / float64(height)
	}
	if len(data) > maxCardPNGBytes {
		byBytes := math.Sqrt(float64(maxCardPNGBytes)/float64(len(data))) * 0.97
		if byBytes < scale {
			scale = byBytes
		}
	}
	if scale >= 1 {
		scale = 0.97
	}
	lastW, lastH := 0, 0
	for range 20 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nw := max(1, int(math.Floor(float64(width)*scale)))
		nh := max(1, int(math.Floor(float64(height)*scale)))
		if nh > maxHeight {
			nh = maxHeight
		}
		if nw == lastW && nh == lastH {
			scale *= 0.9
			continue
		}
		lastW, lastH = nw, nh
		dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, xdraw.Over, nil)
		data, err = encode(dst)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(data) <= maxCardPNGBytes && nh <= maxHeight {
			return data, nil
		}
		factor := 0.9
		if len(data) > maxCardPNGBytes {
			factor = math.Sqrt(float64(maxCardPNGBytes)/float64(len(data))) * 0.97
			if factor >= 0.98 {
				factor = 0.9
			}
		}
		scale *= factor
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// LinkPanelOwner finds an exact owner among the posts displayed by the card:
// the root, its parent chain, and its quote chain. It does not walk branches
// that the reader never sees.
func LinkPanelOwner(thread *model.Tweet, ownerID string) *model.Tweet {
	for _, node := range flatten(thread) {
		if node.tweet.ID == ownerID && !node.tweet.Tombstone {
			return node.tweet
		}
	}
	return nil
}

func flatten(tweet *model.Tweet) []*cardNode {
	if tweet == nil {
		return nil
	}
	seen := map[string]bool{}
	if tweet.ID != "" {
		seen[tweet.ID] = true
	}
	var parents []*model.Tweet
	for cursor := tweet.Parent; cursor != nil; cursor = cursor.Parent {
		if cursor.ID != "" {
			if seen[cursor.ID] {
				break
			}
			seen[cursor.ID] = true
		}
		parents = append(parents, cursor)
	}
	parentOmitted := 0
	if len(parents) > 3 {
		parentOmitted = len(parents) - 3
		parents = parents[:3]
	}
	var quotes []*model.Tweet
	for cursor := tweet.Quote; cursor != nil; cursor = cursor.Quote {
		if cursor.ID != "" {
			if seen[cursor.ID] {
				break
			}
			seen[cursor.ID] = true
		}
		quotes = append(quotes, cursor)
	}
	quoteOmitted := tweet.QuoteOmitted
	if extra := len(quotes) - 3; extra > quoteOmitted {
		quoteOmitted = extra
	}
	if len(quotes) > 3 {
		quotes = quotes[:3]
	}
	nodes := make([]*cardNode, 0, len(parents)+len(quotes)+1)
	for i := len(parents) - 1; i >= 0; i-- {
		node := &cardNode{tweet: parents[i], fontSize: bodySizeSub, lineHeight: bodyLineSub}
		node.label = fmt.Sprintf("回复 %d", i+1)
		if parentOmitted > 0 && i == len(parents)-1 {
			node.hint = fmt.Sprintf("另有 %d 条更早的回复未显示", parentOmitted)
			node.hintHeight = contextHintHeight
		}
		nodes = append(nodes, node)
	}
	for i := len(quotes) - 1; i >= 0; i-- {
		node := &cardNode{tweet: quotes[i], fontSize: bodySizeSub, lineHeight: bodyLineSub}
		node.label = fmt.Sprintf("引用 %d", i+1)
		if quoteOmitted > 0 && i == len(quotes)-1 {
			node.hint = "引用超过 3 层，仅显示最深 3 层"
			node.hintHeight = contextHintHeight
		}
		nodes = append(nodes, node)
	}
	nodes = append(nodes, &cardNode{tweet: tweet, fontSize: bodySizeMain, lineHeight: bodyLineMain, main: true})
	return nodes
}

type cardNode struct {
	tweet         *model.Tweet
	main          bool
	fontSize      float64
	lineHeight    float64
	y             float64
	bodyY         float64
	height        float64
	lines         []cardLine
	avatar        image.Image
	media         []cardMedia
	omitted       int
	omittedMedia  mediaCounts
	telegramAlbum bool
	noFold        bool
	noMedia       bool
	standalone    bool
	photoRow      bool
	name          string
	handle        string
	translation   []cardLine
	// Long-form articles get a bounded preview block (label + title + excerpt)
	// instead of the raw article URL, which tiles the card with unreadable links.
	articleTitle   []string
	articleExcerpt []string
	articleSource  string
	articleImage   image.Image
	articleHeight  float64
	// Context labels: "回复 N" for the parent chain and "引用 N" for the quote
	// chain. hint is the group's over-limit notice, drawn above this node.
	label       string
	hint        string
	hintHeight  float64
	unavailable bool
	// External link preview: domain, title, description plus a cover. summary
	// and summary_large_image keep the cover on the right; player puts a 16:9
	// cover on top with a play badge, a "视频" chip and an optional duration.
	linkDomain   string
	linkTitle    []string
	linkDesc     []string
	linkImage    image.Image
	linkKind     string
	linkDuration string
	linkHeight   float64
	releaseMedia func()
}

// cardTextBlock is one labelled body section. The translation comes first,
// then the original under its own label. Only a failed translation adds a
// notice to an original-only block.
type cardTextBlock struct {
	label      string
	labelColor color.Color
	lines      []cardLine
}

func (n *cardNode) textBlocks() []cardTextBlock {
	if len(n.translation) == 0 {
		if n.tweet.TranslationFailed && len(n.lines) > 0 {
			return []cardTextBlock{{label: "原文 · " + model.TranslationUnavailable, labelColor: goldColor, lines: n.lines}}
		}
		return []cardTextBlock{{lines: n.lines}}
	}
	label, labelColor := "译文", blueColor
	if n.tweet.TranslationPending {
		label, labelColor = "译文 · 可能不完整", goldColor
	}
	return []cardTextBlock{
		{label: label, labelColor: labelColor, lines: n.translation},
		{label: "原文", labelColor: goldColor, lines: n.lines},
	}
}

func textBlocksHeight(blocks []cardTextBlock, lineHeight float64) float64 {
	total := 0.0
	for index, block := range blocks {
		if index > 0 {
			total += paragraphGap
		}
		if block.label != "" {
			total += translationLabelHeight + translationLabelGap
		}
		total += textBlockHeight(block.lines, lineHeight)
	}
	return total
}

type cardMedia struct {
	image  image.Image
	width  float64
	height float64
}

// mediaCounts breaks omitted media down by type so the card hint names what
// was actually left out instead of calling every item a photo.
type mediaCounts struct {
	photos int
	videos int
	gifs   int
}

func (c *mediaCounts) add(item model.Media) {
	switch postMediaKind(item) {
	case "video":
		c.videos++
	case "gif":
		c.gifs++
	default:
		c.photos++
	}
}

// summary renders the omitted counts in the fixed order photos, videos, GIFs.
func (c mediaCounts) summary() string {
	parts := make([]string, 0, 3)
	if c.photos > 0 {
		parts = append(parts, fmt.Sprintf("%d 张图片", c.photos))
	}
	if c.videos > 0 {
		parts = append(parts, fmt.Sprintf("%d 个视频", c.videos))
	}
	if c.gifs > 0 {
		parts = append(parts, fmt.Sprintf("%d 个 GIF", c.gifs))
	}
	return strings.Join(parts, "、")
}

func (n *cardNode) mediaHint() string {
	if n.omitted == 0 {
		return ""
	}
	summary := n.omittedMedia.summary()
	if n.noMedia {
		return "无图模式：已省略 " + summary
	}
	if !n.telegramAlbum || n.noFold {
		notShown := summary + "未显示"
		if strings.HasSuffix(summary, "GIF") {
			// Keep the space between the Latin unit and the Chinese verb.
			notShown = summary + " 未显示"
		}
		if len(n.media) == 0 {
			return notShown + "，请查看原帖"
		}
		return "另有 " + notShown + "，请查看原帖"
	}
	if len(n.media) == 0 {
		return "共 " + summary + "，点击折叠回复查看"
	}
	return "另有 " + summary + "，请在折叠正文中查看"
}

// standaloneMediaOverflow reports the standalone rule: a post with more than
// three media items in total (photos, videos and GIFs in any mix, with or
// without text, poll, article, link card, community note or sensitive flag)
// keeps every item in the folded reply and draws none on the card. Replies and
// quotes keep the legacy per-media rules.
func standaloneMediaOverflow(node *cardNode) bool {
	return node.standalone && len(node.tweet.Media) > maxStandaloneMedia
}

// photoRowLimit selects the clean standalone pure-photo row before any
// download. Posts over the media cap are rejected by standaloneMediaOverflow
// first; replies and quotes retain their legacy policy.
func (n *cardNode) photoRowLimit() (int, bool) {
	t := n.tweet
	if !n.standalone || t.Tombstone || t.PossiblySensitive || len(t.Media) == 0 ||
		t.Poll != nil || t.Article != nil || t.LinkCard != nil || t.CommunityNote != nil {
		return 0, false
	}
	for _, item := range t.Media {
		if !strings.EqualFold(item.Type, "photo") {
			return 0, false
		}
	}
	return min(len(t.Media), maxRowPhotos), true
}

// planPhotoRow uses decoded dimensions, then rounds cumulative boundaries so
// every image touches the next on an integer pixel even for fractional widths.
func planPhotoRow(images []image.Image, width int) (media []cardMedia, height int) {
	var totalRatio float64
	for _, img := range images {
		if img == nil || img.Bounds().Empty() {
			continue
		}
		b := img.Bounds()
		ratio := float64(b.Dx()) / float64(b.Dy())
		media = append(media, cardMedia{image: img, width: ratio})
		totalRatio += ratio
	}
	if len(media) == 0 {
		return nil, 0
	}
	// Very tall rows scale down as a unit at the existing per-media height
	// cap. Do not fill the resulting space with padding or a stretched row.
	height = max(1, int(math.Round(min(float64(width)/totalRatio, maxImageHeight))))
	rowWidth := max(len(media), int(math.Round(min(float64(width), totalRatio*maxImageHeight))))
	left := 0
	var ratioSum float64
	for i := range media {
		ratioSum += media[i].width
		right := int(math.Round(float64(rowWidth) * ratioSum / totalRatio))
		right = min(max(right, left+1), rowWidth-(len(media)-i-1))
		media[i].width = float64(right - left)
		media[i].height = float64(height)
		left = right
	}
	return media, height
}

// prepareNodes fetches all avatars and media in parallel, then lays out each
// node sequentially.
func (r *Renderer) prepareNodes(ctx context.Context, nodes []*cardNode) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	type fetch struct {
		node     *cardNode
		media    []image.Image
		releases []func()
	}
	results := make([]fetch, len(nodes))
	releaseResults := func() {
		for i := range results {
			for _, release := range results[i].releases {
				if release != nil {
					release()
				}
			}
			results[i].releases = nil
		}
	}
	owned := false
	defer func() {
		if !owned {
			releaseResults()
		}
	}()
	var wg sync.WaitGroup
	for i, node := range nodes {
		node := node
		results[i].node = node
		slots := 1 + len(node.tweet.Media)
		linkURL := linkImageURL(node.tweet)
		if linkURL != "" {
			slots++
		}
		coverURL := articleCoverURL(node.tweet)
		if coverURL != "" {
			slots++
		}
		results[i].media = make([]image.Image, slots)
		results[i].releases = make([]func(), slots)
		// The avatar occupies index 0; media follow; then the link thumbnail and
		// the article cover, in the same order prepareNode reads them back.
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if ctx.Err() != nil {
				return
			}
			var inner sync.WaitGroup
			targets := make([]string, slots)
			targets[0] = avatarImageURL(node.tweet.Author.Avatar)
			limit, row := 0, false
			if !node.noMedia {
				// Row selection precedes decoding so hidden originals and thumbnail
				// alternatives are never downloaded. A standalone post over the
				// media cap draws nothing, so none of its media is fetched either;
				// the avatar, link card and article cover below still load.
				if !standaloneMediaOverflow(node) {
					limit, row = node.photoRowLimit()
					if row {
						for m, item := range node.tweet.Media[:limit] {
							targets[m+1] = item.URL
						}
					} else if len(node.tweet.Media) <= maxMedia {
						omitPhotos, omitGIFs := omittedMediaClasses(node.tweet, node.telegramAlbum)
						for m, item := range node.tweet.Media {
							if (omitPhotos && isPostPhoto(item)) || (omitGIFs && isPostGIF(item)) {
								continue
							}
							targets[m+1] = mediaURL(item)
						}
					}
				}
				next := 1 + len(node.tweet.Media)
				if linkURL != "" {
					targets[next] = linkURL
					next++
				}
				if coverURL != "" {
					targets[next] = coverURL
				}
			}
			for t, target := range targets {
				t := t
				if target == "" {
					continue
				}
				inner.Add(1)
				go func() {
					defer inner.Done()
					results[idx].media[t], results[idx].releases[t] = r.fetchImage(ctx, target, row && t > 0 && t <= limit)
				}()
			}
			inner.Wait()
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := range results {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.prepareNode(ctx, results[i].node, results[i].media)
		releases := results[i].releases
		results[i].node.releaseMedia = func() {
			for _, release := range releases {
				if release != nil {
					release()
				}
			}
		}
	}
	owned = true
	return nil
}

// stripMatchingURL deletes every body copy of a destination the card panel
// already carries. Deletion, not a domain substitution: the panel is the only
// place the domain may appear (design §4.4).
func stripMatchingURL(text, target string) string {
	for {
		next, found := textutil.StripURL(text, target)
		if !found {
			return text
		}
		text = next
	}
}

// stripArticleURL removes the article link the preview panel already carries.
// X posts often append it to the last sentence, producing one long unreadable
// line; textutil.StripURL deletes the whole token and the line if that was all
// it held, so no blank paragraph is left behind.
func stripArticleURL(text string, article *model.Article) string {
	// Same guard as prepareArticlePreview: without a title there is no panel to
	// carry the link, so the body must keep it.
	if article == nil || strings.TrimSpace(article.Title) == "" {
		return text
	}
	link := strings.TrimSpace(article.URL)
	if link == "" {
		return text
	}
	stripped := stripMatchingURL(text, link)
	if stripped == text {
		return text
	}
	return strings.TrimSpace(collapseBlankLines(stripped))
}

// collapseBlankLines keeps at most one blank line between paragraphs, so a
// removed URL-only line cannot leave a double gap.
func collapseBlankLines(value string) string {
	var out strings.Builder
	out.Grow(len(value))
	newlines := 0
	for _, char := range value {
		if char == '\n' {
			newlines++
			if newlines > 2 {
				continue
			}
		} else {
			newlines = 0
		}
		out.WriteRune(char)
	}
	return out.String()
}

func bodyWidthForNode(node *cardNode) float64 {
	if node.main {
		return float64(width - padding*2)
	}
	return float64(subTextW)
}

// wrapPanelLines wraps a panel title or description and keeps at most maxLines
// lines, ending the last one with an ellipsis when text was dropped.
func (r *Renderer) wrapPanelLines(value string, maxWidth, size float64, weight, maxLines int) []string {
	lines := r.wrapText(strings.TrimSpace(value), maxWidth, size, weight)
	if len(lines) <= maxLines {
		return lines
	}
	lines = lines[:maxLines]
	last := lines[maxLines-1]
	lines[maxLines-1] = r.truncate(last+"…", size, weight, maxWidth)
	return lines
}

// panelCoverSize is the right-column thumbnail for both the link card and the
// article panel: 320×168 on the main post, 240×126 on a sub post.
func panelCoverSize(node *cardNode) (float64, float64) {
	if node.main {
		return 320, 168
	}
	return 240, 126
}

// prepareArticlePreview builds the bounded article panel: a label, a title of at
// most two lines, an excerpt of at most three, and the source host. A full X
// article can run to tens of thousands of characters, so the export shows its
// opening only.
func (r *Renderer) prepareArticlePreview(node *cardNode, article *model.Article, bodyWidth float64, cover image.Image) {
	textWidth := bodyWidth - panelPad*2
	if cover != nil {
		coverWidth, coverHeight := panelCoverSize(node)
		if scaled := coverImage(cover, coverWidth, coverHeight); scaled != nil {
			node.articleImage = scaled
			textWidth -= coverWidth + panelCoverGap
		}
	}
	node.articleTitle = r.wrapPanelLines(article.Title, textWidth, panelTitleSize, panelTitleWeight, 2)
	var excerpt strings.Builder
	for _, block := range article.Body {
		text := strings.TrimSpace(block.Text)
		if text == "" {
			continue
		}
		if excerpt.Len() > 0 {
			excerpt.WriteString(" ")
		}
		excerpt.WriteString(text)
		if len([]rune(excerpt.String())) >= 180 {
			break
		}
	}
	if excerpt.Len() == 0 {
		excerpt.WriteString(article.PreviewText)
	}
	text := squeezeSpaces(excerpt.String())
	if len([]rune(text)) > 180 {
		text = clusterPrefix(text, 180) + "…"
	}
	node.articleExcerpt = r.wrapPanelLines(text, textWidth, panelDescSize, panelDescWeight, 3)
	node.articleSource = r.truncate("全文 · "+articleHost(article.URL), panelSourceSize, panelSourceWeight, textWidth)
	coverHeight := 0.0
	if node.articleImage != nil {
		coverHeight = float64(node.articleImage.Bounds().Dy())
	}
	node.articleHeight = articlePanelHeight(len(node.articleTitle), len(node.articleExcerpt), coverHeight)
}

// articlePanelHeight is the full panel height, including its top and bottom
// padding. Callers add panelGap on each side for the outer margin.
func articlePanelHeight(titleLines, excerptLines int, coverHeight float64) float64 {
	height := panelPad*2 + panelLabelHeight + panelLabelGap + float64(titleLines)*panelTitleLine
	if excerptLines > 0 {
		height += panelTitleGap + float64(excerptLines)*panelDescLine
	}
	height += panelSourceGap + panelSourceHeight
	if coverHeight > 0 {
		if withCover := panelPad*2 + coverHeight; withCover > height {
			height = withCover
		}
	}
	if height > articlePanelMax {
		height = articlePanelMax
	}
	return height
}

const (
	linkDomainRunes      = 28
	linkDescriptionRunes = 300
	linkSummaryMaxHeight = 280.0
	linkPlayerMaxHeight  = 820.0
	linkPlaySize         = 72.0
)

// LinkPanelWidth and LinkPanelHeight are the fixed size of a standalone link
// panel, independent of owner, text length, and thumbnail availability. The
// height fits the domain and two lines each of title and description.
const (
	LinkPanelWidth  = 1008
	LinkPanelHeight = 222
)

// RenderLinkPanel renders only the summary panel, not the owning post. If
// the thumbnail is unavailable or omitted by no-media mode, the text uses the
// entire inner width.
func (r *Renderer) RenderLinkPanel(ctx context.Context, link *model.LinkCard, options RenderOptions) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	domain := truncateRunes(linkCardDomain(link), linkDomainRunes)
	if domain == "" {
		return nil, fmt.Errorf("missing link panel domain")
	}
	if err := r.Ready(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var thumbnail image.Image
	if !options.NoMedia {
		var releaseThumbnail func()
		thumbnail, releaseThumbnail = r.fetchImage(ctx, strings.TrimSpace(link.Image), false)
		defer releaseThumbnail()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	node := &cardNode{main: true, linkDomain: domain}
	r.prepareSummaryLinkCard(node, link, LinkPanelWidth, thumbnail)
	dc := gg.NewContext(LinkPanelWidth, LinkPanelHeight)
	dc.SetColor(panelColor)
	dc.Clear()
	r.drawSummaryLinkCard(dc, node, 0, 0, LinkPanelWidth)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	if err := dc.EncodePNG(&buffer); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// prepareLinkCard lays out the external-link panel by card kind. summary and
// summary_large_image keep the text-left/thumbnail-right layout; player puts a
// 16:9 cover on top and its text below.
func (r *Renderer) prepareLinkCard(node *cardNode, bodyWidth float64, thumbnail image.Image) {
	card := node.tweet.LinkCard
	if card == nil {
		return
	}
	node.linkDomain = truncateRunes(linkCardDomain(card), linkDomainRunes)
	if node.linkDomain == "" {
		return
	}
	node.linkKind = strings.TrimSpace(card.Kind)
	if node.linkKind == "" {
		node.linkKind = "summary"
	}
	node.linkDuration = card.Duration
	if node.linkKind == "player" {
		r.preparePlayerCard(node, card, bodyWidth, thumbnail)
		return
	}
	r.prepareSummaryLinkCard(node, card, bodyWidth, thumbnail)
}

func (r *Renderer) titleStyle(node *cardNode) (float64, float64) {
	if node.main {
		return panelTitleSize, panelTitleLine
	}
	return panelTitleSubSize, panelTitleSubLine
}

func (r *Renderer) linkTextLayout(node *cardNode, card *model.LinkCard, textWidth float64) {
	titleSize, _ := r.titleStyle(node)
	node.linkTitle = r.wrapPanelLines(card.Title, textWidth, titleSize, panelTitleWeight, 2)
	node.linkDesc = r.wrapPanelLines(
		truncateRunes(squeezeSpaces(card.Description), linkDescriptionRunes), textWidth, panelDescSize, panelDescWeight, 2)
}

func (r *Renderer) linkTextHeight(node *cardNode) float64 {
	height := panelDomainHeight + panelDomainGap
	_, titleLine := r.titleStyle(node)
	height += float64(len(node.linkTitle)) * titleLine
	if len(node.linkDesc) > 0 {
		height += panelDescGap + float64(len(node.linkDesc))*panelDescLine
	}
	return height
}

// trimLinkText drops the description to one line, then the title, so a panel
// over its kind's cap loses text instead of the cover (design §4.3).
func (r *Renderer) trimLinkText(node *cardNode, textWidth float64) bool {
	if len(node.linkDesc) > 1 {
		node.linkDesc = []string{r.truncate(node.linkDesc[0]+"…", panelDescSize, panelDescWeight, textWidth)}
		return true
	}
	if len(node.linkTitle) > 1 {
		titleSize, _ := r.titleStyle(node)
		node.linkTitle = []string{r.truncate(node.linkTitle[0]+"…", titleSize, panelTitleWeight, textWidth)}
		return true
	}
	return false
}

func (r *Renderer) prepareSummaryLinkCard(node *cardNode, card *model.LinkCard, bodyWidth float64, thumbnail image.Image) {
	innerWidth := bodyWidth - panelPad*2
	textWidth := innerWidth
	thumbWidth, thumbHeight := panelCoverSize(node)
	if thumbnail != nil {
		if cover := coverImage(thumbnail, thumbWidth, thumbHeight); cover != nil {
			node.linkImage = cover
			textWidth -= thumbWidth + panelCoverGap
		}
	}
	r.linkTextLayout(node, card, textWidth)
	height := func() float64 {
		panelHeight := panelPad*2 + r.linkTextHeight(node)
		if node.linkImage != nil && panelPad*2+thumbHeight > panelHeight {
			panelHeight = panelPad*2 + thumbHeight
		}
		return panelHeight
	}
	heightNow := height()
	for heightNow > linkSummaryMaxHeight && r.trimLinkText(node, textWidth) {
		heightNow = height()
	}
	if heightNow > linkSummaryMaxHeight {
		heightNow = linkSummaryMaxHeight
	}
	node.linkHeight = heightNow
}

func (r *Renderer) preparePlayerCard(node *cardNode, card *model.LinkCard, bodyWidth float64, thumbnail image.Image) {
	innerWidth := bodyWidth - panelPad*2
	lead := panelLabelHeight + panelLabelGap
	if thumbnail != nil {
		coverHeight := math.Round(innerWidth * 9 / 16)
		if cover := coverImage(thumbnail, innerWidth, coverHeight); cover != nil {
			node.linkImage = cover
			lead = coverHeight + panelCoverGap
		}
	}
	r.linkTextLayout(node, card, innerWidth)
	heightNow := panelPad*2 + lead + r.linkTextHeight(node)
	for heightNow > linkPlayerMaxHeight && r.trimLinkText(node, innerWidth) {
		heightNow = panelPad*2 + lead + r.linkTextHeight(node)
	}
	if heightNow > linkPlayerMaxHeight {
		heightNow = linkPlayerMaxHeight
	}
	node.linkHeight = heightNow
}

// linkCardDomain names the site the preview points at. Upstream normally sends
// a display domain; the URL host is the fallback for payloads without one.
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

// truncateRunes caps a single-line label by rune count, keeping the ellipsis
// inside the cap.
func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit <= 1 {
		return clusterPrefix(value, limit)
	}
	return clusterPrefix(value, limit-1) + "…"
}

// squeezeSpaces collapses runs of whitespace so an excerpt wraps predictably.
func squeezeSpaces(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func articleHost(link string) string {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil || parsed.Host == "" {
		return "x.com"
	}
	return parsed.Host
}

func (r *Renderer) hasRenderableGlyph(value string, size float64, weight int) bool {
	face := r.face(size, weight)
	if face == nil {
		return false
	}
	chain, _ := face.(*fallbackFace)
	if chain == nil {
		return false
	}
	sawGlyph := false
	for _, char := range composed(value) {
		if unicode.IsSpace(char) || unicode.Is(unicode.Mn, char) || invisible(char) {
			continue
		}
		source := chain.source(char)
		if _, missing := source.(codePointFace); missing || source == nil {
			return false
		}
		// Blank characters such as U+2800 exist but show nothing.
		bounds, _, _ := source.GlyphBounds(char)
		sawGlyph = sawGlyph || !bounds.Empty()
	}
	return sawGlyph
}

func (r *Renderer) prepareNode(ctx context.Context, node *cardNode, images []image.Image) {
	if ctx.Err() != nil {
		return
	}
	if node.tweet.Tombstone {
		// Keep the node as a placeholder; the body carries the unavailable
		// notice instead of an empty quote block. A main-post tombstone keeps
		// its header name instead of falling through to the quote label.
		node.unavailable = true
		node.bodyY = 88
		if node.main {
			node.name = "原帖不可用"
			node.bodyY = 184
		}
		node.height = node.hintHeight + node.bodyY + contextHintLine + 10
		if node.height < 100 {
			node.height = 100
		}
		return
	}
	node.name = node.tweet.Author.Name
	if node.name != "" && node.tweet.Author.ScreenName != "" && !r.hasRenderableGlyph(node.name, node.fontSize, 600) {
		node.name = "@" + node.tweet.Author.ScreenName
	} else if node.name == "" {
		node.name = node.tweet.Author.ScreenName
	}
	if node.name == "" {
		node.name = "引用"
	}
	if node.tweet.Author.ScreenName != "" && node.name != "@"+node.tweet.Author.ScreenName {
		node.handle = "@" + node.tweet.Author.ScreenName
	}
	if len(images) > 0 {
		node.avatar = images[0]
	}
	next := len(node.tweet.Media) + 1
	var linkImage, articleCover image.Image
	if node.noMedia {
		// No-media mode keeps all text panels but never uses their visual
		// thumbnails. Do not read the skipped download slots.
	} else {
		if linkImageURL(node.tweet) != "" {
			if next < len(images) {
				linkImage = images[next]
			}
			next++
		}
		if articleCoverURL(node.tweet) != "" && next < len(images) {
			articleCover = images[next]
		}
	}
	if article := node.tweet.Article; article != nil && strings.TrimSpace(article.Title) != "" {
		r.prepareArticlePreview(node, article, bodyWidthForNode(node), articleCover)
	}
	bodyWidth := float64(width - padding*2)
	if !node.main {
		bodyWidth = float64(subTextW)
	}
	bodyText := node.tweet.Text
	if link := node.tweet.LinkCard; link != nil {
		bodyText = stripMatchingURL(bodyText, link.URL)
	}
	// Every node strips the article link its own panel carries: a bare article
	// URL in the body would duplicate the panel right below it.
	bodyText = stripArticleURL(bodyText, node.tweet.Article)
	node.lines = r.wrapParagraphs(bodyText, bodyWidth, node.fontSize, 500)
	if translated := strings.TrimSpace(node.tweet.Translation); translated != "" &&
		textutil.SpaceCJK(translated) != textutil.SpaceCJK(strings.TrimSpace(node.tweet.Text)) {
		if link := node.tweet.LinkCard; link != nil {
			translated = stripMatchingURL(translated, link.URL)
		}
		translated = stripArticleURL(translated, node.tweet.Article)
		node.translation = r.wrapParagraphs(translated, bodyWidth, node.fontSize, 500)
	}
	if node.main {
		node.bodyY = 184
	} else {
		node.bodyY = 88
	}
	y := node.bodyY + textBlocksHeight(node.textBlocks(), node.lineHeight)
	used := 0.0
	omitted := 0
	var omittedMedia mediaCounts
	omitPhotos, omitGIFs := omittedMediaClasses(node.tweet, node.telegramAlbum)
	// Non-row nodes keep the old count/height/ratio rules. Past the count
	// limit, they show no partial grid. Standalone posts over the media cap
	// skip every media item (and every type) before any other rule.
	if node.noMedia {
		for _, item := range node.tweet.Media {
			omittedMedia.add(item)
			omitted++
		}
	} else if standaloneMediaOverflow(node) {
		for _, item := range node.tweet.Media {
			omittedMedia.add(item)
			omitted++
		}
	} else if limit, row := node.photoRowLimit(); row {
		node.photoRow = true
		var rowHeight int
		if limit > 0 && len(images) > 1 {
			node.media, rowHeight = planPhotoRow(images[1:min(limit+1, len(images))], int(bodyWidth))
		}
		if rowHeight > 0 {
			y += panelGap + float64(rowHeight)
		}
		omitted = len(node.tweet.Media) - len(node.media)
		// photoRowLimit only selects pure-photo albums.
		omittedMedia.photos = omitted
	} else if len(node.tweet.Media) > maxMedia {
		for _, item := range node.tweet.Media {
			omittedMedia.add(item)
			omitted++
		}
	} else {
		for index := range node.tweet.Media {
			item := node.tweet.Media[index]
			if (omitPhotos && isPostPhoto(item)) || (omitGIFs && isPostGIF(item)) {
				omittedMedia.add(item)
				omitted++
				continue
			}
			if len(node.media) >= maxMedia {
				omittedMedia.add(item)
				omitted++
				continue
			}
			var img image.Image
			if index+1 < len(images) {
				img = images[index+1]
			}
			if img == nil {
				// A failed download used to become a large empty rectangle.
				omittedMedia.add(item)
				omitted++
				continue
			}
			sourceW, sourceH := 0.0, 0.0
			if img != nil && img.Bounds().Dx() > 0 {
				sourceW = float64(img.Bounds().Dx())
				sourceH = float64(img.Bounds().Dy())
			}
			ratio := 0.56
			if sourceW > 0 && sourceH > 0 {
				ratio = sourceH / sourceW
			}
			if ratio > maxMediaRatio {
				// Tall screenshots stay in the folded post instead of blowing up the card.
				omittedMedia.add(item)
				omitted++
				continue
			}
			drawWidth := bodyWidth
			if sourceW > 0 && sourceW < drawWidth && strings.ToLower(item.Type) != "gif" {
				// Keep small stills and video posters at native width; GIFs can fill the slot.
				drawWidth = sourceW
			}
			h := drawWidth * ratio
			if h > maxImageHeight {
				h = maxImageHeight
				if ratio > 0 {
					drawWidth = h / ratio
				}
			}
			if len(node.media) > 0 && used+h > maxMediaHeight {
				omittedMedia.add(item)
				omitted++
				continue
			}
			node.media = append(node.media, cardMedia{image: img, width: drawWidth, height: h})
			used += h + panelGap
			y += panelGap + h
		}
	}
	if node.tweet.LinkCard != nil {
		r.prepareLinkCard(node, bodyWidth, linkImage)
	}
	node.omitted = omitted
	node.omittedMedia = omittedMedia
	if omitted > 0 {
		y += panelGap + 34
	}
	if node.linkDomain != "" {
		y += panelGap + node.linkHeight
	}
	if len(node.articleTitle) > 0 {
		y += panelGap + node.articleHeight
	}
	node.height = node.hintHeight + y + 10
	if node.height < 100 {
		node.height = 100
	}
}

func (r *Renderer) drawHeader(dc *gg.Context, node *cardNode, nameX, bodyW, top float64) {
	maxText := bodyW
	if node.main {
		maxText = float64(width-padding-qrSize-24) - nameX
		r.drawTextWeight(dc, r.truncate(node.name, 34, 600, maxText), nameX, top+32, 34, textColor, 600)
		if node.handle != "" {
			r.drawHandle(dc, r.truncate(node.handle, 28, 500, maxText), nameX, top+76, 28, muteColor, 500)
		}
		return
	}
	nameSize := node.fontSize
	if nameSize > 28 {
		nameSize = 28
	}
	if node.label != "" {
		// The label shares the name baseline and is right-aligned to the body
		// edge, so it never collides with the name.
		labelWidth := r.measure(node.label, contextLabelSize, contextLabelWeight)
		r.drawTextBaseline(dc, node.label, nameX+bodyW-labelWidth,
			top+4+nameSize*0.82, contextLabelSize, muteColor, contextLabelWeight)
		maxText = bodyW - labelWidth - 12
	}
	if node.unavailable {
		return
	}
	r.drawTextWeight(dc, r.truncate(node.name, nameSize, 600, maxText), nameX, top+4, nameSize, textColor, 600)
	if node.handle != "" {
		r.drawHandle(dc, r.truncate(node.handle, 24, 500, maxText), nameX, top+40, 24, muteColor, 500)
	}
}

// drawPanel paints the shared panel surface: #16181C fill, 1px #2F3336
// stroke, 12px radius. Link cards and the article block differ only inside.
func (r *Renderer) drawPanel(dc *gg.Context, x, y, w, h float64) {
	dc.SetColor(panelColor)
	dc.DrawRoundedRectangle(x, y, w, h, panelRadius)
	dc.Fill()
	dc.SetColor(lineColor)
	dc.SetLineWidth(1)
	dc.DrawRoundedRectangle(x+0.5, y+0.5, w-1, h-1, panelRadius-0.5)
	dc.Stroke()
}

// drawLinkCard paints the external-link panel by kind. summary and
// summary_large_image keep the text-left/cover-right layout; player puts a
// 16:9 cover on top with the play badge, the "视频" chip and the duration.
func (r *Renderer) drawLinkCard(dc *gg.Context, node *cardNode, x, y, w float64) {
	r.drawPanel(dc, x, y, w, node.linkHeight)
	if node.linkKind == "player" {
		r.drawPlayerCard(dc, node, x, y, w)
		return
	}
	r.drawSummaryLinkCard(dc, node, x, y, w)
}

func (r *Renderer) drawSummaryLinkCard(dc *gg.Context, node *cardNode, x, y, w float64) {
	textX := x + panelPad
	if node.linkImage != nil {
		thumbWidth := float64(node.linkImage.Bounds().Dx())
		dc.DrawImage(node.linkImage, int(x+w-panelPad-thumbWidth), int(y+panelPad))
	}
	r.drawLinkText(dc, node, textX, y+panelPad)
}

func (r *Renderer) drawPlayerCard(dc *gg.Context, node *cardNode, x, y, w float64) {
	top := y + panelPad
	if node.linkImage != nil {
		coverWidth := float64(node.linkImage.Bounds().Dx())
		coverHeight := float64(node.linkImage.Bounds().Dy())
		dc.DrawImage(node.linkImage, int(x+panelPad), int(top))
		r.drawPlayBadge(dc, x+panelPad+coverWidth/2, top+coverHeight/2, linkPlaySize)
		r.drawOverlayChip(dc, x+panelPad+12, top+12, "视频", 20)
		if node.linkDuration != "" {
			chipWidth := r.measure(node.linkDuration, 20, 600) + 16
			chipHeight := 30.0
			r.drawOverlayChip(dc, x+panelPad+coverWidth-12-chipWidth, top+coverHeight-12-chipHeight, node.linkDuration, 20)
		}
		top += coverHeight + panelCoverGap
	} else {
		// No cover means no empty 16:9 frame: the panel says it is a video link
		// and keeps the text rhythm (design §4.3).
		r.drawTextWeight(dc, "视频 · 链接", x+panelPad, top, panelLabelSize, muteColor, panelLabelWeight)
		top += panelLabelHeight + panelLabelGap
	}
	r.drawLinkText(dc, node, x+panelPad, top)
}

// drawLinkText paints domain → title → description. The caller has already
// advanced past the cover or the video label.
func (r *Renderer) drawLinkText(dc *gg.Context, node *cardNode, x, y float64) {
	titleSize, titleLine := r.titleStyle(node)
	top := y
	r.drawTextWeight(dc, node.linkDomain, x, top, panelDomainSize, blueColor, panelDomainWeight)
	top += panelDomainHeight + panelDomainGap
	for _, line := range node.linkTitle {
		r.drawTextWeight(dc, line, x, top, titleSize, textColor, panelTitleWeight)
		top += titleLine
	}
	if len(node.linkDesc) > 0 {
		top += panelDescGap
		for _, line := range node.linkDesc {
			r.drawTextWeight(dc, line, x, top, panelDescSize, articleTextColor, panelDescWeight)
			top += panelDescLine
		}
	}
}

// drawPlayBadge is the 72px static play affordance: a translucent black circle
// with a white triangle. It marks a video cover, it never plays anything.
func (r *Renderer) drawPlayBadge(dc *gg.Context, cx, cy, size float64) {
	dc.SetRGBA(0, 0, 0, 0.62)
	dc.DrawCircle(cx, cy, size/2)
	dc.Fill()
	dc.SetColor(color.White)
	dc.MoveTo(cx-size*0.12, cy-size*0.19)
	dc.LineTo(cx-size*0.12, cy+size*0.19)
	dc.LineTo(cx+size*0.22, cy)
	dc.ClosePath()
	dc.Fill()
}

// drawOverlayChip is the translucent label used for "视频" and the duration.
func (r *Renderer) drawOverlayChip(dc *gg.Context, x, y float64, label string, size float64) {
	width := r.measure(label, size, 600) + 16
	height := size + 10
	dc.SetRGBA(0, 0, 0, 0.72)
	dc.DrawRoundedRectangle(x, y, width, height, 4)
	dc.Fill()
	r.drawTextBaseline(dc, label, x+8, y+height/2+size*0.35, size, color.White, 600)
}

// drawArticlePanel is the long-article block: the same panel component, a
// "长文章" label, the title, a bounded excerpt and the source link label. The
// blue left bar is gone; the label and the accent source line identify it.
func (r *Renderer) drawArticlePanel(dc *gg.Context, node *cardNode, x, y, w float64) {
	r.drawPanel(dc, x, y, w, node.articleHeight)
	if node.articleImage != nil {
		dc.DrawImage(node.articleImage, int(x+w-panelPad-float64(node.articleImage.Bounds().Dx())), int(y+panelPad))
	}
	textX := x + panelPad
	textY := y + panelPad
	r.drawTextWeight(dc, "长文章", textX, textY, panelLabelSize, muteColor, panelLabelWeight)
	textY += panelLabelHeight + panelLabelGap
	for _, line := range node.articleTitle {
		r.drawTextWeight(dc, line, textX, textY, panelTitleSize, textColor, panelTitleWeight)
		textY += panelTitleLine
	}
	if len(node.articleExcerpt) > 0 {
		textY += panelTitleGap
		for _, line := range node.articleExcerpt {
			r.drawTextWeight(dc, line, textX, textY, panelDescSize, articleTextColor, panelDescWeight)
			textY += panelDescLine
		}
	}
	textY += panelSourceGap
	r.drawTextWeight(dc, node.articleSource, textX, textY, panelSourceSize, blueColor, panelSourceWeight)
}

// drawClipNotice marks a card that was cut at maxCardHeight so the reader knows
// the text continues, and where to find it.
func (r *Renderer) drawClipNotice(dc *gg.Context, height int) {
	band := clipNoticeHeight
	top := height - footerHeight - band
	dc.SetColor(color.RGBA{0, 0, 0, 235})
	dc.DrawRectangle(0, float64(top), width, float64(band))
	dc.Fill()
	dc.SetColor(blueColor)
	dc.SetLineWidth(3)
	dc.DrawLine(padding, float64(top+band), width-padding, float64(top+band))
	dc.Stroke()
	dc.SetColor(textColor)
	if face := r.face(26, 600); face != nil {
		dc.SetFontFace(face)
		dc.DrawStringAnchored("正文过长，此处截断 · 完整内容见折叠正文或 -t 文章", width/2, float64(top+52), 0.5, 0.5)
	}
}

// footerMetric is one X metric in the closing row: its icon and the number
// drawn next to it.
type footerMetric struct {
	kind  string
	value string
}

func (r *Renderer) footerMetrics(tweet *model.Tweet) []footerMetric {
	return []footerMetric{
		{"heart", formatCount(tweet.Likes)},
		{"retweet", formatCount(tweet.Retweets)},
		{"reply", formatCount(tweet.Replies)},
		{"views", formatCountPtr(tweet.Views)},
		{"bookmark", formatCount(tweet.Bookmarks)},
	}
}

// footerRowWidth is where the metrics end before the timestamp that is aligned
// to the right edge of the content area.
func (r *Renderer) footerRowWidth(metrics []footerMetric, spacing float64) float64 {
	total := 0.0
	for _, metric := range metrics {
		total += 42 + r.measure(metric.value, 28, 500)
	}
	return total + spacing*float64(len(metrics)-1)
}

// footerSpacing tightens the five-metric row from 30px to 20px before the
// timestamp so the counts never collide with the date (design §4.7).
func (r *Renderer) footerSpacing(metrics []footerMetric, dateText string) float64 {
	dateWidth := 0.0
	if dateText != "" {
		dateWidth = 40 + r.measure(dateText, 28, 500)
	}
	if r.footerRowWidth(metrics, 30)+dateWidth > float64(width-padding*2) {
		return 20
	}
	return 30
}

func (r *Renderer) drawFooter(dc *gg.Context, tweet *model.Tweet, height int) {
	y := float64(height - footerHeight)
	dc.SetColor(dividerColor)
	dc.DrawRectangle(padding, y, width-padding*2, 1.5)
	dc.Fill()

	x := float64(padding)
	iconSize := 30.0
	baseline := y + 52
	metrics := r.footerMetrics(tweet)
	dateText := formatTimestamp(tweet.CreatedAt)
	spacing := r.footerSpacing(metrics, dateText)
	for _, metric := range metrics {
		size := iconSize
		if metric.kind == "retweet" {
			size = iconSize * 1.15
		}
		iconY := baseline - iconVisualBottom(metric.kind)*size/24
		if metric.kind == "reply" {
			iconY += 2
		}
		drawXIcon(dc, metric.kind, x, iconY, size)
		r.drawTextBaseline(dc, metric.value, x+42, baseline, 28, articleTextColor, 500)
		x += 42 + r.measure(metric.value, 28, 500) + spacing
	}
	if dateText != "" {
		r.drawTextRightBaseline(dc, dateText, width-padding, baseline, 28, muteColor)
	}
}

func iconVisualBottom(kind string) float64 {
	switch kind {
	case "heart":
		return 21.35
	case "retweet":
		return 19 // 18 plus the 2px stroke
	case "reply":
		return 21.8
	case "views":
		return 21
	case "bookmark":
		return 21
	default:
		return 24
	}
}

func formatTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	cst := time.FixedZone("CST", 8*3600)
	layouts := []string{
		time.RFC1123,
		time.RFC1123Z,
		time.RFC3339,
		time.RFC3339Nano,
		"Mon Jan 02 15:04:05 -0700 2006",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.In(cst).Format("2006/01/02 15:04:05")
		}
	}
	if parsed, err := time.Parse("2006-01-02T15:04:05+0000", raw); err == nil {
		return parsed.In(cst).Format("2006/01/02 15:04:05")
	}
	return ""
}

// avatarImageURL asks X for a 400px avatar. The timeline payload often points
// at the 48px `_normal` variant, which turns into a visibly blurry circle in
// the 128px export card.
func avatarImageURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.Contains(raw, "pbs.twimg.com/profile_images/") {
		return raw
	}
	for _, suffix := range []string{"_normal", "_bigger", "_mini", "_200x200"} {
		if index := strings.LastIndex(raw, suffix+"."); index >= 0 {
			raw = raw[:index] + "_400x400" + raw[index+len(suffix):]
			break
		}
	}
	return raw
}

func (r *Renderer) drawAvatar(dc *gg.Context, img image.Image, x, y, size float64) {
	if img == nil {
		dc.SetRGB(0.11, 0.58, 0.94)
		dc.DrawCircle(x+size/2, y+size/2, size/2)
		dc.Fill()
	} else {
		// Draw at 4x and downsample: a 1px alpha mask at the final size still
		// leaves a stair-stepped rim on the 1080px card, most visible along
		// the flat bottom of an avatar.
		const supersample = 4
		sizePx := int(math.Round(size * supersample))
		if sizePx < 1 {
			sizePx = 1
		}
		circle := image.NewRGBA(image.Rect(0, 0, sizePx, sizePx))
		bounds := img.Bounds()
		side := bounds.Dx()
		if bounds.Dy() < side {
			side = bounds.Dy()
		}
		source := image.Rect(
			bounds.Min.X+(bounds.Dx()-side)/2,
			bounds.Min.Y+(bounds.Dy()-side)/2,
			bounds.Min.X+(bounds.Dx()+side)/2,
			bounds.Min.Y+(bounds.Dy()+side)/2,
		)
		xdraw.CatmullRom.Scale(circle, circle.Bounds(), img, source, xdraw.Over, nil)
		radius := float64(sizePx) / 2
		for py := range sizePx {
			for px := range sizePx {
				dx, dy := float64(px)+0.5-radius, float64(py)+0.5-radius
				dist := math.Sqrt(dx*dx + dy*dy)
				index := py*circle.Stride + px*4
				coverage := radius + 0.5 - dist
				if coverage <= 0 {
					circle.Pix[index+3] = 0
					continue
				}
				if coverage < 1 {
					circle.Pix[index+3] = uint8(float64(circle.Pix[index+3]) * coverage)
				}
			}
		}
		dst := image.Rect(
			int(math.Round(x)), int(math.Round(y)),
			int(math.Round(x+size)), int(math.Round(y+size)),
		)
		xdraw.CatmullRom.Scale(dc.Image().(*image.RGBA), dst, circle, circle.Bounds(), xdraw.Over, nil)
	}

}

func (r *Renderer) drawQR(dc *gg.Context, target string, x, y float64) {
	if target == "" {
		return
	}
	code, err := qrcode.New(target, qrcode.Medium)
	if err != nil {
		return
	}
	bitmap := code.Bitmap()
	if len(bitmap) == 0 {
		return
	}
	// Reference style: no plate, no quiet-zone rectangle, light modules on dark.
	// Bitmap() pads a 4-module border; crop it so the symbol itself spans exactly
	// qrSize and matches the main avatar, which is the same 128px square. The
	// surrounding dark card (>=36px) supplies the quiet zone.
	modules := len(bitmap) - 8 // drop the library's 4-module border on each side
	if modules <= 0 {
		return
	}
	cell := qrSize / float64(modules)
	dc.SetRGB(1, 1, 1)
	for row := 0; row < modules; row++ {
		for column := 0; column < modules; column++ {
			if !bitmap[row+4][column+4] {
				continue
			}
			dc.DrawRectangle(
				x+float64(column)*cell,
				y+float64(row)*cell,
				cell+0.25, cell+0.25,
			)
			dc.Fill()
		}
	}
}

func (r *Renderer) drawTextWeight(dc *gg.Context, value string, x, y, size float64, fill color.Color, weight int) {
	r.drawTextBaseline(dc, value, x, y+size*0.82, size, fill, weight)
}

func (r *Renderer) drawTextBaseline(dc *gg.Context, value string, x, baseline, size float64, fill color.Color, weight int) {
	if value == "" {
		return
	}
	face := r.face(size, weight)
	if face == nil {
		return
	}
	dc.SetColor(fill)
	dc.SetFontFace(face)
	layoutText(dc, face, value, x, baseline, size)
}

func (r *Renderer) drawTextRightBaseline(dc *gg.Context, value string, x, baseline, size float64, fill color.Color) {
	if value == "" {
		return
	}
	width := r.measure(value, size, 500)
	r.drawTextBaseline(dc, value, x-width, baseline, size, fill, 500)
}

func (r *Renderer) drawHandle(dc *gg.Context, handle string, x, y, size float64, fill color.Color, weight int) {
	if handle == "" {
		return
	}
	if strings.HasPrefix(handle, "@") && len(handle) > 1 {
		atWidth := r.measure("@", size, weight)
		r.drawTextWeight(dc, "@", x, y+size*0.11, size, fill, weight)
		r.drawTextWeight(dc, handle[1:], x+atWidth, y, size, fill, weight)
		return
	}
	r.drawTextWeight(dc, handle, x, y, size, fill, weight)
}
func (r *Renderer) face(size float64, weight int) font.Face {
	if weight >= 600 {
		weight = 600
	} else {
		weight = 500
	}
	key := faceKey{size: size, weight: weight}
	r.mu.Lock()
	defer r.mu.Unlock()
	if face, ok := r.faces[key]; ok {
		return face
	}
	path := r.cfg.FontFile
	if weight >= 600 {
		path = r.cfg.SemiboldFile
	}
	parsed, ok := r.parsed[path]
	if !ok {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		fontData, err := opentype.Parse(data)
		if err != nil {
			return nil
		}
		r.parsed[path] = fontData
		parsed = fontData
	}
	face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil
	}
	// Configured fonts first, then the embedded families, then the code point.
	face = &fallbackFace{primary: &sharedFace{face: face}, fallbacks: append(r.fallbackFacesLocked(size), packFace{size: size}, codePointFace{size: size})}
	r.faces[key] = face
	return face
}

// fallbackFace draws each character with the first font of the chain that has it.
type fallbackFace struct {
	primary   font.Face
	fallbacks []font.Face
}

func (f *fallbackFace) Close() error { return f.primary.Close() }

// source returns the font for r, or nil. Some configured fonts map a visible
// character to an empty glyph; the search continues past those, and ends at the
// embedded families, whose blank glyphs are intentional.
func (f *fallbackFace) source(r rune) font.Face {
	if f.draws(f.primary, r) {
		return f.primary
	}
	for _, face := range f.fallbacks {
		if f.draws(face, r) {
			return face
		}
	}
	return nil
}

func (f *fallbackFace) draws(face font.Face, r rune) bool {
	if _, embedded := face.(packFace); embedded || unicode.IsSpace(r) || invisible(r) {
		_, ok := face.GlyphAdvance(r)
		return ok
	}
	bounds, _, ok := face.GlyphBounds(r)
	return ok && !bounds.Empty()
}

func (f *fallbackFace) Glyph(dot fixed.Point26_6, r rune) (image.Rectangle, image.Image, image.Point, fixed.Int26_6, bool) {
	if face := f.source(r); face != nil {
		return face.Glyph(dot, r)
	}
	return image.Rectangle{}, nil, image.Point{}, 0, false
}

func (f *fallbackFace) GlyphBounds(r rune) (fixed.Rectangle26_6, fixed.Int26_6, bool) {
	if face := f.source(r); face != nil {
		return face.GlyphBounds(r)
	}
	return fixed.Rectangle26_6{}, 0, false
}

func (f *fallbackFace) GlyphAdvance(r rune) (fixed.Int26_6, bool) {
	if face := f.source(r); face != nil {
		return face.GlyphAdvance(r)
	}
	return 0, false
}

func (f *fallbackFace) Kern(r0, r1 rune) fixed.Int26_6 {
	return f.primary.Kern(r0, r1)
}

func (f *fallbackFace) Metrics() font.Metrics { return f.primary.Metrics() }

// sharedFace serializes one opentype.Face. Cards render concurrently with cached
// faces, while opentype.Face reuses its buffers and returned mask between calls.
type sharedFace struct {
	mu   sync.Mutex
	face font.Face
}

func (f *sharedFace) Close() error { return f.face.Close() }

func (f *sharedFace) Glyph(dot fixed.Point26_6, r rune) (image.Rectangle, image.Image, image.Point, fixed.Int26_6, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rect, mask, at, advance, ok := f.face.Glyph(dot, r)
	if alpha, reused := mask.(*image.Alpha); reused {
		owned := *alpha
		owned.Pix = slices.Clone(alpha.Pix)
		mask = &owned
	}
	return rect, mask, at, advance, ok
}

func (f *sharedFace) GlyphBounds(r rune) (fixed.Rectangle26_6, fixed.Int26_6, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.face.GlyphBounds(r)
}

func (f *sharedFace) GlyphAdvance(r rune) (fixed.Int26_6, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.face.GlyphAdvance(r)
}

func (f *sharedFace) Kern(r0, r1 rune) fixed.Int26_6 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.face.Kern(r0, r1)
}

func (f *sharedFace) Metrics() font.Metrics {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.face.Metrics()
}

// fallbackFacesLocked must be called with r.mu held. Fonts that fail to load
// are skipped, so a missing asset degrades to fewer fallbacks, not a panic.
func (r *Renderer) fallbackFacesLocked(size float64) []font.Face {
	paths := r.fallbackPaths()
	if len(paths) == 0 {
		return nil
	}
	faces := make([]font.Face, 0, len(paths))
	for _, path := range paths {
		if face := r.fallbackFaceLocked(path, size); face != nil {
			faces = append(faces, face)
		}
	}
	return faces
}

func (r *Renderer) fallbackPaths() []string {
	if len(r.cfg.FallbackFiles) > 0 {
		return r.cfg.FallbackFiles
	}
	if strings.TrimSpace(r.cfg.EmojiFile) == "" {
		return nil
	}
	return []string{r.cfg.EmojiFile}
}

func (r *Renderer) fallbackFaceLocked(path string, size float64) font.Face {
	parsed, ok := r.parsed[path]
	if !ok {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		parsedFont, err := opentype.Parse(data)
		if err != nil {
			return nil
		}
		r.parsed[path] = parsedFont
		parsed = parsedFont
	}
	cacheKey := faceKey{size: size, weight: fallbackWeight(path)}
	if face, ok := r.faces[cacheKey]; ok {
		return face
	}
	face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		return nil
	}
	shared := &sharedFace{face: face}
	r.faces[cacheKey] = shared
	return shared
}

// fallbackWeight keeps each fallback font in its own cache slot.
func fallbackWeight(path string) int {
	hash := 2166136261 // FNV-1a, 32-bit
	for i := 0; i < len(path); i++ {
		hash ^= int(path[i])
		hash *= 16777619
	}
	if hash < 0 {
		hash = -hash
	}
	return emojiWeight + hash%100000
}

func (r *Renderer) measure(value string, size float64, weight int) float64 {
	face := r.face(size, weight)
	if face == nil {
		return 0
	}
	return layoutText(nil, face, value, 0, 0, size)
}

func (r *Renderer) truncate(value string, size float64, weight int, maxWidth float64) string {
	if value == "" || maxWidth <= 0 {
		return ""
	}
	if r.measure(value, size, weight) <= maxWidth {
		return value
	}
	lo, hi := 0, len([]rune(value))
	for lo+1 < hi {
		mid := (lo + hi) / 2
		if r.measure(clusterPrefix(value, mid)+"…", size, weight) <= maxWidth {
			lo = mid
		} else {
			hi = mid
		}
	}
	return clusterPrefix(value, lo) + "…"
}

// wrapText lays text out with UAX #14 break opportunities and measures with the
// card's own font chain. CJK/Latin spacing is applied first so the export reads
// like the original post rather than a run-together string.
func (r *Renderer) wrapText(value string, maxWidth, size float64, weight int) []string {
	value = textutil.SpaceCJK(value)
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var lines []string
	for _, paragraph := range strings.Split(strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n"), "\n") {
		if strings.TrimSpace(paragraph) == "" {
			lines = append(lines, "")
			continue
		}
		lines = append(lines, keepDirection(paragraph, textutil.Wrap(paragraph, maxWidth, func(chunk string) float64 {
			return r.measure(chunk, size, weight)
		}))...)
	}
	return lines
}

// cardLine is one drawn line plus the paragraph gap that precedes it. A blank
// source line becomes a 16px gap on the next line instead of an empty row
// (design §4.4).
type cardLine struct {
	text string
	gap  float64
}

const (
	paragraphGap = 16.0
	// Translation block: 22/600 label, 12 gap, body. The original label repeats
	// the pattern after one paragraph gap.
	translationLabelGap    = 12.0
	translationLabelHeight = 30.0
	urlLineRunes           = 48
	urlTailRunes           = 12
)

// textBlockHeight is the summed line height and paragraph gaps of a block. It
// must match the draw loop exactly or panels drift away from the text above.
func textBlockHeight(lines []cardLine, lineHeight float64) float64 {
	total := 0.0
	for _, line := range lines {
		total += line.gap + lineHeight
	}
	return total
}

// wrapParagraphs splits the body into paragraphs and lays each one out. A
// paragraph that contains a URL is cut at the URL first: the URL becomes its
// own atomic line (middle-elided when too wide) and the text on either side
// wraps normally. Wrap's UAX #14 behaviour is untouched.
func (r *Renderer) wrapParagraphs(value string, maxWidth, size float64, weight int) []cardLine {
	value = textutil.SpaceCJK(strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n"))
	var lines []cardLine
	pendingGap := 0.0
	for _, paragraph := range strings.Split(value, "\n") {
		if strings.TrimSpace(paragraph) == "" {
			// Consecutive blank lines collapse into one paragraph gap; leading
			// and trailing blanks are dropped.
			if len(lines) > 0 {
				pendingGap = paragraphGap
			}
			continue
		}
		previousURL := false
		for _, segment := range textutil.SplitURLs(paragraph) {
			if segment.URL {
				lines = append(lines, cardLine{text: r.fitURL(segment.Text, maxWidth, size, weight), gap: pendingGap})
				pendingGap = 0
				previousURL = true
				continue
			}
			text := segment.Text
			if previousURL {
				// "URL。" is one unit: a sentence stop right after an atomic URL
				// belongs to that line, never to a line of its own.
				head, rest := leadingPunctuation(strings.TrimLeft(text, " \t"))
				if head != "" {
					lines[len(lines)-1].text += head
					text = rest
				}
				previousURL = false
			}
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			for _, wrapped := range r.wrapText(text, maxWidth, size, weight) {
				lines = append(lines, cardLine{text: wrapped, gap: pendingGap})
				pendingGap = 0
			}
		}
	}
	return lines
}

// leadingPunctuation splits a run of sentence punctuation from the start of
// value, so it can hang after the URL token it directly follows.
func leadingPunctuation(value string) (string, string) {
	runes := []rune(value)
	end := 0
	for end < len(runes) {
		switch runes[end] {
		case '.', ',', ';', ':', '!', '?', '。', '，', '、', '；', '：', '！', '？',
			')', ']', '}', '）', '】', '》', '」', '』', '”', '’', '］', '｝', '〉', '〕', '〗', '〙', '〛', '…':
			end++
		default:
			return string(runes[:end]), string(runes[end:])
		}
	}
	return string(runes[:end]), ""
}

// fitURL keeps a URL on one line. When it is too wide it elides the middle:
// the host, an ellipsis and the last 12 characters, capped at 48 characters
// (design §4.4).
func (r *Renderer) fitURL(raw string, maxWidth, size float64, weight int) string {
	if r.measure(raw, size, weight) <= maxWidth && len([]rune(raw)) <= urlLineRunes {
		return raw
	}
	host := ""
	if parsed, err := url.Parse(raw); err == nil {
		host = parsed.Host
	}
	runes := []rune(raw)
	tail := urlTailRunes
	if len(runes) < tail {
		tail = len(runes)
	}
	candidate := host + "…" + string(runes[len(runes)-tail:])
	if len([]rune(candidate)) > urlLineRunes {
		candidate = string([]rune(candidate)[:urlLineRunes-1]) + "…"
	}
	if r.measure(candidate, size, weight) > maxWidth {
		return r.truncate(candidate, size, weight, maxWidth)
	}
	return candidate
}

func mediaURL(item model.Media) string {
	if item.Thumb != "" {
		return item.Thumb
	}
	return item.URL
}

// postMediaKind classifies media the same way as isPostPhoto: only "video" and
// "gif" (case-insensitive) are not post photos; everything else is a photo.
func postMediaKind(item model.Media) string {
	switch strings.ToLower(item.Type) {
	case "video":
		return "video"
	case "gif":
		return "gif"
	default:
		return "photo"
	}
}

// isPostPhoto mirrors the rich renderer's media classification: only photos
// belong to the album; videos/GIFs and link previews are separate media.
func isPostPhoto(item model.Media) bool {
	return postMediaKind(item) == "photo"
}

func isPostGIF(item model.Media) bool {
	return postMediaKind(item) == "gif"
}

func postPhotoCount(tweet *model.Tweet) int {
	count := 0
	for _, item := range tweet.Media {
		if isPostPhoto(item) {
			count++
		}
	}
	return count
}

func postGIFCount(tweet *model.Tweet) int {
	count := 0
	for _, item := range tweet.Media {
		if isPostGIF(item) {
			count++
		}
	}
	return count
}

// omittedMediaClasses reports the media classes a node drops before sizing or
// downloading: album-mode photos on multi-photo nodes, and every GIF when the
// node has more than one (the folded reply keeps all of them; a lone GIF still
// renders as a static cover). prepareNodes and prepareNode must agree so the
// card never downloads an image it will not draw.
func omittedMediaClasses(tweet *model.Tweet, telegramAlbum bool) (omitPhotos, omitGIFs bool) {
	return telegramAlbum && postPhotoCount(tweet) > 1, postGIFCount(tweet) > 1
}

// linkImageURL is the card thumbnail slot. A player panel prefers YouTube's
// stable thumbnail over the pbs card_img URL, which times out. Same guard as
// prepareLinkCard: no URL means no download and no empty slot.
func linkImageURL(tweet *model.Tweet) string {
	if tweet.LinkCard == nil {
		return ""
	}
	card := tweet.LinkCard
	if strings.TrimSpace(card.Kind) == "player" {
		if thumbnail := card.YouTubeThumbnail(); thumbnail != "" {
			return thumbnail
		}
	}
	return strings.TrimSpace(card.Image)
}

// articleCoverURL is the article cover slot, only when the article will draw a
// panel at all (it needs a title).
func articleCoverURL(tweet *model.Tweet) string {
	if tweet.Article == nil || strings.TrimSpace(tweet.Article.Title) == "" {
		return ""
	}
	return strings.TrimSpace(tweet.Article.Cover)
}

func (r *Renderer) fetchImage(ctx context.Context, target string, originalSize bool) (image.Image, func()) {
	if target == "" || ctx.Err() != nil {
		return nil, func() {}
	}
	parsed, err := url.Parse(target)
	if err != nil || !r.mediaPolicy.Allows(parsed) {
		logging.Debug(ctx, "media fetch skipped", "reason", "destination not allowed")
		return nil, func() {}
	}
	if r.recentlyFailed(target) {
		logging.Debug(ctx, "media fetch skipped", "reason", "recent failure")
		return nil, func() {}
	}
	if r.fetchSlots != nil {
		select {
		case r.fetchSlots <- struct{}{}:
			defer func() { <-r.fetchSlots }()
		case <-ctx.Done():
			return nil, func() {}
		}
	}
	if ctx.Err() != nil {
		return nil, func() {}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		logging.Debug(ctx, "media fetch skipped", "reason", "invalid request")
		return nil, func() {}
	}
	req.Header.Set("user-agent", "XPost-Go/0.1")
	req.Header.Set("accept", "image/*")
	req.Header.Set("referer", "https://x.com/")
	resp, err := r.cfg.Client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			r.rememberFailure(target)
		}
		logging.Debug(ctx, "media fetch failed", "reason", "transport")
		return nil, func() {}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		r.rememberFailure(target)
		logging.Debug(ctx, "media fetch failed", "reason", "status", "status", resp.StatusCode)
		return nil, func() {}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxImage+1))
	if err != nil || len(body) > maxImage {
		if ctx.Err() == nil {
			r.rememberFailure(target)
		}
		logging.Debug(ctx, "media fetch failed", "reason", "read")
		return nil, func() {}
	}
	if ctx.Err() != nil {
		return nil, func() {}
	}
	r.clearFailure(target)
	config, _, err := imageutil.CheckBytes(body)
	if err != nil {
		logging.Debug(ctx, "media fetch failed", "reason", "decode_limits")
		return nil, func() {}
	}
	reserve, err := r.cfg.DecodeBudget.Reserve(ctx, int64(config.Width)*int64(config.Height))
	if err != nil {
		logging.Debug(ctx, "media fetch failed", "reason", "decode_budget")
		return nil, func() {}
	}
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		reserve()
		logging.Debug(ctx, "media fetch failed", "reason", "decode")
		return nil, func() {}
	}
	if ctx.Err() != nil {
		reserve()
		return nil, func() {}
	}
	bounds := img.Bounds()
	const contentWidth = width - padding*2
	if !originalSize && bounds.Dx() > contentWidth {
		ratio := float64(contentWidth) / float64(bounds.Dx())
		dst := image.NewRGBA(image.Rect(0, 0, contentWidth, int(float64(bounds.Dy())*ratio)))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, xdraw.Over, nil)
		return dst, reserve
	}
	return img, reserve
}

// recentlyFailed stops repeated dials to an unreachable host: without it every
// card render paid the full timeout again.
func (r *Renderer) recentlyFailed(target string) bool {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	until, ok := r.failUntil[target]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(r.failUntil, target)
		return false
	}
	return true
}

func (r *Renderer) rememberFailure(target string) {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	if len(r.failUntil) >= 500 {
		for key := range r.failUntil {
			delete(r.failUntil, key)
			break
		}
	}
	r.failUntil[target] = time.Now().Add(mediaFailureTTL)
}

func (r *Renderer) clearFailure(target string) {
	r.failMu.Lock()
	delete(r.failUntil, target)
	r.failMu.Unlock()
}

func fitImage(img image.Image, w, h float64) image.Image {
	dw, dh := int(w), int(h)
	if img == nil || dw < 1 || dh < 1 {
		return nil
	}
	if img.Bounds().Dx() == dw && img.Bounds().Dy() == dh {
		return img
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), xdraw.Over, nil)
	return dst
}

// coverImage scales an image to fill w×h and crops the overflow, so the 1.91:1
// link thumbnail is never stretched.
func coverImage(img image.Image, w, h float64) image.Image {
	dw, dh := int(w), int(h)
	if img == nil || dw < 1 || dh < 1 {
		return nil
	}
	source := img.Bounds()
	if source.Dx() < 1 || source.Dy() < 1 {
		return nil
	}
	if source.Dx() == dw && source.Dy() == dh {
		return img
	}
	scale := float64(dw) / float64(source.Dx())
	if vertical := float64(dh) / float64(source.Dy()); vertical > scale {
		scale = vertical
	}
	scaledWidth := int(float64(source.Dx())*scale + 0.5)
	scaledHeight := int(float64(source.Dy())*scale + 0.5)
	if scaledWidth < dw {
		scaledWidth = dw
	}
	if scaledHeight < dh {
		scaledHeight = dh
	}
	scaled := image.NewRGBA(image.Rect(0, 0, scaledWidth, scaledHeight))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), img, source, xdraw.Over, nil)
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	draw.Draw(dst, dst.Bounds(), scaled, image.Pt((scaledWidth-dw)/2, (scaledHeight-dh)/2), draw.Src)
	return dst
}

func formatCount(value int64) string {
	switch {
	case value >= 1_000_000_000:
		return compact(float64(value)/1_000_000_000) + "B"
	case value >= 1_000_000:
		return compact(float64(value)/1_000_000) + "M"
	case value >= 1_000:
		return compact(float64(value)/1_000) + "K"
	default:
		return fmt.Sprintf("%d", value)
	}
}

func compact(value float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", value), ".0")
}

func formatCountPtr(value *int64) string {
	if value == nil {
		return "0"
	}
	return formatCount(*value)
}
