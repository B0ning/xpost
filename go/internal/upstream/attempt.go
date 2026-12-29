package upstream

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"xpost/internal/trace"
)

type attemptsKey struct{}
type parseOperationKey struct{}

type attempts struct {
	id, parent, parse uint64
	attempts          atomic.Int64
}

var attemptSequence atomic.Uint64

// WithParseOperation links low-cardinality upstream events to a process-local
// service flight. It never carries the initiating caller's report number.
func WithParseOperation(ctx context.Context, operationID uint64) context.Context {
	return context.WithValue(ctx, parseOperationKey{}, operationID)
}

func withAttempts(ctx context.Context) (context.Context, *attempts) {
	op := &attempts{id: attemptSequence.Add(1)}
	if parent, ok := ctx.Value(attemptsKey{}).(*attempts); ok {
		op.parent = parent.id
	}
	op.parse, _ = ctx.Value(parseOperationKey{}).(uint64)
	return context.WithValue(ctx, attemptsKey{}, op), op
}

func attemptScope(ctx context.Context) *attempts {
	return ctx.Value(attemptsKey{}).(*attempts)
}

type upstreamAttempt struct {
	op                      *attempts
	mirror, endpoint, route string
	ordinal                 int64
	retry                   int
}

func beginAttempt(ctx context.Context, mirror, endpoint, route string, retry int) upstreamAttempt {
	op := attemptScope(ctx)
	a := upstreamAttempt{op: op, mirror: mirror, endpoint: endpoint, route: route, ordinal: op.attempts.Add(1), retry: retry}
	a.log(ctx, "start", 0, "sent")
	return a
}

func (a upstreamAttempt) finish(ctx context.Context, status int, outcome string) {
	a.log(ctx, "finish", status, outcome)
}

func (a upstreamAttempt) log(ctx context.Context, phase string, status int, outcome string) {
	if trace.ID(ctx) == "" {
		return
	}
	trace.Log(ctx, "upstream-attempt", "phase=%s mirror=%s endpoint=%s route=%s attempt=%d retry=%d status=%d outcome=%s remaining_ms=%d operation_id=%d parent_operation_id=%d service_operation_id=%d",
		phase, a.mirror, a.endpoint, a.route, a.ordinal, a.retry, status, outcome, remainingMS(ctx), a.op.id, a.op.parent, a.op.parse)
}

func remainingMS(ctx context.Context) int64 {
	if deadline, ok := ctx.Deadline(); ok {
		return max(0, time.Until(deadline).Milliseconds())
	}
	return -1
}

func attemptOutcome(ctx context.Context, err error) string {
	if errors.Is(context.Cause(ctx), errRaceLost) {
		return "race_lost"
	}
	return upstreamOutcome(err)
}

func readOutcome(ctx context.Context, err error) string {
	if outcome := attemptOutcome(ctx, err); outcome != "error" {
		return outcome
	}
	return "read_error"
}

func httpOutcome(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "ok"
	case status == http.StatusNotFound:
		return "not_found"
	case status >= 500:
		return "server_error"
	default:
		return "http_error"
	}
}
