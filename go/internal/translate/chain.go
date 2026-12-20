package translate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"xpost/internal/provider"
)

// ChainTestAttempt is one provider attempt made by TestChain. ErrorClass is
// the bounded #25 classification; Category maps it to the admin API's
// user-facing categories. Neither contains keys, URLs, bodies or source text.
type ChainTestAttempt struct {
	GroupID      string
	GroupName    string
	ProviderID   string
	ProviderName string
	OK           bool
	LatencyMS    int64
	ErrorClass   string
	Category     string
}

// ChainTestResult is the sanitized result of one end-to-end chain test.
type ChainTestResult struct {
	OK           bool
	GroupID      string
	GroupName    string
	ProviderID   string
	ProviderName string
	Output       string
	LatencyMS    int64
	ErrorClass   string
	Category     string
	Code         string
	Attempts     []ChainTestAttempt
}

func chainTestCategory(class string) string {
	switch class {
	case errClassNone, "ok":
		return "ok"
	case errClassAuth:
		return "auth"
	case errClassRateLimited:
		return "rate_limited"
	case errClassTimeout:
		return "timeout"
	case errClassCanceled:
		return "canceled"
	case errClassNetwork:
		return "network"
	case errClassInvalidOutput, errClassInvalidResponse:
		return "invalid_response"
	case errClassClient, errClassServer:
		return "http_error"
	default:
		return "error"
	}
}

// TestChain runs one translation through the provider snapshot using the same
// group expansion, retry, timeout and attempt classification rules as the
// production fallback engine. It creates an isolated temporary engine, so it
// never populates the production translation cache or cooldown state.
func TestChain(ctx context.Context, snapshot *provider.Snapshot, text string) (ChainTestResult, error) {
	value := strings.TrimSpace(text)
	if snapshot == nil || value == "" {
		return ChainTestResult{
			OK: false, ErrorClass: "config", Category: "error", Code: "CHAIN_TEST_FAILED",
			Attempts: []ChainTestAttempt{},
		}, nil
	}
	if err := ctx.Err(); err != nil {
		return ChainTestResult{}, err
	}
	t := &Translator{
		cfg: Config{}, cache: make(map[string]string), pending: make(map[string]*call),
		fixedSnapshot: snapshot,
	}
	t.revision = snapshot.Revision()
	t.engine = newProviderEngine(t, t.revision)

	var mu sync.Mutex
	attempts := make([]ChainTestAttempt, 0)
	var winner chainCandidate
	t.engine.observe = func(entry chainCandidate, ok bool, duration time.Duration, _, class string) {
		latency := duration.Milliseconds()
		if latency < 0 {
			latency = 0
		}
		attempt := ChainTestAttempt{
			GroupID: snapshot.Sanitize(entry.groupID), GroupName: snapshot.Sanitize(entry.groupName),
			ProviderID: snapshot.Sanitize(entry.provider.ID), ProviderName: snapshot.Sanitize(entry.provider.Name),
			OK: ok, LatencyMS: latency, Category: chainTestCategory(class),
		}
		if !ok {
			attempt.ErrorClass = class
		}
		mu.Lock()
		attempts = append(attempts, attempt)
		if ok {
			winner = entry
		}
		mu.Unlock()
	}

	started := time.Now()
	output, err := t.engine.translate(ctx, value)
	elapsed := time.Since(started).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ChainTestResult{}, ctxErr
	}
	mu.Lock()
	copied := append([]ChainTestAttempt(nil), attempts...)
	winnerCopy := winner
	mu.Unlock()

	if err == nil {
		return ChainTestResult{
			OK: true, GroupID: snapshot.Sanitize(winnerCopy.groupID), GroupName: snapshot.Sanitize(winnerCopy.groupName),
			ProviderID: snapshot.Sanitize(winnerCopy.provider.ID), ProviderName: snapshot.Sanitize(winnerCopy.provider.Name),
			Output: snapshot.Sanitize(output), LatencyMS: elapsed,
			Category: "ok", Code: "OK", Attempts: copied,
		}, nil
	}
	result := ChainTestResult{
		OK: false, LatencyMS: elapsed, Category: "error", Code: "CHAIN_TEST_FAILED",
		Attempts: copied,
	}
	if errors.Is(err, ErrAllProvidersFailed) {
		result.ErrorClass = "all_providers_failed"
	} else {
		result.ErrorClass = "error"
	}
	return result, nil
}
