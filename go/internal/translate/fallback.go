package translate

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xpost/internal/dependency"
	"xpost/internal/logging"
	"xpost/internal/progress"
	"xpost/internal/provider"
	"xpost/internal/trace"
)

const (
	defaultProviderAttempts = 2
	defaultCooldown         = 60 * time.Second
	minRetryAfterCooldown   = 30 * time.Second
	maxRetryAfterCooldown   = 300 * time.Second
	retryBase               = 200 * time.Millisecond
	retryMax                = 500 * time.Millisecond
	retryJitter             = 100 * time.Millisecond
)

const (
	errClassNone            = "none"
	errClassTimeout         = "timeout"
	errClassCanceled        = "canceled"
	errClassNetwork         = "network"
	errClassRateLimited     = "rate_limited"
	errClassAuth            = "auth"
	errClassClient          = "client_error"
	errClassServer          = "server_error"
	errClassInvalidOutput   = "invalid_output"
	errClassInvalidResponse = "invalid_response"
	errClassOther           = "other"
	errClassDependencyLimit = "dependency_limit"
)

var failureClasses = []string{
	errClassTimeout,
	errClassCanceled,
	errClassNetwork,
	errClassRateLimited,
	errClassAuth,
	errClassClient,
	errClassServer,
	errClassInvalidOutput,
	errClassInvalidResponse,
	errClassOther,
	errClassDependencyLimit,
}

// ErrAllProvidersFailed marks a translation request where every provider in
// the configured fallback chain failed. Details are sanitized metadata only.
var ErrAllProvidersFailed = errors.New("all_providers_failed")

// AllProvidersFailedError carries a key-free summary of provider attempts.
type AllProvidersFailedError struct {
	Summary string
}

func (e *AllProvidersFailedError) Error() string {
	if e == nil || e.Summary == "" {
		return ErrAllProvidersFailed.Error()
	}
	return ErrAllProvidersFailed.Error() + ": " + e.Summary
}

func (e *AllProvidersFailedError) Unwrap() error { return ErrAllProvidersFailed }

const (
	validationCodeEmptyTranslation      = "empty_translation"
	validationCodePromptEcho            = "prompt_echo"
	validationCodeTooLong               = "translation_too_long"
	validationCodeNotChinese            = "not_chinese"
	validationCodeMissingURL            = "missing_url_placeholder"
	validationCodeDuplicateURL          = "duplicate_url_placeholder"
	validationCodeUnexpectedURL         = "unexpected_url_placeholder"
	validationCodeOutputTruncated       = "output_truncated"
	validationCodeInvalidTermAnnotation = "invalid_term_annotation"
)

type outputValidationError struct {
	reason string
	code   string
}

func (e *outputValidationError) Error() string { return e.reason }

// safeCode returns the fixed label used in logs and attempt summaries.
func (e *outputValidationError) safeCode() string {
	if e == nil {
		return "validation"
	}
	if e.code != "" {
		return e.code
	}
	switch e.reason {
	case "empty translation":
		return validationCodeEmptyTranslation
	case "prompt echo rejected":
		return validationCodePromptEcho
	case "translation too long":
		return validationCodeTooLong
	case "translation not in Chinese":
		return validationCodeNotChinese
	case "missing url placeholder":
		return validationCodeMissingURL
	case "invalid url placeholder":
		return validationCodeDuplicateURL
	case "unexpected url placeholder":
		return validationCodeUnexpectedURL
	case "translation truncated":
		return validationCodeOutputTruncated
	case "invalid term annotation":
		return validationCodeInvalidTermAnnotation
	default:
		return "validation"
	}
}

type invalidResponseError struct{}

func (e *invalidResponseError) Error() string { return "invalid translation response" }

type httpStatusError struct {
	status           int
	retryAfterHeader string
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("translate HTTP %d", e.status) }

// TranslationMetrics exposes bounded counters for translation provider
// attempts. FailureClasses uses only fixed error_class keys.
type TranslationMetrics struct {
	Attempts       uint64
	Successes      uint64
	Failures       uint64
	Fallbacks      uint64
	CooldownSkips  uint64
	RecoveryProbes uint64
	FailureClasses map[string]uint64
}

type translateMetrics struct {
	attempts       atomic.Uint64
	successes      atomic.Uint64
	failures       atomic.Uint64
	fallbacks      atomic.Uint64
	cooldownSkips  atomic.Uint64
	recoveryProbes atomic.Uint64

	mu             sync.Mutex
	failureByClass map[string]uint64
}

func (m *translateMetrics) recordFailureClass(class string) {
	if !isKnownFailureClass(class) {
		class = errClassOther
	}
	m.mu.Lock()
	if m.failureByClass == nil {
		m.failureByClass = make(map[string]uint64, len(failureClasses))
	}
	m.failureByClass[class]++
	m.mu.Unlock()
}

func (m *translateMetrics) snapshot() TranslationMetrics {
	m.mu.Lock()
	classes := make(map[string]uint64, len(m.failureByClass))
	for class, count := range m.failureByClass {
		classes[class] = count
	}
	m.mu.Unlock()
	return TranslationMetrics{
		Attempts:       m.attempts.Load(),
		Successes:      m.successes.Load(),
		Failures:       m.failures.Load(),
		Fallbacks:      m.fallbacks.Load(),
		CooldownSkips:  m.cooldownSkips.Load(),
		RecoveryProbes: m.recoveryProbes.Load(),
		FailureClasses: classes,
	}
}

func isKnownFailureClass(class string) bool {
	for _, known := range failureClasses {
		if class == known {
			return true
		}
	}
	return false
}

// FailureClasses returns the fixed, bounded label set used by metrics.
func FailureClasses() []string {
	return append([]string(nil), failureClasses...)
}

type chainCandidate struct {
	groupID          string
	groupName        string
	provider         provider.Provider
	providerRevision uint64
	chainIndex       int
	legacy           bool
}

type cooldownEntry struct {
	until    time.Time
	failures int
}

type providerEngine struct {
	t          *Translator
	mu         sync.Mutex
	revision   uint64
	cooldowns  map[string]cooldownEntry
	allCooling bool
	metrics    translateMetrics

	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
	jitter  func(time.Duration) time.Duration
	observe func(entry chainCandidate, ok bool, duration time.Duration, outcome, class string)
}

func newProviderEngine(t *Translator, revision uint64) *providerEngine {
	return &providerEngine{
		t:         t,
		revision:  revision,
		cooldowns: make(map[string]cooldownEntry),
		now:       time.Now,
		sleep:     sleepContext,
		jitter:    defaultJitter,
	}
}

func sleepContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func defaultJitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(max) + 1))
}

func (e *providerEngine) syncRevision(revision uint64) {
	e.mu.Lock()
	if revision > e.revision {
		e.revision = revision
		e.cooldowns = make(map[string]cooldownEntry)
	}
	e.mu.Unlock()
}

func (e *providerEngine) order(entries []chainCandidate) []chainCandidate {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	healthy := make([]chainCandidate, 0, len(entries))
	cooling := make([]chainCandidate, 0, len(entries))
	for _, entry := range entries {
		state, ok := e.cooldowns[entry.provider.ID]
		if ok && !now.Before(state.until) {
			delete(e.cooldowns, entry.provider.ID)
			ok = false
		}
		if ok {
			cooling = append(cooling, entry)
		} else {
			healthy = append(healthy, entry)
		}
	}
	if len(healthy) == 0 {
		// Every provider is cooling: make one bounded recovery probe in chain
		// order, avoiding a synchronized burst across the cooling set.
		e.allCooling = len(entries) > 0
		if len(entries) > 1 {
			return entries[:1]
		}
		return entries
	}
	e.allCooling = false
	if len(cooling) > 0 {
		e.metrics.cooldownSkips.Add(uint64(len(cooling)))
	}
	return append(healthy, cooling...)
}

func (e *providerEngine) recordSuccess(entry chainCandidate) {
	e.mu.Lock()
	if entry.providerRevision == e.revision {
		delete(e.cooldowns, entry.provider.ID)
	}
	e.mu.Unlock()
}

func (e *providerEngine) allProvidersCooling() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.allCooling
}

func (e *providerEngine) recordFailure(entry chainCandidate, class string, retryAfter time.Duration, hasRetryAfter bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if entry.providerRevision != e.revision {
		return
	}
	now := e.now()
	state := e.cooldowns[entry.provider.ID]
	state.failures++
	cooldown := defaultCooldown
	switch class {
	case errClassRateLimited:
		cooldown = clampRetryAfterCooldown(retryAfter, hasRetryAfter)
	case errClassAuth:
		cooldown = defaultCooldown
	default:
		// Consecutive provider failures cool down for the default window; a
		// successful attempt clears the state.
		cooldown = defaultCooldown
	}
	state.until = now.Add(cooldown)
	e.cooldowns[entry.provider.ID] = state
}

func (e *providerEngine) cooldownUntil(providerID string) (time.Time, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	state, ok := e.cooldowns[providerID]
	return state.until, ok
}

func clampRetryAfterCooldown(retryAfter time.Duration, hasRetryAfter bool) time.Duration {
	if !hasRetryAfter || retryAfter <= 0 {
		return defaultCooldown
	}
	if retryAfter < minRetryAfterCooldown {
		return minRetryAfterCooldown
	}
	if retryAfter > maxRetryAfterCooldown {
		return maxRetryAfterCooldown
	}
	return retryAfter
}

func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	wait := when.Sub(now)
	if wait < 0 {
		wait = 0
	}
	return wait, true
}

func (e *providerEngine) retryDelay(attempt int) time.Duration {
	base := retryBase
	if attempt >= 2 {
		base = retryMax
	}
	if e.jitter != nil {
		return base + e.jitter(retryJitter)
	}
	return base
}

type attemptFailure struct {
	class            string
	detail           string
	retryable        bool
	validation       bool
	retryAfterHeader string
}

func (e *providerEngine) classifyAttempt(parent context.Context, attemptErr, err error) attemptFailure {
	if parent.Err() != nil {
		return attemptFailure{class: errClassCanceled, detail: "canceled"}
	}
	if attemptErr != nil {
		if errors.Is(attemptErr, context.DeadlineExceeded) {
			return attemptFailure{class: errClassTimeout, detail: "timeout"}
		}
		return attemptFailure{class: errClassCanceled, detail: "canceled"}
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		class, retryable := classifyHTTPStatus(statusErr.status)
		return attemptFailure{
			class:            class,
			detail:           fmt.Sprintf("http_status=%d", statusErr.status),
			retryable:        retryable,
			retryAfterHeader: statusErr.retryAfterHeader,
		}
	}
	var validationErr *outputValidationError
	if errors.As(err, &validationErr) {
		return attemptFailure{
			class:      errClassInvalidOutput,
			detail:     "validation=" + validationErr.safeCode(),
			retryable:  true,
			validation: true,
		}
	}
	var invalidErr *invalidResponseError
	if errors.As(err, &invalidErr) {
		return attemptFailure{class: errClassInvalidResponse, detail: "invalid_response", retryable: true}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return attemptFailure{class: errClassTimeout, detail: "timeout"}
	}
	if errors.Is(err, context.Canceled) {
		return attemptFailure{class: errClassCanceled, detail: "canceled"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return attemptFailure{class: errClassTimeout, detail: "timeout"}
		}
		return attemptFailure{class: errClassNetwork, detail: "network", retryable: true}
	}
	return attemptFailure{class: errClassOther, detail: "other", retryable: true}
}

func classifyHTTPStatus(status int) (string, bool) {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return errClassAuth, false
	case status == http.StatusTooManyRequests:
		return errClassRateLimited, true
	case status == http.StatusRequestTimeout || status >= 500:
		return errClassServer, true
	case status >= 400:
		return errClassClient, false
	default:
		return errClassOther, false
	}
}

type providerRunSummary struct {
	groupID      string
	groupName    string
	providerID   string
	providerName string
	attempts     int
	lastClass    string
	lastDetail   string
}

func providerTimeout(p provider.Provider) time.Duration {
	if p.TimeoutMS > 0 {
		return time.Duration(p.TimeoutMS) * time.Millisecond
	}
	return time.Duration(provider.DefaultTimeoutMS) * time.Millisecond
}

func providerMaxAttempts(p provider.Provider) int {
	attempts := p.MaxAttempts
	if attempts <= 0 {
		attempts = defaultProviderAttempts
	}
	if attempts > provider.MaxAttempts {
		attempts = provider.MaxAttempts
	}
	return attempts
}

func (e *providerEngine) traceAttempt(ctx context.Context, entry chainCandidate, attempt, maxAttempts int,
	class, errorDetail string, duration time.Duration, outcome string, fallback bool, sanitize func(string) string) {
	selected := outcome == "success"
	unit, unitIndex, ok := UnitInfo(ctx)
	if !ok {
		unit, unitIndex = UnitStandalone, 0
	}
	detail := fmt.Sprintf("group_id=%s group_name=%q provider_id=%s provider_name=%q provider_revision=%d chain_index=%d attempt=%d max_attempts=%d error_class=%s error_detail=%s duration_ms=%d outcome=%s fallback=%t selected=%t unit=%s unit_code=%d unit_index=%d",
		entry.groupID, entry.groupName, entry.provider.ID, entry.provider.Name,
		entry.providerRevision, entry.chainIndex, attempt, maxAttempts, class, errorDetail, duration.Milliseconds(), outcome, fallback, selected, unit, UnitCode(unit), unitIndex)
	groupName := entry.groupName
	providerName := entry.provider.Name
	if sanitize != nil {
		detail = sanitize(detail)
		groupName = sanitize(groupName)
		providerName = sanitize(providerName)
		errorDetail = sanitize(errorDetail)
	}
	if e.observe != nil {
		e.observe(entry, outcome == "success", duration, outcome, class)
	}
	trace.Log(ctx, "translate", "%s", detail)
	if outcome == "success" {
		logging.Debug(ctx, "translate attempt", "group_id", entry.groupID, "group_name", groupName,
			"provider_id", entry.provider.ID, "provider_name", providerName, "provider_revision", entry.providerRevision,
			"chain_index", entry.chainIndex, "attempt", attempt,
			"error_class", class, "error_detail", errorDetail,
			"duration_ms", duration.Milliseconds(), "outcome", outcome, "fallback", fallback, "selected", selected,
			"unit", unit, "unit_code", UnitCode(unit), "unit_index", unitIndex)
		return
	}
	logging.Warn(ctx, "translate attempt failed", "group_id", entry.groupID, "group_name", groupName,
		"provider_id", entry.provider.ID, "provider_name", providerName, "provider_revision", entry.providerRevision,
		"chain_index", entry.chainIndex, "attempt", attempt,
		"error_class", class, "error_detail", errorDetail,
		"duration_ms", duration.Milliseconds(), "outcome", outcome, "fallback", fallback, "selected", selected,
		"unit", unit, "unit_code", UnitCode(unit), "unit_index", unitIndex)
}

func (e *providerEngine) tryProvider(ctx context.Context, entry chainCandidate, value string, fallback, hasNext bool,
	sanitize func(string) string) (string, providerRunSummary, error) {
	maxAttempts := providerMaxAttempts(entry.provider)
	summary := providerRunSummary{
		groupID: entry.groupID, groupName: entry.groupName,
		providerID: entry.provider.ID, providerName: entry.provider.Name,
	}
	explicit := false
	clearRetry := func() {}
	defer func() { clearRetry() }()
	var lastErr error
	var lastFailure attemptFailure
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", summary, err
		}
		release, gateErr := dependency.Provider.Acquire(ctx)
		if gateErr != nil {
			summary.lastClass = errClassDependencyLimit
			summary.lastDetail = "dependency_limit"
			trace.Log(ctx, "translate", "provider admission skipped dependency=%s outcome=skipped", dependency.Provider.String())
			logging.Warn(ctx, "translate provider admission skipped", "dependency", dependency.Provider.String(), "error_class", errClassDependencyLimit)
			return "", summary, gateErr
		}
		timeout := providerTimeout(entry.provider)
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < timeout {
				timeout = remaining
			}
		}
		if timeout <= 0 {
			release(0)
			return "", summary, context.DeadlineExceeded
		}
		e.metrics.attempts.Add(1)
		summary.attempts++
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		started := time.Now()
		output, err := e.t.chatProvider(attemptCtx, entry, value, explicit)
		status := 0
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) {
			status = statusErr.status
		}
		release(status)
		elapsed := time.Since(started)
		attemptErr := attemptCtx.Err()
		cancel()
		if err == nil {
			e.metrics.successes.Add(1)
			e.recordSuccess(entry)
			summary.lastClass = errClassNone
			summary.lastDetail = ""
			e.traceAttempt(ctx, entry, attempt, maxAttempts, errClassNone, "", elapsed, "success", fallback, sanitize)
			return output, summary, nil
		}
		if ctx.Err() != nil {
			class := errClassCanceled
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				class = errClassTimeout
			}
			e.metrics.failures.Add(1)
			e.metrics.recordFailureClass(class)
			summary.lastClass = class
			summary.lastDetail = class
			e.traceAttempt(ctx, entry, attempt, maxAttempts, class, class, elapsed, "canceled", fallback, sanitize)
			return "", summary, ctx.Err()
		}
		failure := e.classifyAttempt(ctx, attemptErr, err)
		lastErr = err
		lastFailure = failure
		e.metrics.failures.Add(1)
		e.metrics.recordFailureClass(failure.class)
		summary.lastClass = failure.class
		summary.lastDetail = failure.detail

		retryAfter, hasRetryAfter := parseRetryAfter(failure.retryAfterHeader, e.now())
		if failure.class == errClassRateLimited {
			e.recordFailure(entry, errClassRateLimited, retryAfter, hasRetryAfter)
		}
		retryable := failure.retryable
		if entry.legacy && !failure.validation {
			retryable = false
		}
		willRetry := retryable && attempt < maxAttempts
		var delay time.Duration
		if willRetry {
			if failure.class == errClassRateLimited {
				if hasRetryAfter && retryAfter > 0 {
					delay = retryAfter
				} else {
					delay = e.retryDelay(attempt)
				}
			} else if !entry.legacy {
				delay = e.retryDelay(attempt)
			}
			if !entry.legacy && delay > 0 {
				if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
					willRetry = false
				}
			}
		}
		if willRetry {
			clearRetry()
			clearRetry = progress.From(ctx).Begin(progress.Note{Kind: progress.NoteTranslateRetry, Attempt: attempt + 1, Max: maxAttempts})
			e.traceAttempt(ctx, entry, attempt, maxAttempts, failure.class, failure.detail, elapsed, "failure", fallback, sanitize)
			if delay > 0 {
				if sleepErr := e.sleep(ctx, delay); sleepErr != nil {
					summary.lastClass = errClassCanceled
					summary.lastDetail = "canceled"
					return "", summary, ctx.Err()
				}
			}
			if failure.validation {
				explicit = true
			}
			continue
		}
		fallbackField := fallback || hasNext
		e.traceAttempt(ctx, entry, attempt, maxAttempts, failure.class, failure.detail, elapsed, "failure", fallbackField, sanitize)
		if failure.class != errClassRateLimited && failure.class != errClassInvalidOutput && failure.class != errClassDependencyLimit {
			e.recordFailure(entry, failure.class, retryAfter, hasRetryAfter)
		}
		return "", summary, lastErr
	}
	class := lastFailure.class
	if class == "" {
		class = errClassOther
	}
	summary.lastClass = class
	if summary.lastDetail == "" {
		if lastFailure.detail != "" {
			summary.lastDetail = lastFailure.detail
		} else {
			summary.lastDetail = class
		}
	}
	return "", summary, lastErr
}

func (e *providerEngine) failedSummary(runs []providerRunSummary) string {
	if len(runs) == 0 {
		return "no enabled providers configured"
	}
	totalAttempts := 0
	parts := make([]string, 0, len(runs))
	for _, run := range runs {
		totalAttempts += run.attempts
		detail := run.lastDetail
		if detail == "" {
			detail = "none"
		}
		parts = append(parts, fmt.Sprintf("group=%s/%s provider=%s/%s attempts=%d error_class=%s error_detail=%s",
			run.groupID, run.groupName, run.providerID, run.providerName, run.attempts, run.lastClass, detail))
	}
	return fmt.Sprintf("providers=%d attempts=%d %s", len(runs), totalAttempts, strings.Join(parts, "; "))
}

func (e *providerEngine) translateSingle(ctx context.Context, value string) (string, error) {
	entries, sanitize, revision := e.t.resolveChain()
	e.syncRevision(revision)
	if len(entries) == 0 {
		return "", &AllProvidersFailedError{Summary: sanitize("no enabled providers configured")}
	}
	ordered := e.order(entries)
	if e.allProvidersCooling() && len(ordered) > 0 {
		e.metrics.recoveryProbes.Add(1)
		logging.Debug(ctx, "translate recovery probe", "provider_id", ordered[0].provider.ID, "provider_revision", ordered[0].providerRevision, "recovery_probe", true)
	}
	runs := make([]providerRunSummary, 0, len(ordered))
	for index, entry := range ordered {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		clearFallback := func() {}
		if index > 0 {
			e.metrics.fallbacks.Add(1)
			clearFallback = progress.From(ctx).Begin(progress.Note{Kind: progress.NoteTranslateFallback, Attempt: index + 1, Max: len(ordered)})
		}
		text, summary, err := e.tryProvider(ctx, entry, value, index > 0, index+1 < len(ordered), sanitize)
		clearFallback()
		runs = append(runs, summary)
		if err == nil {
			groupName, providerName := summary.groupName, summary.providerName
			if sanitize != nil {
				groupName, providerName = sanitize(groupName), sanitize(providerName)
			}
			unit, unitIndex, ok := UnitInfo(ctx)
			if !ok {
				unit, unitIndex = UnitStandalone, 0
			}
			trace.Log(ctx, "translate", "winner group_id=%s group_name=%q provider_id=%s provider_name=%q provider_revision=%d chain_index=%d attempts=%d selected=true unit=%s unit_code=%d unit_index=%d",
				summary.groupID, groupName, summary.providerID, providerName, entry.providerRevision, entry.chainIndex, summary.attempts, unit, UnitCode(unit), unitIndex)
			logging.Info(ctx, "translate winner", "group_id", summary.groupID, "group_name", groupName,
				"provider_id", summary.providerID, "provider_name", providerName, "provider_revision", entry.providerRevision,
				"chain_index", entry.chainIndex, "attempts", summary.attempts, "selected", true,
				"unit", unit, "unit_code", UnitCode(unit), "unit_index", unitIndex)
			return text, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
	summary := sanitize(e.failedSummary(runs))
	trace.Log(ctx, "translate", "outcome=all_providers_failed %s", summary)
	return "", &AllProvidersFailedError{Summary: summary}
}

func (e *providerEngine) metricsSnapshot() TranslationMetrics {
	return e.metrics.snapshot()
}

// buildProviderChain expands enabled groups in order, then enabled providers
// in each group's provider_ids order. A provider referenced by multiple groups
// is tried once at its first occurrence; disabled groups and providers are
// skipped.
func buildProviderChain(snap *provider.Snapshot) []chainCandidate {
	if snap == nil {
		return nil
	}
	providers := snap.Providers()
	byID := make(map[string]provider.Provider, len(providers))
	for _, p := range providers {
		byID[p.ID] = p
	}
	seen := make(map[string]bool)
	var chain []chainCandidate
	chainIndex := 0
	for _, group := range snap.Groups() {
		if !group.Enabled {
			continue
		}
		for _, id := range group.ProviderIDs {
			p, ok := byID[id]
			if !ok || !p.Enabled || seen[id] {
				continue
			}
			seen[id] = true
			chain = append(chain, chainCandidate{
				groupID: group.ID, groupName: group.Name, provider: p, chainIndex: chainIndex,
			})
			chainIndex++
		}
	}
	return chain
}

func legacyChainCandidate(cfg Config) chainCandidate {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	return chainCandidate{
		groupID: "legacy", groupName: "Default", chainIndex: 0, providerRevision: 0,
		legacy: true,
		provider: provider.Provider{
			ID: "legacy-translate", Name: "Legacy Translate", Enabled: true,
			BaseURL: cfg.Base, Model: cfg.Model, APIKey: cfg.Key,
			TimeoutMS: int(timeout / time.Millisecond), MaxAttempts: defaultProviderAttempts,
			Temperature: provider.DefaultTemperature,
		},
	}
}

func (t *Translator) resolveChain() ([]chainCandidate, func(string) string, uint64) {
	if t.fixedSnapshot != nil {
		snap := t.fixedSnapshot
		chain, sanitize, revision := buildProviderChain(snap), snap.Sanitize, snap.Revision()
		for i := range chain {
			chain[i].providerRevision = revision
		}
		return chain, sanitize, revision
	}
	if t.providers != nil {
		snap := t.providers.Snapshot()
		if snap == nil {
			return nil, func(value string) string { return value }, 0
		}
		chain, sanitize, revision := buildProviderChain(snap), snap.Sanitize, snap.Revision()
		for i := range chain {
			chain[i].providerRevision = revision
		}
		return chain, sanitize, revision
	}
	return []chainCandidate{t.legacy}, t.sanitizeLegacy, 0
}

func (t *Translator) sanitizeLegacy(value string) string {
	if t.cfg.Key == "" {
		return value
	}
	return strings.ReplaceAll(value, t.cfg.Key, "[REDACTED]")
}

// SortedFailureClasses is a deterministic help hook for metrics writers.
func SortedFailureClasses(metrics TranslationMetrics) []string {
	classes := make([]string, 0, len(metrics.FailureClasses))
	for class := range metrics.FailureClasses {
		classes = append(classes, class)
	}
	sort.Strings(classes)
	return classes
}
