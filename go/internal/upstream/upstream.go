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
	"sync/atomic"
	"time"

	"xpost/internal/logging"
	"xpost/internal/metrics"
	"xpost/internal/trace"
)

var (
	ErrNotFound = errors.New("tweet not found")
	ErrFetch    = errors.New("twitter upstream failed")
)

const (
	maxMirrorJSONBytes     = 8 << 20
	maxMirrorRedirects     = 4
	defaultFetchTimeout    = 6 * time.Second
	defaultFetchBudget     = 10 * time.Second
	defaultVXFallbackAfter = 900 * time.Millisecond
	defaultArticleBudget   = 15 * time.Second
	// maxArticleCandidates caps how many linked posts one mirror page may make
	// us verify; the rest are ignored to avoid serial FetchStatus amplification.
	maxArticleCandidates = 4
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
	// Budget bounds one FetchStatus call across primary, hedge, fallback and
	// retries. ArticleBudget bounds ResolveArticleID including candidate checks.
	Budget        time.Duration
	ArticleBudget time.Duration
	HTTPClient    *http.Client
}

func ConfigFromEnv() Config {
	return Config{
		FXBase:        env("FXTWITTER_BASE", "https://api.fxtwitter.com"),
		VXBase:        env("VXTWITTER_BASE", "https://api.vxtwitter.com"),
		FXFallback:    env("FXTWITTER_FALLBACK_BASE", "https://fxtwitter.dpdns.org"),
		ArticleMirror: env("ARTICLE_MIRROR_BASE", "https://meppp.com/"),
		Timeout:       durationEnv("TWITTER_FETCH_TIMEOUT", defaultFetchTimeout),
		VXFallback:    durationEnv("VX_FALLBACK_AFTER", defaultVXFallbackAfter),
		Budget:        durationEnv("TWITTER_FETCH_BUDGET", defaultFetchBudget),
		ArticleBudget: durationEnv("TWITTER_ARTICLE_BUDGET", defaultArticleBudget),
		HTTPClient:    &http.Client{Timeout: 20 * time.Second},
	}
}

type Client struct {
	cfg Config
}

func New(cfg Config) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultFetchTimeout
	}
	if cfg.VXFallback <= 0 {
		cfg.VXFallback = defaultVXFallbackAfter
	}
	if cfg.Budget <= 0 {
		cfg.Budget = defaultFetchBudget
	}
	if cfg.ArticleBudget <= 0 {
		cfg.ArticleBudget = defaultArticleBudget
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{cfg: cfg}
}

type fetchResult struct {
	status map[string]any
	err    error
}

func (c *Client) FetchStatus(ctx context.Context, id string) (status map[string]any, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	started := time.Now()
	opCtx, cancelOp := context.WithTimeout(ctx, c.cfg.Budget)
	defer cancelOp()
	var attempts atomic.Int64
	var (
		vxCh, fallbackCh chan fetchResult
		vxStarted        bool
		fallbackStarted  bool
	)
	chosenMirror := "none"
	// Registered after cancelOp so it runs before the context is canceled and
	// can still tell a real budget timeout from an explicit cancellation.
	defer func() {
		outcome := "hit"
		switch {
		case err == nil:
		case errors.Is(err, ErrNotFound):
			outcome = "not_found"
		case errors.Is(err, context.DeadlineExceeded), errors.Is(opCtx.Err(), context.DeadlineExceeded):
			outcome = "timeout"
		case errors.Is(err, context.Canceled), errors.Is(opCtx.Err(), context.Canceled):
			outcome = "canceled"
		default:
			outcome = "error"
		}
		trace.Log(ctx, "upstream-status",
			"op=status outcome=%s mirror=%s attempts=%d hedged=%t fallback=%t duration_ms=%d",
			outcome, chosenMirror, attempts.Load(), vxStarted, fallbackStarted,
			time.Since(started).Milliseconds())
		if err != nil {
			recordUpstreamFailure(metrics.UpstreamStatus, opCtx, err)
		}
	}()
	tasksCtx, cancelTasks := context.WithCancel(opCtx)
	defer cancelTasks()

	primaryCh := make(chan fetchResult, 1)
	go func() {
		status, err := c.fetchFx(tasksCtx, c.cfg.FXBase, "fx", id, &attempts)
		primaryCh <- fetchResult{status: status, err: err}
	}()

	var (
		primaryDone  bool
		vxDone       bool
		fallbackDone bool
		primaryErr   error
	)
	startVX := func(reason string) {
		if vxStarted {
			return
		}
		vxStarted = true
		trace.Log(ctx, "upstream-hedge", "mirror=vx reason=%s elapsed_ms=%d",
			reason, time.Since(started).Milliseconds())
		vxCh = make(chan fetchResult, 1)
		go func() {
			status, err := c.fetchVX(tasksCtx, id, &attempts)
			vxCh <- fetchResult{status: status, err: err}
		}()
	}
	startFallback := func(reason string) {
		if fallbackStarted {
			return
		}
		fallbackStarted = true
		trace.Log(ctx, "upstream-fallback", "mirror=fx-fallback reason=%s elapsed_ms=%d",
			reason, time.Since(started).Milliseconds())
		fallbackCh = make(chan fetchResult, 1)
		go func() {
			status, err := c.fetchFx(tasksCtx, c.cfg.FXFallback, "fx-fallback", id, &attempts)
			fallbackCh <- fetchResult{status: status, err: err}
		}()
	}
	fail := func() (map[string]any, error) {
		cancelTasks()
		err := primaryErr
		if err == nil {
			err = opCtx.Err()
		}
		if err == nil {
			err = ErrFetch
		}
		logging.Warn(opCtx, "upstream failed", "id", id, "err", err,
			"duration_ms", time.Since(started).Milliseconds())
		return nil, ErrFetch
	}
	hedge := time.NewTimer(c.cfg.VXFallback)
	defer hedge.Stop()

	for {
		var hedgeC <-chan time.Time
		if !primaryDone && !vxStarted {
			hedgeC = hedge.C
		}
		select {
		case <-opCtx.Done():
			return fail()
		case <-hedgeC:
			startVX("slow_primary")
		case result := <-primaryCh:
			primaryDone = true
			primaryErr = result.err
			if result.err == nil {
				cancelTasks()
				chosenMirror = "fx"
				if quoteNeedsEnrichment(result.status) {
					if vx, err := c.fetchVX(opCtx, id, &attempts); err == nil && hasQuote(vx) {
						result.status["quote"] = vx["quote"]
					}
				}
				logging.Debug(opCtx, "upstream hit", "id", id, "mirror", "fx",
					"duration_ms", time.Since(started).Milliseconds())
				return result.status, nil
			}
			if errors.Is(result.err, ErrNotFound) {
				cancelTasks()
				chosenMirror = "fx"
				logging.Debug(opCtx, "upstream not found", "id", id, "mirror", "fx",
					"duration_ms", time.Since(started).Milliseconds())
				return nil, ErrNotFound
			}
			// A non-404 failure races both backups immediately instead of
			// waiting for the hedge timer or trying them serially.
			startFallback("primary_error")
			startVX("primary_error")
		case result := <-vxCh:
			vxDone = true
			if result.err == nil {
				cancelTasks()
				chosenMirror = "vx"
				logging.Info(opCtx, "upstream fallback hit", "id", id, "mirror", "vx",
					"duration_ms", time.Since(started).Milliseconds())
				return result.status, nil
			}
		case result := <-fallbackCh:
			fallbackDone = true
			if result.err == nil {
				cancelTasks()
				chosenMirror = "fx-fallback"
				logging.Info(opCtx, "upstream fallback hit", "id", id, "mirror", "fx-fallback",
					"duration_ms", time.Since(started).Milliseconds())
				return result.status, nil
			}
		}
		if primaryDone && vxStarted && fallbackStarted && vxDone && fallbackDone {
			return fail()
		}
	}
}

func (c *Client) ResolveArticleID(ctx context.Context, articleID string) (resolved string, err error) {
	articleID = strings.TrimSpace(articleID)
	if !allDigits(articleID) || len(articleID) < 5 {
		return "", ErrNotFound
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, c.cfg.ArticleBudget)
	defer cancel()
	defer func() {
		outcome := "hit"
		switch {
		case err == nil:
		case errors.Is(err, ErrNotFound):
			outcome = "not_found"
		case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
			outcome = "timeout"
		case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
			outcome = "canceled"
		default:
			outcome = "error"
		}
		trace.Log(ctx, "upstream-article", "op=article outcome=%s duration_ms=%d",
			outcome, time.Since(started).Milliseconds())
		if err != nil {
			recordUpstreamFailure(metrics.UpstreamArticle, ctx, err)
		}
	}()
	if ctx.Err() != nil {
		return "", ErrFetch
	}
	transient := false
	for _, source := range []struct{ base, mirror string }{
		{c.cfg.FXBase, "fx"}, {c.cfg.FXFallback, "fx-fallback"},
	} {
		if ctx.Err() != nil {
			transient = true
			break
		}
		query := fmt.Sprintf("%s/2/search?q=%s&count=10", strings.TrimRight(source.base, "/"), url.QueryEscape(articleID))
		var payload map[string]any
		if err := c.getJSON(ctx, query, source.mirror, "search", &payload, nil); err != nil {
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
	if !errors.Is(err, ErrNotFound) || ctx.Err() != nil {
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
	candidates := articlePostIDs(page)
	if len(candidates) > maxArticleCandidates {
		logging.Debug(ctx, "article candidates capped", "article", articleID,
			"found", len(candidates), "limit", maxArticleCandidates)
		candidates = candidates[:maxArticleCandidates]
	}
	for _, postID := range candidates {
		if ctx.Err() != nil {
			transient = true
			break
		}
		status, err := c.FetchStatus(ctx, postID)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				transient = true
			}
			if ctx.Err() != nil {
				break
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
	if ctx.Err() != nil {
		transient = true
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
	started := time.Now()
	outcome := "error"
	status := 0
	attempts := 0
	defer func() {
		trace.Log(ctx, "upstream-request",
			"mirror=article endpoint=article-search attempts=%d status=%d outcome=%s duration_ms=%d",
			attempts, status, outcome, time.Since(started).Milliseconds())
	}()
	base := strings.TrimSpace(c.cfg.ArticleMirror)
	if base == "" {
		outcome = "invalid_config"
		return "", ErrNotFound
	}
	parsedBase, err := url.Parse(base)
	if err != nil || parsedBase.Hostname() == "" {
		outcome = "invalid_config"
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
		outcome = "invalid_request"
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
	attempts = 1
	resp, err := client.Do(req)
	if err != nil {
		outcome = contextOutcome(requestCtx)
		return "", ErrFetch
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	// Defence in depth: CheckRedirect already refused off-origin redirects, and
	// nothing but the configured origin may answer.
	if !sameOrigin(resp.Request.URL) {
		outcome = "redirect_rejected"
		return "", ErrFetch
	}
	if resp.StatusCode == http.StatusNotFound {
		outcome = "not_found"
		return "", ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		outcome = "http_error"
		return "", ErrFetch
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("content-type"), ";")[0]))
	if contentType != "" && contentType != "text/html" && contentType != "application/xhtml+xml" {
		outcome = "content_type"
		return "", ErrFetch
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, articleMirrorBytes+1))
	if err != nil || len(body) > articleMirrorBytes {
		if err == nil || contextOutcome(requestCtx) == "request_failed" {
			outcome = "read_error"
		} else {
			outcome = contextOutcome(requestCtx)
		}
		return "", ErrFetch
	}
	outcome = "ok"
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

func (c *Client) fetchFx(ctx context.Context, base, mirror, id string, attempts *atomic.Int64) (map[string]any, error) {
	target := fmt.Sprintf("%s/2/status/%s", strings.TrimRight(base, "/"), url.PathEscape(id))
	var payload map[string]any
	if err := c.getJSON(ctx, target, mirror, "status", &payload, attempts); err != nil {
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

func (c *Client) fetchVX(ctx context.Context, id string, attempts *atomic.Int64) (map[string]any, error) {
	var lastErr error
	for _, path := range []string{"/i/status/", "/2/status/"} {
		if ctx.Err() != nil {
			return nil, ErrFetch
		}
		target := strings.TrimRight(c.cfg.VXBase, "/") + path + url.PathEscape(id)
		var payload map[string]any
		if err := c.getJSON(ctx, target, "vx", "status", &payload, attempts); err != nil {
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

func (c *Client) getJSON(ctx context.Context, target, mirror, endpoint string, result *map[string]any, attempts *atomic.Int64) (err error) {
	started := time.Now()
	outcome := "error"
	status := 0
	madeAttempts := 0
	defer func() {
		trace.Log(ctx, "upstream-request",
			"mirror=%s endpoint=%s attempts=%d status=%d outcome=%s duration_ms=%d",
			mirror, endpoint, madeAttempts, status, outcome, time.Since(started).Milliseconds())
	}()
	if ctx.Err() != nil {
		outcome = contextOutcome(ctx)
		return ErrFetch
	}
	host := hostOf(target)
	requestCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		outcome = "invalid_request"
		logging.Debug(ctx, "upstream request invalid", "host", host, "err", err)
		return ErrFetch
	}
	req.Header.Set("user-agent", "XPost-Go/0.1")
	req.Header.Set("accept", "application/json")
	resp, retries, err := c.doWithRetry(requestCtx, req, attempts)
	madeAttempts = retries
	if err != nil {
		outcome = contextOutcome(requestCtx)
		logging.Debug(ctx, "upstream request failed", "host", host, "attempts", retries,
			"duration_ms", time.Since(started).Milliseconds(), "err", err)
		return err
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	logging.Debug(ctx, "upstream response", "host", host, "status", resp.StatusCode,
		"attempts", retries, "duration_ms", time.Since(started).Milliseconds())
	if resp.StatusCode == http.StatusNotFound {
		outcome = "not_found"
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		outcome = "http_error"
		return ErrFetch
	}
	if resp.Request != nil && resp.Request.URL != nil && !sameMirrorOrigin(req.URL, resp.Request.URL) {
		outcome = "redirect_rejected"
		return ErrFetch
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("content-type"), ";")[0]))
	if contentType != "" && !strings.Contains(contentType, "json") {
		outcome = "content_type"
		return ErrFetch
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMirrorJSONBytes+1))
	if err != nil {
		outcome = contextOutcome(requestCtx)
		if outcome == "request_failed" {
			outcome = "read_error"
		}
		logging.Debug(ctx, "upstream read failed", "host", host, "err", err)
		return ErrFetch
	}
	if len(body) > maxMirrorJSONBytes {
		outcome = "too_large"
		return ErrFetch
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	if err := decoder.Decode(result); err != nil {
		outcome = "decode_error"
		logging.Debug(ctx, "upstream decode failed", "host", host, "err", err)
		return ErrFetch
	}
	outcome = "ok"
	return nil
}

func contextOutcome(ctx context.Context) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case errors.Is(ctx.Err(), context.Canceled):
		return "canceled"
	default:
		return "request_failed"
	}
}

func recordUpstreamFailure(op metrics.UpstreamOp, ctx context.Context, err error) {
	reason := metrics.ReasonForError(ctx, err)
	if errors.Is(err, ErrNotFound) {
		reason = metrics.ReasonNotFound
	}
	metrics.IncUpstreamFailure(op, reason)
}

// doWithRetry retries transient failures once. Upstream mirrors return 5xx under
// load, and a single immediate retry turns most of those into successes; a 404
// or a 4xx is a real answer and is returned as-is. attempts counts the requests
// actually made, so the log shows whether the retry ran.
func (c *Client) doWithRetry(ctx context.Context, req *http.Request, counter *atomic.Int64) (*http.Response, int, error) {
	// Clone the configured client per request so every mirror call gets the
	// same-origin redirect cap regardless of what the base client configured.
	client := *c.cfg.HTTPClient
	client.CheckRedirect = mirrorRedirectPolicy
	var lastErr error
	attempts := 0
	for attempt := range 2 {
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
		attempts++
		if counter != nil {
			counter.Add(1)
		}
		resp, err := client.Do(current)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, attempts, ErrFetch
			}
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

// mirrorRedirectPolicy allows bounded redirects within the same origin as the
// request that started the chain. A hijacked mirror cannot bounce the request
// to another host and turn the proxy into a blind SSRF client.
func mirrorRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= maxMirrorRedirects {
		return http.ErrUseLastResponse
	}
	if req == nil || req.URL == nil || !sameMirrorOrigin(via[0].URL, req.URL) {
		return http.ErrUseLastResponse
	}
	return nil
}

func sameMirrorOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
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
