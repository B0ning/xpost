package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"xpost/internal/logging"
)

var (
	ErrNotFound = errors.New("tweet not found")
	ErrFetch    = errors.New("twitter upstream failed")
)

type Config struct {
	FXBase     string
	VXBase     string
	FXFallback string
	// ArticleMirror is the search page that maps an article id to the post that
	// carries it. It is a fixed host in production; tests point it at httptest.
	ArticleMirror string
	Timeout       time.Duration
	VXFallback    time.Duration
	HTTPClient    *http.Client
}

func ConfigFromEnv() Config {
	return Config{
		FXBase:        env("FXTWITTER_BASE", "https://api.fxtwitter.com"),
		VXBase:        env("VXTWITTER_BASE", "https://api.vxtwitter.com"),
		FXFallback:    env("FXTWITTER_FALLBACK_BASE", "https://fxtwitter.dpdns.org"),
		ArticleMirror: env("ARTICLE_MIRROR_BASE", "https://meppp.com/"),
		Timeout:       durationEnv("TWITTER_FETCH_TIMEOUT", 6*time.Second),
		VXFallback:    durationEnv("VX_FALLBACK_AFTER", 900*time.Millisecond),
		HTTPClient:    &http.Client{Timeout: 20 * time.Second},
	}
}

type Client struct {
	cfg Config
}

func New(cfg Config) *Client {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{cfg: cfg}
}

func (c *Client) FetchStatus(ctx context.Context, id string) (map[string]any, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	started := time.Now()
	primary, primaryErr := c.fetchFx(ctx, c.cfg.FXBase, id)
	if primaryErr == nil {
		if quoteNeedsEnrichment(primary) {
			if vx, err := c.fetchVX(ctx, id); err == nil && hasQuote(vx) {
				primary["quote"] = vx["quote"]
			}
		}
		logging.Debug(ctx, "upstream hit", "id", id, "mirror", "fx",
			"duration_ms", time.Since(started).Milliseconds())
		return primary, nil
	}
	if errors.Is(primaryErr, ErrNotFound) {
		logging.Debug(ctx, "upstream not found", "id", id, "mirror", "fx",
			"duration_ms", time.Since(started).Milliseconds())
		return nil, primaryErr
	}
	if fallback, err := c.fetchFx(ctx, c.cfg.FXFallback, id); err == nil {
		logging.Info(ctx, "upstream fallback hit", "id", id, "mirror", "fx-fallback",
			"duration_ms", time.Since(started).Milliseconds())
		return fallback, nil
	}
	if vx, err := c.fetchVX(ctx, id); err == nil {
		logging.Info(ctx, "upstream fallback hit", "id", id, "mirror", "vx",
			"duration_ms", time.Since(started).Milliseconds())
		return vx, nil
	}
	logging.Warn(ctx, "upstream failed", "id", id, "err", primaryErr,
		"duration_ms", time.Since(started).Milliseconds())
	return nil, ErrFetch
}

func (c *Client) ResolveArticleID(ctx context.Context, articleID string) (string, error) {
	articleID = strings.TrimSpace(articleID)
	if !allDigits(articleID) || len(articleID) < 5 {
		return "", ErrNotFound
	}
	transient := false
	for _, base := range []string{c.cfg.FXBase, c.cfg.FXFallback} {
		query := fmt.Sprintf("%s/2/search?q=%s&count=10", strings.TrimRight(base, "/"), url.QueryEscape(articleID))
		var payload map[string]any
		if err := c.getJSON(ctx, query, &payload); err != nil {
			if !errors.Is(err, ErrNotFound) {
				transient = true
			}
			continue
		}
		results, _ := payload["results"].([]any)
		for _, raw := range results {
			item, _ := raw.(map[string]any)
			if item == nil || !strings.Contains(asText(item["text"]), articleID) {
				continue
			}
			if id := asText(item["id"]); id != "" {
				logging.Debug(ctx, "article resolved", "article", articleID, "id", id)
				return id, nil
			}
		}
	}
	id, err := c.resolveArticleViaMirror(ctx, articleID)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, ErrNotFound) {
		transient = true
	}
	if transient {
		return "", ErrFetch
	}
	return "", ErrNotFound
}

var articleStatusPattern = regexp.MustCompile(`(?i)(?:x|twitter)\.com/(?:i/)?(?:[A-Za-z0-9_]+/)?status/(\d{5,})`)

const (
	// articleMirrorBytes keeps one search page from exhausting memory; meppp's
	// result page is a few hundred KiB at most.
	articleMirrorBytes = 1 << 20
	articleMirrorLimit = 10 * time.Second
	// articleMirrorAgent is a plain browser identity: the page is served for
	// human visitors, and a bare Go agent gets a stripped response.
	articleMirrorAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
)

// resolveArticleViaMirror finds the post that embeds an article. X exposes no
// public mapping and the FxTwitter search endpoint is unavailable, so the
// mirror page is the only keyless route. Every candidate is verified through
// FetchStatus: a search page also links posts that merely mention the article,
// and a wrong link would render someone else's post.
func (c *Client) resolveArticleViaMirror(ctx context.Context, articleID string) (string, error) {
	started := time.Now()
	page, err := c.fetchArticleMirror(ctx, articleID)
	if err != nil {
		logging.Debug(ctx, "article mirror failed", "article", articleID, "err", err,
			"duration_ms", time.Since(started).Milliseconds())
		return "", err
	}
	transient := false
	for _, postID := range articlePostIDs(page) {
		status, err := c.FetchStatus(ctx, postID)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				transient = true
			}
			continue
		}
		if articleIDOf(status) != articleID {
			continue
		}
		logging.Info(ctx, "article mirror resolved", "article", articleID, "id", postID,
			"duration_ms", time.Since(started).Milliseconds())
		return postID, nil
	}
	if transient {
		return "", ErrFetch
	}
	return "", ErrNotFound
}

// fetchArticleMirror reads the search page for one article id. Only the
// configured origin is fetched: the id is data, never a URL the caller controls.
// Redirects must stay on that exact origin (scheme, host and port), so a
// compromised mirror cannot point the request, or the reply, at another host.
func (c *Client) fetchArticleMirror(ctx context.Context, articleID string) (string, error) {
	base := strings.TrimSpace(c.cfg.ArticleMirror)
	if base == "" {
		return "", ErrNotFound
	}
	parsedBase, err := url.Parse(base)
	if err != nil || parsedBase.Hostname() == "" {
		return "", ErrNotFound
	}
	origin := strings.ToLower(parsedBase.Scheme + "://" + parsedBase.Host)
	sameOrigin := func(candidate *url.URL) bool {
		return strings.ToLower(candidate.Scheme+"://"+candidate.Host) == origin
	}
	target := strings.TrimRight(base, "/") + "/?q=" + url.QueryEscape(articleID)
	requestCtx, cancel := context.WithTimeout(ctx, articleMirrorLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		return "", ErrFetch
	}
	req.Header.Set("user-agent", articleMirrorAgent)
	req.Header.Set("accept", "text/html,application/xhtml+xml")
	client := *c.cfg.HTTPClient
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 4 || !sameOrigin(next.URL) {
			// ErrUseLastResponse returns the 3xx itself, which the status check
			// below rejects: no request is ever made to the other host.
			return http.ErrUseLastResponse
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", ErrFetch
	}
	defer resp.Body.Close()
	// Defence in depth: CheckRedirect already refused off-origin redirects, and
	// nothing but the configured origin may answer.
	if !sameOrigin(resp.Request.URL) {
		return "", ErrFetch
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", ErrFetch
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, articleMirrorBytes+1))
	if err != nil || len(body) > articleMirrorBytes {
		return "", ErrFetch
	}
	return string(body), nil
}

// articlePostIDs lists the post ids a mirror page links to, in page order and
// without duplicates: the same post often appears several times.
func articlePostIDs(page string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, match := range articleStatusPattern.FindAllStringSubmatch(page, -1) {
		id := match[1]
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// articleIDOf reads the article id a status carries, or "" when it has none.
func articleIDOf(status map[string]any) string {
	article, _ := status["article"].(map[string]any)
	if article == nil {
		return ""
	}
	return asText(article["id"])
}

func (c *Client) fetchFx(ctx context.Context, base, id string) (map[string]any, error) {
	target := fmt.Sprintf("%s/2/status/%s", strings.TrimRight(base, "/"), url.PathEscape(id))
	var payload map[string]any
	if err := c.getJSON(ctx, target, &payload); err != nil {
		return nil, err
	}
	status, _ := payload["status"].(map[string]any)
	if status == nil {
		status, _ = payload["tweet"].(map[string]any)
	}
	if status == nil {
		return nil, ErrNotFound
	}
	return status, nil
}

func (c *Client) fetchVX(ctx context.Context, id string) (map[string]any, error) {
	var lastErr error
	for _, path := range []string{"/i/status/", "/2/status/"} {
		target := strings.TrimRight(c.cfg.VXBase, "/") + path + url.PathEscape(id)
		var payload map[string]any
		if err := c.getJSON(ctx, target, &payload); err != nil {
			lastErr = err
			continue
		}
		return vxToStatus(payload), nil
	}
	if lastErr == nil {
		lastErr = ErrFetch
	}
	return nil, lastErr
}

func (c *Client) getJSON(ctx context.Context, target string, result *map[string]any) error {
	started := time.Now()
	host := hostOf(target)
	requestCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		logging.Debug(ctx, "upstream request invalid", "host", host, "err", err)
		return ErrFetch
	}
	req.Header.Set("user-agent", "XPost-Go/0.1")
	resp, attempts, err := c.doWithRetry(requestCtx, req)
	if err != nil {
		logging.Debug(ctx, "upstream request failed", "host", host, "attempts", attempts,
			"duration_ms", time.Since(started).Milliseconds(), "err", err)
		return err
	}
	defer resp.Body.Close()
	logging.Debug(ctx, "upstream response", "host", host, "status", resp.StatusCode,
		"attempts", attempts, "duration_ms", time.Since(started).Milliseconds())
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ErrFetch
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		logging.Debug(ctx, "upstream read failed", "host", host, "err", err)
		return ErrFetch
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	if err := decoder.Decode(result); err != nil {
		logging.Debug(ctx, "upstream decode failed", "host", host, "err", err)
		return ErrFetch
	}
	return nil
}

// doWithRetry retries transient failures once. Upstream mirrors return 5xx under
// load, and a single immediate retry turns most of those into successes; a 404
// or a 4xx is a real answer and is returned as-is. attempts counts the requests
// actually made, so the log shows whether the retry ran.
func (c *Client) doWithRetry(ctx context.Context, req *http.Request) (*http.Response, int, error) {
	var lastErr error
	attempts := 0
	for attempt := range 2 {
		attempts = attempt + 1
		if attempt > 0 {
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return nil, attempts, ErrFetch
			}
		}
		current := req
		if attempt > 0 {
			current = req.Clone(ctx)
			if req.GetBody != nil {
				if body, err := req.GetBody(); err == nil {
					current.Body = body
				}
			}
		}
		resp, err := c.cfg.HTTPClient.Do(current)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode < 500 {
			return resp, attempts, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		lastErr = ErrFetch
	}
	if lastErr != nil {
		return nil, attempts, ErrFetch
	}
	return nil, attempts, ErrFetch
}

// hostOf names the mirror without logging the full URL: paths carry tweet and
// article ids and grow long.
func hostOf(target string) string {
	parsed, err := url.Parse(target)
	if err != nil {
		return ""
	}
	return parsed.Host
}

func vxToStatus(v map[string]any) map[string]any {
	var quote map[string]any
	if qrt, _ := v["qrt"].(map[string]any); qrt != nil && asText(qrt["tweetID"]) != "" {
		quote = vxToStatus(qrt)
	}
	media := make([]any, 0)
	if items, _ := v["media_extended"].([]any); items != nil {
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			// vxTwitter lists the link preview thumbnail under media_extended;
			// it is not a photo the author attached and would show up twice.
			if strings.Contains(asText(item["url"]), "/card_img/") {
				continue
			}
			kind := "video"
			switch asText(item["type"]) {
			case "image":
				kind = "photo"
			case "gif":
				kind = "gif"
			}
			media = append(media, map[string]any{
				"type": kind, "url": asText(item["url"]),
				"thumbnail_url": asText(item["thumbnail_url"]),
				"width":         item["width"], "height": item["height"],
				"duration": numberOrZero(item["duration"]) / 1000,
				"altText":  asText(item["alt_text"]),
			})
		}
	}
	var created string
	if epoch := numberOrZero(v["date_epoch"]); epoch > 0 {
		created = time.Unix(int64(epoch), 0).UTC().Format(time.RFC1123)
	} else {
		created = asText(v["date"])
	}
	var reply any
	if asText(v["replyingToID"]) != "" {
		reply = map[string]any{
			"screen_name":  asText(v["replyingTo"]),
			"status":       asText(v["replyingToID"]),
			"display_name": "",
		}
	}
	author := map[string]any{
		"name": asText(v["user_name"]), "screen_name": asText(v["user_screen_name"]),
		"avatar_url":   asText(v["user_profile_image_url"]),
		"verification": map[string]any{"verified": false},
	}
	status := map[string]any{
		"id": asText(v["tweetID"]), "url": asText(v["tweetURL"]), "text": asText(v["text"]),
		"lang": asText(v["lang"]), "likes": v["likes"], "replies": v["replies"],
		"retweets": v["retweets"], "views": v["views"], "created_at": created,
		"author": author, "media": map[string]any{"all": media},
		"replying_to": reply, "possibly_sensitive": v["possibly_sensitive"],
		"poll": nil, "article": nil, "community_note": v["communityNote"],
	}
	if quote != nil {
		status["quote"] = quote
	}
	return status
}

func quoteNeedsEnrichment(tweet map[string]any) bool {
	quote, _ := tweet["quote"].(map[string]any)
	if quote == nil {
		return false
	}
	if asText(quote["id"]) == "" {
		return true
	}
	author, _ := quote["author"].(map[string]any)
	return author == nil || asText(author["screen_name"]) == ""
}

func hasQuote(tweet map[string]any) bool {
	quote, _ := tweet["quote"].(map[string]any)
	return quote != nil && asText(quote["id"]) != ""
}

func asText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		return ""
	}
}

func numberOrZero(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case json.Number:
		v, _ := typed.Float64()
		return v
	case string:
		v, _ := strconv.ParseFloat(typed, 64)
		return v
	case int:
		return float64(typed)
	default:
		return 0
	}
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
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
