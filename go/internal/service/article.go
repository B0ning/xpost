package service

import (
	"context"
	"encoding/binary"
	"hash/fnv"
	"io"
	"strings"
	"sync"
	"time"

	"xpost/internal/metrics"
	"xpost/internal/model"
	"xpost/internal/progress"
	"xpost/internal/trace"
	"xpost/internal/translate"
)

const articleWorkers = 3

type articleTranslateKey struct {
	id  string
	sig uint64
	ptr *model.Article
}

type articleTranslation struct {
	blocks         []model.ArticleBlock
	title, preview string
	needed, done   int
	limited        bool
	task           uint64
}

func (r articleTranslation) state() model.ArticleTranslationState {
	switch {
	case r.needed == r.done && !r.limited:
		return model.ArticleTranslationComplete
	case r.done > 0 || r.limited:
		return model.ArticleTranslationPartial
	default:
		return model.ArticleTranslationUnavailable
	}
}

type articleTranslateCall struct {
	operation
	result articleTranslation // guarded by Service.translateMu, including snapshots during work
}

type articleJob struct {
	index int
	text  string
}

const (
	articleTitleJob   = -2
	articlePreviewJob = -1
)

// TranslateArticle translates the title, available body, or summary when the
// body is absent. Concurrent callers can share the work even across Base copies.
func (s *Service) TranslateArticle(ctx context.Context, article *model.Article) {
	s.TranslateArticleWithin(ctx, article, 0)
}

// TranslateArticleWithin returns completed slots at the caller's deadline.
// The first caller's explicit budget bounds the flight; other callers may
// stop waiting without stopping a flight they joined.
func (s *Service) TranslateArticleWithin(ctx context.Context, article *model.Article, budget time.Duration) {
	if article == nil {
		return
	}
	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	key := articleTranslateKeyFor(article)
	for {
		if s.syncTranslateRevision() {
			cacheTrace(ctx, "article-translation", "stale", 0, s.translateRev.Load(), 0)
		}
		s.translateMu.Lock()
		revision := s.translateRev.Load()
		if article.TranslationRevision == revision && article.TranslationState == model.ArticleTranslationComplete {
			s.translateMu.Unlock()
			return
		}
		if key.ptr == nil {
			if result, age, ok := s.translateResults.get(key, time.Now()); ok {
				applyArticleTranslation(article, result, revision)
				s.translateMu.Unlock()
				cacheTrace(ctx, "article-translation", "hit", result.task, revision, age)
				return
			}
		}
		call := s.translateCalls[key]
		if call != nil {
			s.translateMu.Unlock()
			cacheTrace(ctx, "article-translation", "join", call.task, revision, 0)
		} else {
			result, jobs := articleWork(article)
			if ctx.Err() != nil || len(jobs) == 0 || s.cfg.Translator == nil {
				applyArticleTranslation(article, result, revision)
				s.translateMu.Unlock()
				if s.cfg.Translator == nil && len(jobs) > 0 {
					trace.Log(ctx, "parse-article-translation", "outcome=%s reason=disabled requested=%d", result.state(), result.needed)
				} else {
					logArticleWork(ctx, result, ctx.Err(), 0)
				}
				return
			}
			operationBudget := s.cfg.FullBudget
			if budget > 0 {
				deadline, _ := ctx.Deadline()
				operationBudget = time.Until(deadline)
			}
			opCtx, op := newOperation(ctx, operationBudget)
			result.task = op.task
			call = &articleTranslateCall{operation: op, result: result}
			s.translateCalls[key] = call
			s.translateMu.Unlock()
			cacheTrace(ctx, "article-translation", "miss", op.task, revision, 0)
			go s.runArticleTranslation(opCtx, key, call, jobs)
		}

		waitErr := call.wait(ctx)
		s.translateMu.Lock()
		if revision != s.translateRev.Load() {
			s.translateMu.Unlock()
			cacheTrace(ctx, "article-translation", "stale", call.task, revision, 0)
			continue
		}
		result := call.result
		// Another caller may have completed the same object while this one
		// was waiting. Never overwrite a complete result with a snapshot.
		if article.TranslationRevision != revision || article.TranslationState != model.ArticleTranslationComplete {
			applyArticleTranslation(article, result, revision)
		}
		s.translateMu.Unlock()
		if waitErr != nil {
			logArticleWork(ctx, result, waitErr, call.task)
		}
		outcome := string(result.state())
		if waitErr != nil {
			outcome = parseOutcome(waitErr)
		}
		cacheTrace(ctx, "article-translation", outcome, call.task, revision, 0)
		return
	}
}

func (s *Service) runArticleTranslation(ctx context.Context, key articleTranslateKey, call *articleTranslateCall, jobs []articleJob) {
	defer call.cancel()
	// A bounded slice is the queue: one worker owns each index and workers
	// stride over the slice. There is no goroutine per paragraph or blocked
	// dispatcher waiting to hand off work after the revision is canceled.
	var workers sync.WaitGroup
	count := min(articleWorkers, len(jobs))
	tracker := progress.From(ctx)
	tracker.AddUnits(len(jobs))
	for worker := range count {
		workers.Go(func() {
			for i := worker; i < len(jobs) && ctx.Err() == nil; i += count {
				s.syncTranslateRevision()
				if ctx.Err() != nil {
					return
				}
				job := jobs[i]
				textCtx := translate.WithUnit(ctx, translate.UnitArticle, job.index)
				output, err := s.cfg.Translator.Translate(textCtx, job.text)
				tracker.UnitDone()
				if ctx.Err() != nil {
					return
				}
				if err != nil || strings.TrimSpace(output) == "" {
					metrics.IncTranslateFailure(metrics.TranslateArticle, metrics.ReasonForError(ctx, err))
					continue
				}
				s.translateMu.Lock()
				switch job.index {
				case articleTitleJob:
					call.result.title = output
				case articlePreviewJob:
					call.result.preview = output
				default:
					call.result.blocks[job.index].Text = output
				}
				call.result.done++
				s.translateMu.Unlock()
			}
		})
	}
	workers.Wait()
	s.syncTranslateRevision()
	result := call.result
	logArticleWork(ctx, result, ctx.Err(), call.task)
	s.translateMu.Lock()
	if s.translateCalls[key] == call {
		delete(s.translateCalls, key)
		if key.ptr == nil && result.state() == model.ArticleTranslationComplete && ctx.Err() == nil {
			weight := len(key.id) + len(result.title) + len(result.preview) + blockBytes(result.blocks)
			s.translateResults.put(key, result, weight, time.Now(), 0)
		}
	}
	close(call.done)
	s.translateMu.Unlock()
}

func logArticleWork(ctx context.Context, result articleTranslation, err error, task uint64) {
	reason := "complete"
	switch {
	case result.limited:
		reason = "content_limit"
	case err != nil:
		reason = parseOutcome(err)
	case result.done < result.needed:
		reason = "translation_failed"
	case result.needed == 0:
		reason = "no_translation_needed"
	}
	trace.Log(ctx, "parse-article-translation", "outcome=%s reason=%s operation_id=%d blocks=%d requested=%d completed=%d",
		result.state(), reason, task, len(result.blocks), result.needed, result.done)
}

func articleTranslateKeyFor(article *model.Article) articleTranslateKey {
	id := strings.TrimSpace(article.ID)
	if id == "" {
		return articleTranslateKey{ptr: article}
	}
	h := fnv.New64a()
	writeCount := func(count int) {
		var length [8]byte
		binary.LittleEndian.PutUint64(length[:], uint64(count))
		_, _ = h.Write(length[:])
	}
	write := func(text string) {
		writeCount(len(text))
		_, _ = io.WriteString(h, text[:min(len(text), 4*model.MaxArticleBlockRunes)])
	}
	writeCount(len(article.Body))
	write(article.Title)
	if article.ContentLimited {
		write("limited")
	} else {
		write("complete")
	}
	if len(article.Body) == 0 {
		write(article.PreviewText)
	}
	for _, block := range article.Body[:min(len(article.Body), model.MaxArticleBlocks)] {
		write(block.Type)
		write(block.Text)
	}
	return articleTranslateKey{id: id, sig: h.Sum64()}
}

func articleWork(article *model.Article) (articleTranslation, []articleJob) {
	length := min(len(article.Body), model.MaxArticleBlocks)
	result := articleTranslation{blocks: make([]model.ArticleBlock, length), limited: article.ContentLimited || length != len(article.Body)}
	var jobs []articleJob
	remaining := model.MaxArticleRunes
	add := func(index int, value string) string {
		text, count, limited := model.ArticleTextPrefix(value, min(remaining, model.MaxArticleBlockRunes))
		remaining -= count
		if limited {
			result.limited = true
		}
		if translate.ShouldTranslate(text, "") {
			jobs = append(jobs, articleJob{index: index, text: text})
			return model.TranslationUnavailable
		}
		if limited && text == "" {
			return model.TranslationUnavailable
		}
		return text
	}
	add(articleTitleJob, article.Title)
	if length == 0 {
		add(articlePreviewJob, article.PreviewText)
	}
	for i := range length {
		block := article.Body[i]
		block.Text = add(i, block.Text)
		result.blocks[i] = block
	}
	result.needed = len(jobs)
	return result, jobs
}

func applyArticleTranslation(article *model.Article, result articleTranslation, revision uint64) {
	article.Translation = append([]model.ArticleBlock(nil), result.blocks...)
	article.TranslatedTitle = result.title
	article.TranslatedPreview = result.preview
	article.TranslationState = result.state()
	article.TranslationRevision = revision
}

// ArticleTranslationComplete reports whether every translatable field has an
// accepted result. Equality with a source string does not imply failure.
func ArticleTranslationComplete(article *model.Article) bool {
	return article != nil && article.TranslationState == model.ArticleTranslationComplete
}

func projectArticleTranslation(article *model.Article) {
	if article == nil {
		return
	}
	project := func(source, translated string) string {
		if strings.TrimSpace(translated) != "" {
			return translated
		}
		if translate.ShouldTranslate(source, "") {
			return model.TranslationUnavailable
		}
		return source
	}
	article.Title = project(article.Title, article.TranslatedTitle)
	if len(article.Body) == 0 {
		article.PreviewText = project(article.PreviewText, article.TranslatedPreview)
	} else {
		for i, block := range article.Body {
			var text string
			if i < len(article.Translation) {
				text = article.Translation[i].Text
			}
			article.Body[i].Text = project(block.Text, text)
		}
		article.PreviewText = ""
	}
	article.Translation = nil
	article.TranslatedTitle = ""
	article.TranslatedPreview = ""
}
