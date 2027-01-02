package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"xpost/internal/dependency"
	"xpost/internal/metrics"
	"xpost/internal/model"
	"xpost/internal/progress"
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

var errRaceLost = errors.New("mirror race lost")

func (c *Client) FetchStatus(ctx context.Context, id string) (status map[string]any, err error) {
	id = strings.TrimSpace(id)
	if !allDigits(id) {
		return nil, ErrNotFound
	}
	started := time.Now()
	opCtx, cancelOp := context.WithTimeout(ctx, c.cfg.Budget)
	defer cancelOp()
	opCtx, op := withAttempts(opCtx)
	tasksCtx, cancelTasks := context.WithCancelCause(opCtx)
	defer cancelTasks(nil)
	var vxCh, fallbackCh chan fetchResult
	var vxStarted, fallbackStarted bool
	chosenMirror := "none"
	defer func() {
		trace.Log(opCtx, "upstream-status",
			"op=status outcome=%s mirror=%s attempts=%d hedged=%t fallback=%t duration_ms=%d operation_id=%d parent_operation_id=%d",
			upstreamOutcome(err), chosenMirror, op.attempts.Load(), vxStarted, fallbackStarted,
			time.Since(started).Milliseconds(), op.id, op.parent)
		recordUpstreamFailure(metrics.UpstreamStatus, err)
	}()
	if err := opCtx.Err(); err != nil {
		return nil, err
	}

	start := func(fetch func() (map[string]any, error)) chan fetchResult {
		ch := make(chan fetchResult, 1)
		go func() {
			status, err := fetch()
			ch <- fetchResult{status: status, err: err}
		}()
		return ch
	}
	primaryCh := start(func() (map[string]any, error) { return c.fetchFx(tasksCtx, c.cfg.FXBase, "fx", id) })
	hedge := time.NewTimer(c.cfg.VXFallback)
	defer hedge.Stop()
	hedgeC := hedge.C
	var fallbackError error
	clearSlow := func() {}
	defer func() { clearSlow() }()
	startVX := func(reason string) {
		if vxStarted {
			return
		}
		vxStarted = true
		if reason == "slow_primary" {
			clearSlow = progress.From(ctx).Begin(progress.Note{Kind: progress.NoteMirrorSlow})
		}
		trace.Log(opCtx, "upstream-hedge", "mirror=vx reason=%s elapsed_ms=%d operation_id=%d",
			reason, time.Since(started).Milliseconds(), op.id)
		vxCh = start(func() (map[string]any, error) { return c.fetchVX(tasksCtx, id) })
	}
	choose := func(mirror string, result fetchResult) (map[string]any, error) {
		if err := opCtx.Err(); err != nil {
			return nil, err
		}
		chosenMirror = mirror
		cancelTasks(errRaceLost)
		trace.Log(opCtx, "upstream-choice", "outcome=winner mirror=%s result=%s operation_id=%d",
			mirror, upstreamOutcome(result.err), op.id)
		return result.status, result.err
	}

	for {
		select {
		case <-opCtx.Done():
			return nil, opCtx.Err()
		case <-hedgeC:
			hedgeC = nil
			startVX("slow_primary")
		case result := <-primaryCh:
			primaryCh, hedgeC = nil, nil
			if result.err == nil || errors.Is(result.err, ErrNotFound) {
				return choose("fx", result)
			}
			if err := opCtx.Err(); err != nil {
				return nil, err
			}
			fallbackError = mergeFailure(fallbackError, result.err)
			fallbackStarted = true
			defer progress.From(ctx).Begin(progress.Note{Kind: progress.NoteMirrorFallback})()
			trace.Log(opCtx, "upstream-fallback", "mirror=fx-fallback reason=primary_error elapsed_ms=%d operation_id=%d",
				time.Since(started).Milliseconds(), op.id)
			fallbackCh = start(func() (map[string]any, error) { return c.fetchFx(tasksCtx, c.cfg.FXFallback, "fx-fallback", id) })
			startVX("primary_error")
		case result := <-vxCh:
			vxCh = nil
			if result.err == nil {
				return choose("vx", result)
			}
			fallbackError = mergeFailure(fallbackError, result.err)
		case result := <-fallbackCh:
			fallbackCh = nil
			if result.err == nil {
				return choose("fx-fallback", result)
			}
			fallbackError = mergeFailure(fallbackError, result.err)
		}
		if primaryCh == nil && vxCh == nil && fallbackCh == nil {
			if err := opCtx.Err(); err != nil {
				return nil, err
			}
			return nil, fallbackError
		}
	}
}

// FetchQuote recovers a quote that Fx reported without a usable id. It is
// separate from FetchStatus so a Base lookup never triggers hidden-quote work.
func (c *Client) FetchQuote(ctx context.Context, id string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Budget)
	defer cancel()
	ctx, op := withAttempts(ctx)
	status, err := c.fetchVX(ctx, id)
	if err == nil {
		if quote, ok := status["quote"].(map[string]any); ok {
			trace.Log(ctx, "upstream-choice", "outcome=winner mirror=vx result=quote operation_id=%d", op.id)
			return quote, nil
		}
		err = ErrNotFound
	}
	trace.Log(ctx, "upstream-quote", "outcome=%s operation_id=%d", upstreamOutcome(err), op.id)
	return nil, err
}

func (c *Client) ResolveArticleID(ctx context.Context, articleID string) (resolved string, err error) {
	articleID = strings.TrimSpace(articleID)
	if !allDigits(articleID) || len(articleID) < 5 {
		return "", ErrNotFound
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, c.cfg.ArticleBudget)
	defer cancel()
	ctx, op := withAttempts(ctx)
	winner := "none"
	checked := make(map[string]bool, maxArticleCandidates)
	defer func() {
		trace.Log(ctx, "upstream-article", "op=article outcome=%s mirror=%s candidates=%d duration_ms=%d operation_id=%d",
			upstreamOutcome(err), winner, len(checked), time.Since(started).Milliseconds(), op.id)
		recordUpstreamFailure(metrics.UpstreamArticle, err)
	}()
	var failure error
	verify := func(source, postID string) bool {
		if ctx.Err() != nil {
			return false
		}
		if checked[postID] {
			trace.Log(ctx, "article-candidate", "outcome=skipped reason=duplicate source=%s operation_id=%d", source, op.id)
			return false
		}
		if len(checked) == maxArticleCandidates {
			failure = mergeFailure(failure, ErrFetch)
			trace.Log(ctx, "article-candidate", "outcome=skipped reason=candidate_limit source=%s operation_id=%d", source, op.id)
			return false
		}
		checked[postID] = true
		ordinal := len(checked)
		trace.Log(ctx, "article-candidate", "outcome=start source=%s candidate=%d operation_id=%d remaining_ms=%d",
			source, ordinal, op.id, remainingMS(ctx))
		status, err := c.FetchStatus(ctx, postID)
		outcome := upstreamOutcome(err)
		if err == nil {
			if !model.IsTombstone(status) && articleIDOf(status) == articleID {
				outcome, winner = "verified", source
			} else {
				outcome = "not_carrier"
			}
		} else {
			failure = mergeFailure(failure, err)
		}
		trace.Log(ctx, "article-candidate", "outcome=%s source=%s candidate=%d operation_id=%d remaining_ms=%d",
			outcome, source, ordinal, op.id, remainingMS(ctx))
		return outcome == "verified"
	}
	for _, source := range []struct{ base, mirror string }{
		{c.cfg.FXBase, "fx"}, {c.cfg.FXFallback, "fx-fallback"},
	} {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		query := fmt.Sprintf("%s/2/search?q=%s&count=10", strings.TrimRight(source.base, "/"), url.QueryEscape(articleID))
		var payload map[string]any
		if err := c.getJSON(ctx, query, source.mirror, "search", "search", &payload); err != nil {
			failure = mergeFailure(failure, err)
			continue
		}
		results, ok := payload["results"].([]any)
		if !ok {
			failure = mergeFailure(failure, ErrFetch)
			trace.Log(ctx, "upstream-validation", "mirror=%s endpoint=search outcome=invalid_shape operation_id=%d", source.mirror, op.id)
			continue
		}
		if len(results) > 10 {
			failure = mergeFailure(failure, ErrFetch)
		}
		for _, raw := range results[:min(len(results), 10)] {
			item, _ := raw.(map[string]any)
			postID := asText(item["id"])
			// Search metadata and snippets only nominate candidates. The
			// fetched status must itself carry the requested article.
			if !allDigits(postID) || (articleIDOf(item) != articleID && !strings.Contains(asText(item["text"]), articleID)) {
				trace.Log(ctx, "article-candidate", "outcome=skipped reason=not_candidate source=%s operation_id=%d", source.mirror, op.id)
				continue
			}
			if verify(source.mirror, postID) {
				return postID, nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	page, err := c.fetchArticleMirror(ctx, articleID)
	if err == nil {
		for _, postID := range articlePostIDs(page) {
			if verify("article", postID) {
				return postID, nil
			}
		}
	} else {
		failure = mergeFailure(failure, err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if failure != nil {
		return "", failure
	}
	return "", ErrNotFound
}

// mergeFailure prefers a known timeout to an unspecified failure. A 404 from
// a secondary source does not erase a failure from another source.
func mergeFailure(previous, err error) error {
	switch {
	case err == nil || errors.Is(err, ErrNotFound):
		return previous
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	case previous == nil:
		return ErrFetch
	default:
		return previous
	}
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
			"mirror=article endpoint=article-search attempts=%d status=%d outcome=%s duration_ms=%d operation_id=%d",
			attempts, status, outcome, time.Since(started).Milliseconds(), attemptScope(ctx).id)
	}()
	base := strings.TrimSpace(c.cfg.ArticleMirror)
	if base == "" {
		outcome = "invalid_config"
		return "", ErrNotFound
	}
	parsedBase, err := url.Parse(base)
	if err != nil || parsedBase.Hostname() == "" {
		outcome = "invalid_config"
		return "", ErrFetch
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
	release, err := dependency.Mirror.Acquire(requestCtx)
	if err != nil {
		outcome = attemptOutcome(requestCtx, err)
		return "", err
	}
	defer func() { release(status) }()
	attempts = 1
	attempt := beginAttempt(requestCtx, "article", "article-search", "mirror", 1)
	resp, err := client.Do(req)
	if err != nil {
		err = requestError(requestCtx, err)
		outcome = attemptOutcome(requestCtx, err)
		attempt.finish(requestCtx, 0, outcome)
		return "", err
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	attempt.finish(requestCtx, status, httpOutcome(status))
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
	if err != nil {
		err = requestError(requestCtx, err)
		outcome = readOutcome(requestCtx, err)
		return "", err
	}
	if len(body) > articleMirrorBytes {
		outcome = "too_large"
		return "", ErrFetch
	}
	outcome = "ok"
	return string(body), nil
}

// articlePostIDs lists the post ids a mirror page links to, in page order and
// without duplicates: the same post often appears several times.
func articlePostIDs(page string) []string {
	var ids []string
	// Keep one extra unique candidate to distinguish exhaustion from a
	// verified negative. The links are only hints, never trusted identities.
	for len(ids) <= maxArticleCandidates {
		match := articleStatusPattern.FindStringSubmatchIndex(page)
		if match == nil {
			break
		}
		id := page[match[2]:match[3]]
		page = page[match[1]:]
		var duplicate bool
		for _, seen := range ids {
			duplicate = duplicate || id == seen
		}
		if !duplicate {
			ids = append(ids, strings.Clone(id))
		}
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

func (c *Client) fetchFx(ctx context.Context, base, mirror, id string) (map[string]any, error) {
	target := fmt.Sprintf("%s/2/status/%s", strings.TrimRight(base, "/"), url.PathEscape(id))
	var payload map[string]any
	if err := c.getJSON(ctx, target, mirror, "status", "fx-status", &payload); err != nil {
		return nil, err
	}
	status, _ := payload["status"].(map[string]any)
	if status == nil {
		status, _ = payload["tweet"].(map[string]any)
	}
	outcome := validateFX(status, id)
	trace.Log(ctx, "upstream-validation", "mirror=%s endpoint=status route=fx-status outcome=%s operation_id=%d",
		mirror, outcome, attemptScope(ctx).id)
	if outcome != "accepted" && outcome != "tombstone" {
		return nil, ErrFetch
	}
	return status, nil
}

func (c *Client) fetchVX(ctx context.Context, id string) (map[string]any, error) {
	var failure error
	for _, route := range []struct{ path, label string }{{"/i/status/", "vx-i"}, {"/2/status/", "vx-2"}} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target := strings.TrimRight(c.cfg.VXBase, "/") + route.path + url.PathEscape(id)
		var payload map[string]any
		if err := c.getJSON(ctx, target, "vx", "status", route.label, &payload); err != nil {
			failure = mergeFailure(failure, err)
			continue
		}
		outcome := validateVX(payload, id)
		trace.Log(ctx, "upstream-validation", "mirror=vx endpoint=status route=%s outcome=%s operation_id=%d",
			route.label, outcome, attemptScope(ctx).id)
		if outcome == "accepted" || outcome == "tombstone" {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return vxToStatus(payload), nil
		}
		failure = mergeFailure(failure, ErrFetch)
	}
	if failure != nil {
		return nil, failure
	}
	return nil, ErrNotFound
}

func validateFX(status map[string]any, id string) string {
	if len(status) == 0 {
		return "invalid_shape"
	}
	if asText(status["id"]) != id {
		return "identity_mismatch"
	}
	if model.IsTombstone(status) {
		return "tombstone"
	}
	author, _ := status["author"].(map[string]any)
	media, _ := status["media"].(map[string]any)
	article, _ := status["article"].(map[string]any)
	content, _ := article["content"].(map[string]any)
	blocks, _ := content["blocks"].([]any)
	quote, _ := status["quote"].(map[string]any)
	card, _ := status["card"].(map[string]any)
	if hasText(status["text"]) || hasText(author["screen_name"]) || hasText(author["name"]) || hasText(card["url"]) ||
		allDigits(asText(article["id"])) || hasText(article["title"]) || hasText(article["preview_text"]) ||
		hasText(article["previewText"]) || hasText(article["description"]) || len(blocks) > 0 || hasText(status["article"]) ||
		hasMedia(media["all"]) || hasMedia(media["photos"]) || hasMedia(media["videos"]) ||
		model.IsTombstone(quote) || allDigits(asText(quote["id"])) {
		return "accepted"
	}
	return "invalid_shape"
}

func validateVX(status map[string]any, id string) string {
	if len(status) == 0 {
		return "invalid_shape"
	}
	if asText(status["tweetID"]) != id {
		return "identity_mismatch"
	}
	if model.IsTombstone(status) {
		return "tombstone"
	}
	quote, _ := status["qrt"].(map[string]any)
	if hasText(status["text"]) || hasText(status["user_screen_name"]) || hasText(status["user_name"]) ||
		hasMedia(status["media_extended"]) || model.IsTombstone(quote) || allDigits(asText(quote["tweetID"])) {
		return "accepted"
	}
	return "invalid_shape"
}

func hasText(value any) bool {
	text, _ := value.(string)
	return strings.TrimSpace(text) != ""
}

func hasMedia(value any) bool {
	list, _ := value.([]any)
	for _, raw := range list {
		if item, _ := raw.(map[string]any); hasText(item["url"]) {
			return true
		}
	}
	return false
}

func (c *Client) getJSON(ctx context.Context, target, mirror, endpoint, route string, result *map[string]any) error {
	started := time.Now()
	outcome := "error"
	status, attempts := 0, 0
	defer func() {
		trace.Log(ctx, "upstream-request",
			"mirror=%s endpoint=%s attempts=%d status=%d outcome=%s duration_ms=%d route=%s operation_id=%d remaining_ms=%d",
			mirror, endpoint, attempts, status, outcome, time.Since(started).Milliseconds(), route, attemptScope(ctx).id, remainingMS(ctx))
	}()
	if err := ctx.Err(); err != nil {
		outcome = attemptOutcome(ctx, err)
		return err
	}
	requestCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		outcome = "invalid_request"
		return ErrFetch
	}
	req.Header.Set("user-agent", "XPost-Go/0.1")
	req.Header.Set("accept", "application/json")
	resp, count, err := c.doWithRetry(requestCtx, req, mirror, endpoint, route)
	attempts = count
	if err != nil {
		outcome = attemptOutcome(requestCtx, err)
		return err
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	if status == http.StatusNotFound {
		outcome = "not_found"
		return ErrNotFound
	}
	if status < 200 || status >= 300 {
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
		err = requestError(requestCtx, err)
		outcome = readOutcome(requestCtx, err)
		return err
	}
	if len(body) > maxMirrorJSONBytes {
		outcome = "too_large"
		return ErrFetch
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(result); err != nil || decoder.Decode(new(any)) != io.EOF {
		outcome = "decode_error"
		return ErrFetch
	}
	outcome = "ok"
	return nil
}

func requestError(ctx context.Context, err error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return context.DeadlineExceeded
	}
	return ErrFetch
}

func upstreamOutcome(err error) string {
	switch {
	case err == nil:
		return "hit"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

func recordUpstreamFailure(op metrics.UpstreamOp, err error) {
	if err == nil {
		return
	}
	reason := metrics.ReasonForError(nil, err)
	if errors.Is(err, ErrNotFound) {
		reason = metrics.ReasonNotFound
	}
	metrics.IncUpstreamFailure(op, reason)
}

// doWithRetry retries a transport error or 5xx once. Per-attempt events keep
// the actual retry ordinal rather than folding the first response into a count.
func (c *Client) doWithRetry(ctx context.Context, req *http.Request, mirror, endpoint, route string) (*http.Response, int, error) {
	client := *c.cfg.HTTPClient
	client.CheckRedirect = mirrorRedirectPolicy
	var lastErr error
	for index := range 2 {
		if index > 0 {
			defer progress.From(ctx).Begin(progress.Note{Kind: progress.NoteMirrorRetry, Attempt: index + 1, Max: 2})()
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return nil, index, ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, index, err
		}
		release, err := dependency.Mirror.Acquire(ctx)
		if err != nil {
			return nil, index, err
		}
		attempt := beginAttempt(ctx, mirror, endpoint, route, index+1)
		resp, err := client.Do(req)
		if err != nil {
			release(0)
			err = requestError(ctx, err)
			lastErr = mergeFailure(lastErr, err)
			attempt.finish(ctx, 0, attemptOutcome(ctx, err))
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return nil, index + 1, err
			}
			continue
		}
		attempt.finish(ctx, resp.StatusCode, httpOutcome(resp.StatusCode))
		if resp.StatusCode < 500 || index == 1 {
			status := resp.StatusCode
			resp.Body = &mirrorBody{ReadCloser: resp.Body, release: func() { release(status) }}
			return resp, index + 1, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		release(resp.StatusCode)
	}
	if err := ctx.Err(); err != nil {
		return nil, 2, err
	}
	return nil, 2, lastErr
}

type mirrorBody struct {
	io.ReadCloser
	release func()
}

func (b *mirrorBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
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

func vxToStatus(v map[string]any) map[string]any {
	return vxStatus(v, model.MaxQuoteDepth+1)
}

func vxStatus(v map[string]any, depth int) map[string]any {
	if model.IsTombstone(v) {
		return map[string]any{"id": asText(v["tweetID"]), "type": "tombstone"}
	}
	var quote map[string]any
	if qrt, _ := v["qrt"].(map[string]any); depth > 0 &&
		(model.IsTombstone(qrt) || allDigits(asText(qrt["tweetID"]))) {
		quote = vxStatus(qrt, depth-1)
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
