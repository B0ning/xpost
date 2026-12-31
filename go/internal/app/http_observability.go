package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xpost/internal/dependency"
	"xpost/internal/logging"
	"xpost/internal/model"
	"xpost/internal/service"
	"xpost/internal/trace"
	"xpost/internal/upstream"
	"xpost/internal/workctx"
)

const (
	requestIDHeader         = "X-Request-ID"
	traceIDHeader           = "X-Trace-ID"
	errorCodeHeader         = "X-Error-Code"
	traceContinuationHeader = "X-Trace-Continuation"
)

// observeHTTP wraps registered business routes, not health probes, assets or
// unmatched paths. Publish references before admission; only work that reaches
// a validated parse allocates an event window. Admin references stay in logs.
func (s *server) observeHTTP(stage, route string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		ctx := logging.WithRequestID(r.Context(), newHTTPID())
		if s.life != nil {
			ctx = workctx.WithLifetime(ctx, s.life.ctx)
		}
		requestStage := stage
		var traceID, continuationOutcome, continuationReason string
		if stage == "tweet" {
			query := r.URL.Query()
			requestStage = "parse_full"
			if query.Get("quick") == "1" {
				requestStage = "parse_quick"
			} else if r.Method == http.MethodGet {
				if values := r.Header.Values(traceContinuationHeader); len(values) == 1 {
					id, tweet, reason := httpContinuations.verify(values[0], strings.TrimSpace(query.Get("url")), started)
					if id != "" {
						traceID = id
						ctx = s.cfg.Traces.ToContext(ctx, id)
						ctx = context.WithValue(ctx, continuedTweetKey{}, tweet)
						continuationOutcome = "continued"
					} else {
						continuationOutcome = "rejected"
						continuationReason = reason
					}
				}
			}
		}
		if traceID == "" {
			traceID = trace.NewID()
			ctx = trace.WithID(ctx, traceID)
		}
		public := stage != "admin"
		if public {
			w.Header().Set(requestIDHeader, logging.RequestID(ctx))
			w.Header().Set(traceIDHeader, traceID)
		}
		parentTraceID, mediaLink := s.mediaParent(r, stage, started)
		rec := &statusRecorder{ResponseWriter: w, public: public, parentTraceID: parentTraceID, mediaLink: mediaLink,
			continuationOutcome: continuationOutcome, continuationReason: continuationReason}
		r = r.WithContext(ctx)
		returned := false
		defer func() {
			s.logHTTP(r, rec, requestStage, route, started, returned)
		}()
		next(rec, r)
		returned = true
	}
}

func newHTTPID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (s *server) logHTTP(r *http.Request, rec *statusRecorder, stage, route string, started time.Time, returned bool) {
	status, code := rec.status, rec.errorCode
	outcome, level := rec.outcome, slog.LevelInfo
	switch {
	case rec.media && rec.mediaDelivery.result == "canceled":
		outcome, code, level = "canceled", "REQUEST_CANCELED", slog.LevelWarn
	case rec.media && !returned && status >= 200 && status < 300 && rec.mediaDelivery.abortCode() != "":
		outcome, code, level = rec.mediaDelivery.result, rec.mediaDelivery.abortCode(), slog.LevelWarn
	case rec.media && returned && rec.mediaDelivery.result == "headers_only" && rec.mediaDelivery.attempts == 1:
		outcome, level = "responded", slog.LevelDebug
	case !returned:
		outcome, code, level = "delivery_unknown", "HANDLER_ABORTED", slog.LevelError
	case rec.writeFailed:
		outcome, code, level = "delivery_unknown", "RESPONSE_IO", slog.LevelWarn
	case status == 0 && r.Context().Err() != nil:
		outcome, code, level = "canceled", "REQUEST_CANCELED", slog.LevelWarn
	case status == http.StatusNotModified:
		outcome = "not_modified"
	case code == "TWEET_CANCELED" || code == "CARD_CANCELED" || outcome == "canceled":
		outcome, level = "canceled", slog.LevelWarn
	case status == http.StatusGatewayTimeout:
		outcome, level = "timeout", slog.LevelWarn
	case code == "BUSY" || status >= 400 && status < 500:
		outcome, level = "rejected", slog.LevelWarn
		if code != "TWEET_NOT_FOUND" && code != "CARD_NOT_FOUND" && !s.rejectionLogs.allow(time.Now(), status, code) {
			return
		}
	case status >= 500:
		outcome, level = "failed", slog.LevelWarn
	case outcome == "partial":
		code, level = "PARSE_PARTIAL", slog.LevelWarn
	case outcome == "":
		outcome = "responded"
		if status == 0 {
			status = http.StatusOK
		}
	}
	method := r.Method
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodOptions:
	default:
		method = "OTHER"
	}
	attrs := []slog.Attr{slog.String("path", route), slog.String("method", method), slog.Int("status", status), slog.String("build", s.cfg.Build)}
	if rec.media {
		media := rec.mediaDelivery
		result := media.result
		if result == "" || outcome == "delivery_unknown" {
			result = "delivery_unknown"
		}
		attrs = append(attrs, slog.String("media_result", result), slog.Bool("media_admitted", media.admitted),
			slog.Int("media_attempts", media.attempts), slog.Bool("media_fallback", media.fallback),
			slog.Int("upstream_status", media.upstreamStatus), slog.Int64("media_bytes", media.bytes))
	}
	if rec.continuationOutcome != "" {
		attrs = append(attrs, slog.String("continuation_outcome", rec.continuationOutcome))
		if rec.continuationReason != "" {
			attrs = append(attrs, slog.String("continuation_reason", rec.continuationReason))
		}
	}
	if rec.mediaLink != "" {
		attrs = append(attrs, slog.String("media_link", rec.mediaLink))
		if rec.parentTraceID != "" {
			attrs = append(attrs, slog.String("parent_trace_id", rec.parentTraceID))
		}
	}
	logging.Emit(r.Context(), level, "http request", logging.Event{
		Name: "http_request", Stage: stage, Outcome: outcome, ErrorCode: code, Duration: time.Since(started),
	}, attrs...)
}

// Take at most eight rejections per second in each fixed class. A flood of
// invalid input cannot consume the rate-limit or overload diagnostic budget.
// Other 5xx and partial results are never sampled here.
const rejectionsPerSecond = 8

type rejectionSampler struct {
	mu         sync.Mutex
	second     int64
	seen       [3]int
	suppressed atomic.Int64
}

func (s *rejectionSampler) allow(now time.Time, status int, code string) bool {
	bucket := 0
	switch {
	case status == http.StatusTooManyRequests:
		bucket = 1
	case code == "BUSY":
		bucket = 2
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if second := now.Unix(); second != s.second {
		s.second = second
		clear(s.seen[:])
	}
	if s.seen[bucket] == rejectionsPerSecond {
		s.suppressed.Add(1)
		return false
	}
	s.seen[bucket]++
	return true
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	public      bool
	errorCode   string
	outcome     string
	writeFailed bool
	media       bool
	mediaDelivery
	parentTraceID       string
	mediaLink           string
	continuationOutcome string
	continuationReason  string
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(status int) {
	if r.status != 0 {
		return
	}
	if status >= 200 || status == http.StatusSwitchingProtocols {
		r.status = status
		if status >= 400 {
			if r.errorCode == "" {
				r.errorCode = statusErrorCode(status)
			}
			if r.public {
				r.Header().Set(errorCodeHeader, r.errorCode)
				r.Header().Del(traceContinuationHeader)
				r.Header().Del(mediaTraceHeader)
			}
		}
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.writeFailed = r.writeFailed || err != nil || n < len(p)
	return n, err
}

func (r *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	n, err := io.Copy(r.ResponseWriter, src)
	if n > 0 && r.status == 0 {
		r.status = http.StatusOK
	}
	r.writeFailed = r.writeFailed || err != nil
	return n, err
}

func statusErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "BAD_REQUEST"
	case http.StatusUnauthorized:
		return "UNAUTHORIZED"
	case http.StatusForbidden:
		return "FORBIDDEN"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusMethodNotAllowed:
		return "METHOD_NOT_ALLOWED"
	case http.StatusTooManyRequests:
		return "RATE_LIMITED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "UPSTREAM_TIMEOUT"
	default:
		if status >= 500 {
			return "SERVER_ERROR"
		}
		return "REQUEST_REJECTED"
	}
}

func markHTTPError(w http.ResponseWriter, code string) {
	if r, ok := w.(*statusRecorder); ok {
		r.errorCode = code
	}
}

func markHTTPOutcome(w http.ResponseWriter, outcome string) {
	if r, ok := w.(*statusRecorder); ok {
		r.outcome = outcome
	}
}

func (s *server) queueBackgroundFull(parent context.Context, id string, view model.View) {
	op, outcome, code := s.warming.reserve(id)
	if outcome != "" {
		if op != "" {
			parent = logging.WithOperationID(parent, op)
		}
		s.skipBackgroundFull(parent, outcome, code)
		return
	}
	accepted := s.RunBackground(parent, func(work context.Context) {
		defer s.warming.release(id)
		ctx, cancel := workctx.WithTimeout(work, backgroundFullTimeout)
		defer cancel()
		ctx = logging.WithOperationID(dependency.Background(ctx), op)
		started := time.Now()
		_, partial, err := s.cfg.Tweets.FullWithView(ctx, id, view)
		outcome, code, level := "ok", "", slog.LevelDebug
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			outcome, code, level = "timeout", "TWEET_TIMEOUT", slog.LevelWarn
		case errors.Is(err, context.Canceled):
			outcome, code, level = "canceled", "TWEET_CANCELED", slog.LevelWarn
		case errors.Is(err, service.ErrNotFound), errors.Is(err, upstream.ErrNotFound):
			outcome, code, level = "not_found", "TWEET_NOT_FOUND", slog.LevelWarn
		case err != nil:
			outcome, code, level = "failed", "TWEET_FAILED", slog.LevelWarn
		case partial:
			outcome, code, level = "partial", "PARSE_PARTIAL", slog.LevelWarn
		}
		elapsed := time.Since(started)
		trace.Log(ctx, "background-full", "outcome=%s duration_ms=%d", outcome, elapsed.Milliseconds())
		logging.Emit(ctx, level, "background full finished", logging.Event{
			Name: "parse_enrichment", Stage: "background_full", Outcome: outcome, ErrorCode: code, Duration: elapsed,
		}, slog.String("trace_retention", trace.Retention(ctx)))
	})
	if !accepted {
		s.warming.release(id)
		s.skipBackgroundFull(parent, "skipped", "SHUTTING_DOWN")
	}
}
