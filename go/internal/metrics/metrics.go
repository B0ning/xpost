// Package metrics holds process-wide, bounded counters that originate outside
// the HTTP layer. Labels are fixed enums so a pathological request can never
// create unbounded series; the app's /metrics handler renders them as
// Prometheus text.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
)

type UpstreamOp int

const (
	UpstreamStatus UpstreamOp = iota
	UpstreamArticle
)

type FailureReason int

const (
	ReasonNotFound FailureReason = iota
	ReasonTimeout
	ReasonCanceled
	ReasonError
)

type TranslateStage int

const (
	TranslateTweet TranslateStage = iota
	TranslateQuote
	TranslateArticle
)

var (
	upstreamOpNames = [...]string{"status", "article"}
	reasonNames     = [...]string{"not_found", "timeout", "canceled", "error"}
	translateStages = [...]string{"tweet", "quote", "article"}

	upstreamFailures  [len(upstreamOpNames)][len(reasonNames)]atomic.Int64
	translateFailures [len(translateStages)][len(reasonNames)]atomic.Int64
)

// ReasonForError classifies a failed operation without retaining its message.
func ReasonForError(ctx context.Context, err error) FailureReason {
	if errors.Is(err, context.DeadlineExceeded) ||
		(ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return ReasonTimeout
	}
	if errors.Is(err, context.Canceled) ||
		(ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return ReasonCanceled
	}
	return ReasonError
}

func IncUpstreamFailure(op UpstreamOp, reason FailureReason) {
	if op < 0 || int(op) >= len(upstreamOpNames) || reason < 0 || int(reason) >= len(reasonNames) {
		return
	}
	upstreamFailures[op][reason].Add(1)
}

func IncTranslateFailure(stage TranslateStage, reason FailureReason) {
	if stage < 0 || int(stage) >= len(translateStages) || reason < 0 || int(reason) >= len(reasonNames) {
		return
	}
	translateFailures[stage][reason].Add(1)
}

func UpstreamFailureCount(op UpstreamOp, reason FailureReason) int64 {
	if op < 0 || int(op) >= len(upstreamOpNames) || reason < 0 || int(reason) >= len(reasonNames) {
		return 0
	}
	return upstreamFailures[op][reason].Load()
}

func TranslateFailureCount(stage TranslateStage, reason FailureReason) int64 {
	if stage < 0 || int(stage) >= len(translateStages) || reason < 0 || int(reason) >= len(reasonNames) {
		return 0
	}
	return translateFailures[stage][reason].Load()
}

// WritePrometheus renders every bounded label combination, including zeros, so
// dashboards and alerts can query a series before its first failure.
func WritePrometheus(w io.Writer) {
	fmt.Fprintln(w, "# HELP xpost_upstream_failures_total Upstream fetch operations that failed.")
	fmt.Fprintln(w, "# TYPE xpost_upstream_failures_total counter")
	for op, opName := range upstreamOpNames {
		for reason, reasonName := range reasonNames {
			fmt.Fprintf(w, "xpost_upstream_failures_total{op=%q,reason=%q} %d\n",
				opName, reasonName, upstreamFailures[op][reason].Load())
		}
	}
	fmt.Fprintln(w, "# HELP xpost_translate_failures_total Translation calls that failed.")
	fmt.Fprintln(w, "# TYPE xpost_translate_failures_total counter")
	for stage, stageName := range translateStages {
		for reason, reasonName := range reasonNames {
			fmt.Fprintf(w, "xpost_translate_failures_total{stage=%q,reason=%q} %d\n",
				stageName, reasonName, translateFailures[stage][reason].Load())
		}
	}
}
