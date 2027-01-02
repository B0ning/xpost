package service

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"xpost/internal/metrics"
	"xpost/internal/model"
	"xpost/internal/progress"
	"xpost/internal/trace"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

func parseOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, upstream.ErrNotFound), errors.Is(err, ErrNotFound):
		return "not_found"
	default:
		return "error"
	}
}

func budgetClass(ctx context.Context) string {
	if deadline, ok := ctx.Deadline(); ok {
		switch remaining := time.Until(deadline); {
		case remaining <= 0:
			return "exhausted"
		case remaining < time.Second:
			return "low"
		default:
			return "available"
		}
	}
	return "none"
}

func missOutcome(age time.Duration) string {
	if age > 0 {
		return "expired"
	}
	return "miss"
}

func cacheTrace(ctx context.Context, cache, outcome string, task, revision uint64, age time.Duration) {
	if trace.ID(ctx) != "" {
		trace.Log(ctx, "parse-cache", "cache=%s outcome=%s operation_id=%d revision=%d age_ms=%d budget=%s",
			cache, outcome, task, revision, age.Milliseconds(), budgetClass(ctx))
	}
}

func (s *Service) full(ctx context.Context, key fullKey) (*model.Tweet, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if s.syncTranslateRevision() {
			cacheTrace(ctx, "full", "stale", 0, s.translateRev.Load(), 0)
		}
		s.fullMu.Lock()
		revision := s.translateRev.Load()
		hit, age, ok := s.fullEntries.get(key, time.Now())
		if ok {
			s.fullMu.Unlock()
			outcome := "hit"
			if hit.partial {
				outcome = "partial_hit"
			}
			cacheTrace(ctx, "full", outcome, hit.task, revision, age)
			traceThread(ctx, hit.tweet, key.threadView, hit.partial, hit.task)
			return clone(hit.tweet), hit.partial, nil
		}
		call := s.fullFlight[key]
		if call != nil {
			s.fullMu.Unlock()
			cacheTrace(ctx, "full", "join", call.task, revision, 0)
		} else {
			opCtx, op := newOperation(ctx, s.cfg.FullBudget)
			call = &fullCall{operation: op, revision: revision}
			s.fullFlight[key] = call
			s.fullMu.Unlock()
			cacheTrace(ctx, "full", missOutcome(age), op.task, revision, age)
			go func() {
				defer op.cancel()
				started := time.Now()
				tweet, partial, err := s.buildThread(upstream.WithParseOperation(opCtx, op.task), key, true)
				if errors.Is(opCtx.Err(), context.Canceled) {
					tweet, partial, err = nil, false, context.Canceled
				}
				s.syncTranslateRevision()
				outcome := parseOutcome(err)
				if call.revision != s.translateRev.Load() {
					outcome = "stale"
				} else if partial {
					outcome = "partial"
				}
				trace.Log(opCtx, "full", "outcome=%s partial=%t operation_id=%d duration_ms=%d",
					outcome, partial, op.task, time.Since(started).Milliseconds())
				s.finishFull(key, call, tweet, partial, err)
			}()
		}
		if err := call.wait(ctx); err != nil {
			cacheTrace(ctx, "full", parseOutcome(err), call.task, revision, 0)
			return nil, false, err
		}
		if revision != s.translateRev.Load() {
			cacheTrace(ctx, "full", "stale", call.task, revision, 0)
			continue
		}
		outcome := parseOutcome(call.err)
		if call.partial {
			outcome = "partial"
		}
		cacheTrace(ctx, "full", outcome, call.task, revision, 0)
		traceThread(ctx, call.tweet, key.threadView, call.partial, call.task)
		return clone(call.tweet), call.partial, call.err
	}
}

func (s *Service) finishFull(key fullKey, call *fullCall, tweet *model.Tweet, partial bool, err error) {
	weight := len(key.id) + tweetBytes(tweet)
	s.fullMu.Lock()
	if s.fullFlight[key] == call {
		delete(s.fullFlight, key)
		if err == nil && s.translateRev.Load() == call.revision {
			ttl := s.cfg.FullTTL
			if partial {
				ttl = s.cfg.PartialTTL
			}
			s.fullEntries.put(key, cacheEntry{tweet: tweet, partial: partial, task: call.task}, weight, time.Now(), ttl)
		}
	}
	call.tweet, call.partial, call.err = tweet, partial, err
	close(call.done)
	s.fullMu.Unlock()
}

// Card returns base data plus the visible thread, without waiting on translation.
func (s *Service) Card(ctx context.Context, id string) (*model.Tweet, error) {
	return s.CardWithView(ctx, id, model.View{})
}

func (s *Service) CardWithView(ctx context.Context, id string, view model.View) (*model.Tweet, error) {
	key := fullKey{id: id, threadView: threadView{view.NoFather, view.NoSon}}
	tweet, partial, err := s.buildThread(ctx, key, false)
	traceThread(ctx, tweet, key.threadView, partial, 0)
	return clone(tweet), err
}

// buildThread owns one path and only borrows single-post Base snapshots. It
// never joins another root Full: two roots that reference one another cannot
// wait on each other's traversal or reuse each other's remaining depth.
func (s *Service) buildThread(ctx context.Context, key fullKey, translateNodes bool) (*model.Tweet, bool, error) {
	source, err := s.baseStatus(ctx, key.id)
	if err != nil {
		return nil, false, err
	}
	root := *source
	var partial atomic.Bool
	var wg sync.WaitGroup
	tracker := progress.From(ctx)
	enrich := func(node, base *model.Tweet, path []string, unit translate.Unit, unitIndex int) {
		if node.Article != nil && node.Article.ContentLimited {
			partial.Store(true)
		}
		if key.noSon {
			node.Quote, node.QuoteOmitted, node.QuoteUnavailable, node.QuoteCycle = nil, 0, false, false
			trace.Log(ctx, "parse-quotes", "outcome=skipped reason=view")
		} else if base.Quote != nil || base.QuoteUnavailable || base.QuoteOmitted > 0 {
			tracker.Advance(progress.StageContext)
			wg.Go(func() {
				if !s.enrichQuote(ctx, node, base, path) {
					partial.Store(true)
				}
				for quote := node.Quote; quote != nil; quote = quote.Quote {
					if quote.Article != nil && quote.Article.ContentLimited {
						partial.Store(true)
						break
					}
				}
				if translateNodes && !s.translateQuoteTree(ctx, node) {
					partial.Store(true)
				}
			})
		} else {
			trace.Log(ctx, "parse-quotes", "outcome=skipped reason=absent")
		}
		if translateNodes && s.cfg.Translator != nil && !node.Tombstone && translate.ShouldTranslate(node.Text, node.Lang) {
			tracker.AddUnits(1)
			wg.Go(func() {
				defer tracker.UnitDone()
				textCtx := translate.WithUnit(ctx, unit, unitIndex)
				text, err := s.cfg.Translator.Translate(textCtx, node.Text)
				if err != nil {
					node.TranslationFailed = true
					partial.Store(true)
					metrics.IncTranslateFailure(metrics.TranslateTweet, metrics.ReasonForError(ctx, err))
					trace.Log(ctx, "parse-translation", "part=post outcome=partial reason=%s", parseOutcome(err))
					return
				}
				node.Translation = text
				trace.Log(ctx, "translate", "main ok outcome=ok")
			})
		} else {
			reason := "no_translation_needed"
			switch {
			case !translateNodes:
				reason = "view"
			case s.cfg.Translator == nil:
				reason = "disabled"
			case node.Tombstone:
				reason = "tombstone"
			}
			trace.Log(ctx, "parse-translation", "part=post outcome=skipped reason=%s", reason)
		}
	}
	// Append-only: quote workers retain the immutable prefix of their path,
	// even as the parent traversal appends more nodes after that prefix.
	path := []string{root.ID}
	enrich(&root, source, path, translate.UnitMain, 0)
	depth := 0
	outcome, reason := "ok", "complete"
	if key.noFather {
		outcome, reason = "skipped", "view"
	} else if target := root.ReplyingTo; target != nil && target.ID != "" {
		tracker.Advance(progress.StageContext)
		cursor := &root
		for target != nil && target.ID != "" {
			if slices.Contains(path, target.ID) {
				outcome, reason = "skipped", "cycle"
				break
			}
			if depth == s.cfg.ParentDepth {
				outcome, reason = "skipped", "depth_limit"
				break
			}
			base, err := s.baseStatus(ctx, target.ID)
			if err != nil {
				partial.Store(true)
				outcome, reason = "partial", parseOutcome(err)
				break
			}
			node := *base
			cursor.Parent = &node
			depth++
			if node.Tombstone {
				outcome, reason = "ok", "tombstone"
				break
			}
			path = append(path, node.ID)
			enrich(&node, base, path, translate.UnitParent, depth)
			cursor, target = &node, node.ReplyingTo
		}
	} else {
		outcome, reason = "skipped", "absent"
	}
	trace.Log(ctx, "parse-parents", "outcome=%s reason=%s depth=%d", outcome, reason, depth)
	wg.Wait()
	return &root, partial.Load(), nil
}

func (s *Service) enrichQuote(ctx context.Context, node, source *model.Tweet, path []string) (complete bool) {
	var visited [model.MaxQuoteDepth]string
	cursor := node
	outcome, reason := "ok", "complete"
	depth, omitted := 0, 0
	defer func() {
		cursor.Quote = nil
		for tweet := node; tweet != nil; tweet = tweet.Quote {
			tweet.QuoteOmitted = omitted
		}
		trace.Log(ctx, "parse-quotes", "outcome=%s reason=%s depth=%d omitted=%d", outcome, reason, depth, omitted)
	}()
	complete = true
	for {
		current := source.Quote
		if current == nil && source.QuoteUnavailable {
			if depth < s.cfg.QuoteDepth {
				if raw, err := s.cfg.Upstream.FetchQuote(ctx, source.ID); err == nil {
					current = model.Normalize(raw)
				} else {
					outcome, reason, complete = "partial", parseOutcome(err), false
				}
			} else {
				outcome, reason, omitted = "skipped", "depth_limit", 1
			}
		}
		if current == nil {
			if source.QuoteOmitted > 0 {
				omitted = source.QuoteOmitted
				if complete {
					outcome, reason = "skipped", "depth_limit"
					if source.QuoteCycle {
						reason = "cycle"
					}
				}
			}
			return complete
		}
		if current.ID != "" && (slices.Contains(path, current.ID) || slices.Contains(visited[:depth], current.ID)) {
			if complete {
				outcome, reason = "skipped", "cycle"
			}
			omitted = 1
			return complete
		}
		if depth == s.cfg.QuoteDepth {
			if complete {
				outcome, reason = "skipped", "depth_limit"
			}
			omitted = 1 + current.QuoteOmitted
			return complete
		}
		base := current
		if !current.Tombstone {
			visited[depth] = current.ID
			fresh, err := s.baseStatus(ctx, current.ID)
			if err != nil {
				if complete {
					outcome, reason = "partial", parseOutcome(err)
				}
				complete = false
			} else {
				base = fresh
			}
		}
		quote := *base
		cursor.Quote, cursor = &quote, &quote
		depth++
		if quote.Tombstone {
			if complete {
				reason = "tombstone"
			}
			return complete
		}
		source = base
		if base.Quote == nil && !base.QuoteUnavailable && base.QuoteOmitted == 0 {
			// Keep an inline continuation when the standalone mirror supplied
			// richer content for this node but no further quote information.
			source = current
		}
	}
}

func (s *Service) translateQuoteTree(ctx context.Context, tweet *model.Tweet) bool {
	var wg sync.WaitGroup
	var failed atomic.Bool
	for cursor, depth := tweet.Quote, 1; cursor != nil && depth <= s.cfg.QuoteDepth; cursor, depth = cursor.Quote, depth+1 {
		if s.cfg.Translator == nil || cursor.Tombstone || !translate.ShouldTranslate(cursor.Text, cursor.Lang) {
			continue
		}
		node, quoteDepth := cursor, depth
		progress.From(ctx).AddUnits(1)
		wg.Go(func() {
			defer progress.From(ctx).UnitDone()
			textCtx := translate.WithUnit(ctx, translate.UnitQuote, quoteDepth)
			text, err := s.cfg.Translator.Translate(textCtx, node.Text)
			if err != nil {
				node.TranslationFailed = true
				failed.Store(true)
				metrics.IncTranslateFailure(metrics.TranslateQuote, metrics.ReasonForError(ctx, err))
				trace.Log(ctx, "translate", "quote failed depth=%d outcome=partial reason=%s", quoteDepth, parseOutcome(err))
				return
			}
			node.Translation = text
			trace.Log(ctx, "translate", "quote ok depth=%d outcome=ok", quoteDepth)
		})
	}
	wg.Wait()
	return !failed.Load()
}

func traceThread(ctx context.Context, tweet *model.Tweet, view threadView, partial bool, task uint64) {
	if tweet == nil || trace.ID(ctx) == "" {
		return
	}
	var parents, quotes, omitted, translated, failed, tombstones, limited int
	for node := tweet; node != nil; node = node.Parent {
		if node != tweet {
			parents++
		}
		omitted += node.QuoteOmitted
		for part := node; part != nil; part = part.Quote {
			if part != node {
				quotes++
			}
			if part.Translation != "" {
				translated++
			}
			if part.TranslationFailed {
				failed++
			}
			if part.Tombstone {
				tombstones++
			}
			if part.Article != nil && part.Article.ContentLimited {
				limited++
			}
		}
	}
	outcome := "ok"
	if partial {
		outcome = "partial"
	}
	trace.Log(ctx, "parse-content", "outcome=%s operation_id=%d parent_skipped=%t quote_skipped=%t parents=%d quotes=%d omitted=%d translated=%d translation_failed=%d tombstones=%d limited_articles=%d",
		outcome, task, view.noFather, view.noSon, parents, quotes, omitted, translated, failed, tombstones, limited)
	if tweet.Article != nil {
		reason := "body"
		switch {
		case tweet.Article.ContentLimited:
			outcome, reason = "partial", "content_limit"
		case len(tweet.Article.Body) == 0:
			outcome, reason = "skipped", "no_body"
		default:
			outcome = "ok"
		}
		trace.Log(ctx, "parse-article", "outcome=%s reason=%s blocks=%d title_runes=%d",
			outcome, reason, len(tweet.Article.Body), utf8.RuneCountInString(tweet.Article.Title))
	}
}
