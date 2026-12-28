package service

import (
	"context"
	"errors"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xpost/internal/logging"
	"xpost/internal/metrics"
	"xpost/internal/model"
	"xpost/internal/provider"
	"xpost/internal/trace"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

var (
	statusPattern  = regexp.MustCompile(`/status/(\d+)`)
	articlePattern = regexp.MustCompile(`/i/article/(\d{5,})`)
	digitsPattern  = regexp.MustCompile(`^\d{5,}$`)
)

type Config struct {
	Upstream   *upstream.Client
	Translator *translate.Translator
	// Providers optionally constructs the translator from a hot-reloadable
	// provider store when Translator is not supplied directly.
	Providers provider.ProviderStore
	BaseTTL   time.Duration
	FullTTL   time.Duration
	// PartialTTL bounds how long a Full result missing translation, quote or
	// parent enrichment is reused before those subtasks are retried.
	PartialTTL  time.Duration
	MaxCache    int
	FullBudget  time.Duration
	QuoteDepth  int
	ParentDepth int
}

type Service struct {
	// translateMu guards the per-article translation flight and result maps only;
	// translation work runs outside it so different articles proceed in parallel.
	translateMu      sync.Mutex
	translateCalls   map[articleTranslateKey]*articleTranslateCall
	translateResults map[articleTranslateKey]articleTranslation

	translateRevMu    sync.Mutex
	translateRev      atomic.Uint64
	translateRevReady bool

	cfg         Config
	baseMu      sync.Mutex
	base        map[string]cacheEntry
	baseFlight  map[string]*baseCall
	fullMu      sync.Mutex
	fullEntries map[string]cacheEntry
	fullFlight  map[string]*fullCall
	articleMu   sync.Mutex
	article     map[string]articleEntry
}

type cacheEntry struct {
	tweet   *model.Tweet
	at      time.Time
	partial bool
}

type baseCall struct {
	done   chan struct{}
	tweet  *model.Tweet
	err    error
	cancel context.CancelFunc
}

type fullCall struct {
	done     chan struct{}
	tweet    *model.Tweet
	err      error
	partial  bool
	revision uint64
	cancel   context.CancelFunc
}

type articleEntry struct {
	id string
	at time.Time
}

type articleTranslateKey struct {
	id  string
	sig string
	ptr *model.Article
}

type articleTranslation struct {
	blocks []model.ArticleBlock
	title  string
}

type articleTranslateCall struct {
	done     chan struct{}
	result   articleTranslation
	revision uint64
}

type operationContextKey struct{}

// withOperationContext detaches shared work from the caller's cancellation and
// deadline while keeping a bounded operation deadline. Internal operation
// contexts retain their existing absolute deadline so nested flights share one
// root budget.
func withOperationContext(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(parent)
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline, ok := parent.Deadline(); ok && parent.Value(operationContextKey{}) != nil {
		ctx, cancel = context.WithDeadline(base, deadline)
	} else {
		ctx, cancel = context.WithTimeout(base, budget)
	}
	return context.WithValue(ctx, operationContextKey{}, true), cancel
}

func New(cfg Config) *Service {
	if cfg.Translator == nil && cfg.Providers != nil {
		cfg.Translator = translate.New(translate.Config{Providers: cfg.Providers})
	}
	if cfg.BaseTTL <= 0 {
		cfg.BaseTTL = 10 * time.Minute
	}
	if cfg.FullTTL <= 0 {
		cfg.FullTTL = 10 * time.Minute
	}
	if cfg.PartialTTL <= 0 {
		cfg.PartialTTL = 30 * time.Second
	}
	if cfg.MaxCache <= 0 {
		cfg.MaxCache = 1000
	}
	if cfg.FullBudget <= 0 {
		// Full enrichment (translation, quote and parent chains) must be given
		// room to finish; a truncated result is the failure users notice.
		cfg.FullBudget = 90 * time.Second
	}
	if cfg.QuoteDepth <= 0 {
		cfg.QuoteDepth = 3
	}
	if cfg.ParentDepth <= 0 {
		cfg.ParentDepth = 6
	}
	return &Service{
		cfg: cfg, base: map[string]cacheEntry{}, baseFlight: map[string]*baseCall{},
		fullEntries: map[string]cacheEntry{}, fullFlight: map[string]*fullCall{},
		article:          map[string]articleEntry{},
		translateCalls:   map[articleTranslateKey]*articleTranslateCall{},
		translateResults: map[articleTranslateKey]articleTranslation{},
	}
}

// Resolve accepts a status URL, an article URL, or a bare numeric status id.
func (s *Service) Resolve(ctx context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if match := statusPattern.FindStringSubmatch(raw); len(match) == 2 {
		return match[1], nil
	}
	if digitsPattern.MatchString(raw) {
		return raw, nil
	}
	if match := articlePattern.FindStringSubmatch(raw); len(match) == 2 {
		return s.resolveArticle(ctx, match[1])
	}
	return "", ErrInvalidURL
}

func (s *Service) Base(ctx context.Context, id string) (*model.Tweet, error) {
	s.baseMu.Lock()
	if hit, ok := s.base[id]; ok && time.Since(hit.at) < s.cfg.BaseTTL {
		s.baseMu.Unlock()
		logging.Debug(ctx, "base cache hit", "id", id)
		return hit.tweet, nil
	}
	if call, ok := s.baseFlight[id]; ok {
		s.baseMu.Unlock()
		select {
		case <-call.done:
			logging.Debug(ctx, "base shared", "id", id)
			return call.tweet, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	opCtx, cancel := withOperationContext(ctx, s.cfg.FullBudget)
	call := &baseCall{done: make(chan struct{}), cancel: cancel}
	s.baseFlight[id] = call
	s.baseMu.Unlock()

	go func() {
		started := time.Now()
		defer cancel()
		raw, err := s.cfg.Upstream.FetchStatus(opCtx, id)
		var tweet *model.Tweet
		if err == nil {
			tweet = model.Normalize(raw)
		}
		s.finishBase(id, call, tweet, err)
		media := 0
		if tweet != nil {
			media = len(tweet.Media)
		}
		logging.Debug(opCtx, "base parsed", "id", id, "media", media,
			"duration_ms", time.Since(started).Milliseconds(), "err", err)
	}()

	select {
	case <-call.done:
		return call.tweet, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) finishBase(id string, call *baseCall, tweet *model.Tweet, err error) {
	s.baseMu.Lock()
	active := s.baseFlight[id] == call
	if active && err == nil {
		s.storeBaseLocked(id, tweet)
	}
	call.tweet, call.err = tweet, err
	if active {
		delete(s.baseFlight, id)
	}
	close(call.done)
	s.baseMu.Unlock()
}

// Invalidate drops the base, full and article caches for a post. A "-R" parse
// calls it before resolving so the next request really hits upstream instead of
// returning the same stale thread.
func (s *Service) Invalidate(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.baseMu.Lock()
	delete(s.base, id)
	if call, ok := s.baseFlight[id]; ok {
		delete(s.baseFlight, id)
		if call.cancel != nil {
			call.cancel()
		}
	}
	s.baseMu.Unlock()
	s.fullMu.Lock()
	delete(s.fullEntries, id)
	if call, ok := s.fullFlight[id]; ok {
		delete(s.fullFlight, id)
		if call.cancel != nil {
			call.cancel()
		}
	}
	s.fullMu.Unlock()
	s.articleMu.Lock()
	delete(s.article, id)
	s.articleMu.Unlock()
}

// Translator returns the configured translator (may be nil).
func (s *Service) Translator() *translate.Translator {
	return s.cfg.Translator
}

// syncTranslateRevision clears translation-dependent caches when the provider
// configuration revision changes. Legacy TRANSLATE_* mode stays at revision 0.
func (s *Service) syncTranslateRevision() {
	if s.cfg.Translator == nil {
		return
	}
	revision := s.cfg.Translator.Revision()
	s.translateRevMu.Lock()
	defer s.translateRevMu.Unlock()
	if s.translateRevReady && s.translateRev.Load() == revision {
		return
	}
	s.translateRevReady = true
	s.translateRev.Store(revision)
	s.translateMu.Lock()
	s.translateResults = map[articleTranslateKey]articleTranslation{}
	s.translateCalls = map[articleTranslateKey]*articleTranslateCall{}
	s.translateMu.Unlock()
	s.fullMu.Lock()
	for key := range s.fullEntries {
		delete(s.fullEntries, key)
	}
	var staleCancels []context.CancelFunc
	for key, call := range s.fullFlight {
		if call.revision != revision {
			delete(s.fullFlight, key)
			if call.cancel != nil {
				staleCancels = append(staleCancels, call.cancel)
			}
		}
	}
	s.fullMu.Unlock()
	for _, cancel := range staleCancels {
		cancel()
	}
}

// CachedFull returns a cached full parse without touching the network.
// Entries missing enrichment are only reused within PartialTTL, so callers
// see them briefly without treating them as complete for FullTTL.
func (s *Service) CachedFull(id string) *model.Tweet {
	s.syncTranslateRevision()
	s.fullMu.Lock()
	defer s.fullMu.Unlock()
	hit, ok := s.fullEntries[id]
	if !ok {
		return nil
	}
	ttl := s.cfg.FullTTL
	if hit.partial {
		ttl = s.cfg.PartialTTL
	}
	if time.Since(hit.at) >= ttl {
		return nil
	}
	return clone(hit.tweet)
}

func (s *Service) Full(ctx context.Context, id string) (*model.Tweet, error) {
	tweet, _, err := s.FullWithPartial(ctx, id)
	return tweet, err
}

// FullWithPartial also reports whether enrichment failed. A partial tweet is
// usable, but derived images must not outlive the short-lived parse.
func (s *Service) FullWithPartial(ctx context.Context, id string) (*model.Tweet, bool, error) {
	s.syncTranslateRevision()
	return s.full(ctx, id, s.cfg.ParentDepth, map[string]bool{})
}

// Present returns the tweet as one view should display it. Thread pruning and
// translation-only projection both work on a copy, so cached tweets keep every
// original field for the next reader.
func (s *Service) Present(tweet *model.Tweet, view model.View) *model.Tweet {
	if tweet == nil {
		return nil
	}
	standalone := tweet.IsStandalone()
	var projected *model.Tweet
	if view.TranslationOnly {
		projected = clone(tweet)
		projectTranslationOnly(projected, view)
	} else {
		projected = tweet.Prune(view)
		if projected == tweet {
			copyTweet := *tweet
			projected = &copyTweet
		}
	}
	projected.Standalone = standalone
	return projected
}

// projectTranslationOnly keeps only the Chinese rendering. A node with no
// translation is replaced by an explicit notice rather than the foreign original;
// an already-Chinese source needs no translation and stays as it is.
func projectTranslationOnly(tweet *model.Tweet, view model.View) {
	if tweet == nil {
		return
	}
	projectTweetTranslation(tweet)
	projectArticleTranslation(tweet.Article)
	if view.NoFather {
		tweet.Parent = nil
	} else {
		projectTranslationOnly(tweet.Parent, view)
	}
	if view.NoSon {
		tweet.Quote = nil
		tweet.QuoteOmitted = 0
	} else {
		projectTranslationOnly(tweet.Quote, view)
	}
}

func projectTweetTranslation(tweet *model.Tweet) {
	original := strings.TrimSpace(tweet.Text)
	translated := strings.TrimSpace(tweet.Translation)
	tweet.Translation = ""
	tweet.TranslationPending = false
	tweet.TranslationFailed = false
	switch {
	case original == "":
		// An empty source body has nothing to translate; in particular a
		// photo-only post must not acquire a synthetic text block.
		tweet.Text = ""
	case translated != "":
		// A successful translation that equals the source (brands, proper
		// names, non-prose) is still a successful translation: keep the text
		// instead of replacing it with the unavailable notice.
		tweet.Text = translated
	case translate.ShouldTranslate(original, tweet.Lang):
		tweet.Text = model.TranslationUnavailable
	}
}

func projectArticleTranslation(article *model.Article) {
	if article == nil {
		return
	}
	title := strings.TrimSpace(article.Title)
	translatedTitle := strings.TrimSpace(article.TranslatedTitle)
	translation := article.Translation
	article.Translation = nil
	article.TranslatedTitle = ""
	switch {
	case translatedTitle != "":
		article.Title = translatedTitle
	case title != "" && translate.ShouldTranslate(title, ""):
		article.Title = model.TranslationUnavailable
	}
	if len(article.Body) == 0 {
		if article.PreviewText != "" && translate.ShouldTranslate(article.PreviewText, "") {
			article.PreviewText = model.TranslationUnavailable
		}
		return
	}
	body := make([]model.ArticleBlock, len(article.Body))
	for index, block := range article.Body {
		body[index] = block
		var translated string
		if index < len(translation) {
			translated = strings.TrimSpace(translation[index].Text)
		}
		// An unchanged block is the source fallback written by a failed
		// translation call. It is only acceptable when the source was already
		// Chinese; otherwise the reader would see the foreign original.
		if translated != "" && (translated != block.Text || !translate.ShouldTranslate(block.Text, "")) {
			body[index].Text = translated
		} else if translate.ShouldTranslate(block.Text, "") {
			body[index].Text = model.TranslationUnavailable
		}
	}
	article.Body = body
	// Both renderers rebuild the excerpt from Body; an untranslated
	// PreviewText must not leak through beside a translated body.
	article.PreviewText = ""
}

// Card returns base data plus quote and parent context without waiting on
// translation. Export cards must show the replied-to post even when the
// translation service is slow or unavailable.
func (s *Service) Card(ctx context.Context, id string) (*model.Tweet, error) {
	started := time.Now()
	base, err := s.Base(ctx, id)
	if err != nil {
		trace.Log(ctx, "base", "failed: %v", err)
		logging.Debug(ctx, "card data failed", "id", id,
			"duration_ms", time.Since(started).Milliseconds(), "err", err)
		return nil, err
	}
	trace.Log(ctx, "base", "ok text=%d lang=%s", len([]rune(base.Text)), base.Lang)
	tweet := clone(base)
	seen := map[string]bool{id: true}
	s.attachParents(ctx, tweet, s.cfg.ParentDepth, seen)
	if tweet.Quote != nil {
		s.enrichQuote(ctx, tweet, s.cfg.QuoteDepth)
	}
	logging.Debug(ctx, "card data ready", "id", id, "quote", tweet.Quote != nil,
		"parent", tweet.Parent != nil, "duration_ms", time.Since(started).Milliseconds())
	return tweet, nil
}

func (s *Service) attachParents(ctx context.Context, tweet *model.Tweet, depth int, seen map[string]bool) {
	if tweet == nil || depth <= 0 || tweet.ReplyingTo == nil || tweet.ReplyingTo.ID == "" {
		return
	}
	if seen[tweet.ReplyingTo.ID] {
		return
	}
	parent, err := s.Base(ctx, tweet.ReplyingTo.ID)
	if err != nil {
		return
	}
	parent = clone(parent)
	tweet.Parent = parent
	seen[parent.ID] = true
	s.attachParents(ctx, parent, depth-1, seen)
}

func (s *Service) full(ctx context.Context, id string, parentDepth int, seen map[string]bool) (*model.Tweet, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		s.syncTranslateRevision()
		s.fullMu.Lock()
		if hit, ok := s.fullEntries[id]; ok {
			ttl := s.cfg.FullTTL
			if hit.partial {
				ttl = s.cfg.PartialTTL
			}
			if time.Since(hit.at) < ttl {
				s.fullMu.Unlock()
				logging.Debug(ctx, "full cache hit", "id", id, "partial", hit.partial)
				return clone(hit.tweet), hit.partial, nil
			}
		}
		currentRevision := s.translateRev.Load()
		if call, ok := s.fullFlight[id]; ok && call.revision == currentRevision {
			s.fullMu.Unlock()
			select {
			case <-call.done:
				if call.revision != s.translateRev.Load() {
					continue
				}
				logging.Debug(ctx, "full shared", "id", id, "partial", call.partial)
				return clone(call.tweet), call.partial, call.err
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		var staleCancel context.CancelFunc
		if stale, ok := s.fullFlight[id]; ok {
			staleCancel = stale.cancel
		}
		opCtx, cancel := withOperationContext(ctx, s.cfg.FullBudget)
		call := &fullCall{done: make(chan struct{}), revision: currentRevision, cancel: cancel}
		s.fullFlight[id] = call
		s.fullMu.Unlock()
		if staleCancel != nil {
			staleCancel()
		}

		go func() {
			started := time.Now()
			defer cancel()
			tweet, partial, err := s.buildFull(opCtx, id, parentDepth, seen)
			s.finishFull(id, call, tweet, partial, err)
			quote, parent, translated := false, false, false
			if tweet != nil {
				quote, parent, translated = tweet.Quote != nil, tweet.Parent != nil, tweet.Translation != ""
			}
			logging.Debug(opCtx, "full parsed", "id", id, "quote", quote, "parent", parent,
				"translated", translated, "partial", partial, "duration_ms", time.Since(started).Milliseconds(), "err", err)
			outcome := "ok"
			switch {
			case err == nil:
			case errors.Is(err, upstream.ErrNotFound):
				outcome = "not_found"
			case errors.Is(err, context.DeadlineExceeded), errors.Is(opCtx.Err(), context.DeadlineExceeded):
				outcome = "timeout"
			case errors.Is(err, context.Canceled), errors.Is(opCtx.Err(), context.Canceled):
				outcome = "canceled"
			default:
				outcome = "error"
			}
			trace.Log(opCtx, "full", "outcome=%s partial=%t quote=%t parent=%t translated=%t duration_ms=%d",
				outcome, partial, quote, parent, translated, time.Since(started).Milliseconds())
		}()

		select {
		case <-call.done:
			if call.revision != s.translateRev.Load() {
				continue
			}
			return clone(call.tweet), call.partial, call.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (s *Service) finishFull(id string, call *fullCall, tweet *model.Tweet, partial bool, err error) {
	s.fullMu.Lock()
	active := s.fullFlight[id] == call
	if active && err == nil && s.translateRev.Load() == call.revision {
		s.storeFullLocked(id, tweet, partial)
	}
	call.tweet, call.err, call.partial = tweet, err, partial
	if active {
		delete(s.fullFlight, id)
	}
	close(call.done)
	s.fullMu.Unlock()
}

func (s *Service) buildFull(parent context.Context, id string, parentDepth int, seen map[string]bool) (*model.Tweet, bool, error) {
	ctx, cancel := context.WithTimeout(parent, s.cfg.FullBudget)
	defer cancel()
	base, err := s.Base(ctx, id)
	if err != nil {
		return nil, false, err
	}
	tweet := clone(base)
	seen[id] = true
	trace.Log(ctx, "language", "lang=%s translate=%v", tweet.Lang,
		translate.ShouldTranslate(tweet.Text, tweet.Lang))
	var partial atomic.Bool
	var wg sync.WaitGroup

	if s.cfg.Translator != nil && translate.ShouldTranslate(tweet.Text, tweet.Lang) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if translation, err := s.cfg.Translator.Translate(ctx, tweet.Text); err == nil {
				tweet.Translation = translation
				trace.Log(ctx, "translate", "main ok runes=%d", len([]rune(translation)))
			} else {
				tweet.TranslationFailed = true
				partial.Store(true)
				metrics.IncTranslateFailure(metrics.TranslateTweet, metrics.ReasonForError(ctx, err))
				trace.Log(ctx, "translate", "main failed: %v", err)
			}
		}()
	} else if s.cfg.Translator != nil {
		trace.Log(ctx, "translate", "skip lang=%s reason=source-already-chinese", tweet.Lang)
	}

	if tweet.Quote != nil && tweet.Quote.ID != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !s.enrichQuote(ctx, tweet, s.cfg.QuoteDepth) {
				partial.Store(true)
			}
			if !s.translateQuoteTree(ctx, tweet) {
				partial.Store(true)
			}
		}()
	}

	if parentDepth > 0 && tweet.ReplyingTo != nil && tweet.ReplyingTo.ID != "" && !seen[tweet.ReplyingTo.ID] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			parentTweet, parentPartial, err := s.full(ctx, tweet.ReplyingTo.ID, parentDepth-1, seen)
			if err != nil {
				partial.Store(true)
				return
			}
			tweet.Parent = parentTweet
			if parentPartial {
				partial.Store(true)
			}
		}()
	}

	wg.Wait()
	return tweet, partial.Load(), nil
}

func (s *Service) enrichQuote(ctx context.Context, tweet *model.Tweet, depth int) bool {
	cursor := tweet
	seen := map[string]bool{}
	for level := 0; level < depth && cursor.Quote != nil; level++ {
		current := cursor.Quote
		if current.ID == "" || seen[current.ID] {
			return true
		}
		seen[current.ID] = true
		raw, err := s.cfg.Upstream.FetchStatus(ctx, current.ID)
		if err != nil {
			return false
		}
		full := model.Normalize(raw)
		full.Translation = current.Translation
		cursor.Quote = full
		cursor = full
	}
	return true
}

func (s *Service) translateQuoteTree(ctx context.Context, tweet *model.Tweet) bool {
	ok := true
	cursor := tweet.Quote
	for level := 0; cursor != nil && level < s.cfg.QuoteDepth; level++ {
		if s.cfg.Translator != nil && cursor.Text != "" && cursor.Translation == "" && translate.ShouldTranslate(cursor.Text, cursor.Lang) {
			if translation, err := s.cfg.Translator.Translate(ctx, cursor.Text); err == nil {
				cursor.Translation = translation
				trace.Log(ctx, "translate", "quote ok depth=%d runes=%d", level+1, len([]rune(translation)))
			} else {
				cursor.TranslationFailed = true
				metrics.IncTranslateFailure(metrics.TranslateQuote, metrics.ReasonForError(ctx, err))
				trace.Log(ctx, "translate", "quote failed depth=%d: %v", level+1, err)
				ok = false
			}
		}
		cursor = cursor.Quote
	}
	return ok
}

func (s *Service) resolveArticle(ctx context.Context, articleID string) (string, error) {
	s.articleMu.Lock()
	if hit, ok := s.article[articleID]; ok && time.Since(hit.at) < 10*time.Minute {
		s.articleMu.Unlock()
		if hit.id == "" {
			return "", ErrNotFound
		}
		return hit.id, nil
	}
	s.articleMu.Unlock()

	id, err := s.cfg.Upstream.ResolveArticleID(ctx, articleID)
	if err != nil {
		if !errors.Is(err, upstream.ErrNotFound) {
			return "", err
		}
		s.articleMu.Lock()
		s.storeArticleLocked(articleID, "")
		s.articleMu.Unlock()
		return "", ErrNotFound
	}
	s.articleMu.Lock()
	s.storeArticleLocked(articleID, id)
	s.articleMu.Unlock()
	return id, nil
}

func (s *Service) storeBaseLocked(id string, tweet *model.Tweet) {
	if len(s.base) >= s.cfg.MaxCache {
		for key := range s.base {
			delete(s.base, key)
			break
		}
	}
	s.base[id] = cacheEntry{tweet: clone(tweet), at: time.Now()}
}

func (s *Service) storeFullLocked(id string, tweet *model.Tweet, partial bool) {
	if len(s.fullEntries) >= s.cfg.MaxCache {
		for key := range s.fullEntries {
			delete(s.fullEntries, key)
			break
		}
	}
	s.fullEntries[id] = cacheEntry{tweet: clone(tweet), at: time.Now(), partial: partial}
}

func (s *Service) storeArticleLocked(articleID, id string) {
	if len(s.article) > 200 {
		for key := range s.article {
			delete(s.article, key)
			break
		}
	}
	s.article[articleID] = articleEntry{id: id, at: time.Now()}
}

// TranslateArticle fills Article.Translation on demand. Long-form posts are where
// translation matters most, yet they were the one part never translated: the
// service only ever sent tweet.Text to the translator.
//
// The article is filled through a local copy and published with one assignment,
// so a reader never observes a half-translated article and two concurrent callers
// cannot race on the same struct. Concurrent callers for the same article share
// one in-flight translation, while different articles proceed in parallel;
// completed results are reused across clones of the same article.
func (s *Service) TranslateArticle(ctx context.Context, article *model.Article) {
	s.translateArticleWithin(ctx, article, 0)
}

// TranslateArticleWithin is the budgeted form used by the `-t` path: a long
// article is many translator calls, and without its own deadline one slow model
// response would consume the whole Telegram update and cancel the publish.
func (s *Service) TranslateArticleWithin(ctx context.Context, article *model.Article, budget time.Duration) {
	s.translateArticleWithin(ctx, article, budget)
}

// translateArticleWithin runs the translation on a child deadline.
func (s *Service) translateArticleWithin(ctx context.Context, article *model.Article, budget time.Duration) {
	if article == nil || s.cfg.Translator == nil || len(article.Body) == 0 {
		return
	}
	operationBudget := s.cfg.FullBudget
	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
		// Mark the explicit budget as an internal operation context so the
		// shared translation flight keeps this absolute deadline instead of
		// running detached for FullBudget.
		ctx = context.WithValue(ctx, operationContextKey{}, true)
		operationBudget = budget
	}
	key := articleTranslateKeyFor(article)
	for {
		s.syncTranslateRevision()
		s.translateMu.Lock()
		if articleTranslationComplete(article) {
			s.translateMu.Unlock()
			return
		}
		if result, ok := s.translateResults[key]; ok {
			applyArticleTranslation(article, result)
			s.translateMu.Unlock()
			return
		}
		if call, ok := s.translateCalls[key]; ok {
			s.translateMu.Unlock()
			select {
			case <-call.done:
				if s.finishArticleTranslation(key, call, article) {
					continue
				}
				return
			case <-ctx.Done():
				s.applyPartialArticleTranslation(key, article)
				return
			}
		}
		call := &articleTranslateCall{done: make(chan struct{}), revision: s.translateRev.Load()}
		source := &model.Article{
			Title: article.Title,
			Body:  append([]model.ArticleBlock(nil), article.Body...),
		}
		s.translateCalls[key] = call
		s.translateMu.Unlock()

		go func() {
			opCtx, cancel := withOperationContext(ctx, operationBudget)
			defer cancel()
			result := s.translateArticleContent(opCtx, source)
			complete := articleTranslationResultComplete(source, result)
			s.translateMu.Lock()
			call.result = result
			if complete && call.revision == s.translateRev.Load() {
				s.storeArticleTranslationLocked(key, result)
			}
			if s.translateCalls[key] == call {
				delete(s.translateCalls, key)
			}
			close(call.done)
			s.translateMu.Unlock()
		}()

		select {
		case <-call.done:
			if s.finishArticleTranslation(key, call, article) {
				continue
			}
			return
		case <-ctx.Done():
			s.applyPartialArticleTranslation(key, article)
			return
		}
	}
}

func (s *Service) applyPartialArticleTranslation(key articleTranslateKey, article *model.Article) {
	s.translateMu.Lock()
	defer s.translateMu.Unlock()
	if articleTranslationComplete(article) {
		return
	}
	if result, ok := s.translateResults[key]; ok {
		applyArticleTranslation(article, result)
		return
	}
	blocks := append([]model.ArticleBlock(nil), article.Body...)
	applyArticleTranslation(article, articleTranslation{blocks: blocks})
}

func (s *Service) finishArticleTranslation(key articleTranslateKey, call *articleTranslateCall, article *model.Article) bool {
	s.translateMu.Lock()
	defer s.translateMu.Unlock()
	if call.revision != s.translateRev.Load() {
		return true
	}
	if articleTranslationComplete(article) {
		return false
	}
	if result, ok := s.translateResults[key]; ok {
		applyArticleTranslation(article, result)
		return false
	}
	if _, newer := s.translateCalls[key]; newer {
		return true
	}
	applyArticleTranslation(article, call.result)
	return false
}

func articleTranslateKeyFor(article *model.Article) articleTranslateKey {
	if id := strings.TrimSpace(article.ID); id != "" {
		hash := fnv.New64a()
		_, _ = hash.Write([]byte(article.Title))
		for _, block := range article.Body {
			_, _ = hash.Write([]byte{0})
			_, _ = hash.Write([]byte(block.Type))
			_, _ = hash.Write([]byte{0})
			_, _ = hash.Write([]byte(block.Text))
		}
		return articleTranslateKey{id: id, sig: strconv.FormatUint(hash.Sum64(), 16)}
	}
	return articleTranslateKey{ptr: article}
}

func articleTranslationComplete(article *model.Article) bool {
	return articleTranslationResultComplete(article, articleTranslation{
		blocks: article.Translation,
		title:  article.TranslatedTitle,
	})
}

// ArticleTranslationComplete reports whether every translatable article field has a translation.
func ArticleTranslationComplete(article *model.Article) bool {
	return article != nil && articleTranslationComplete(article)
}

func articleTranslationResultComplete(article *model.Article, result articleTranslation) bool {
	if len(result.blocks) != len(article.Body) {
		return false
	}
	if translate.ShouldTranslate(article.Title, "") && strings.TrimSpace(result.title) == "" {
		return false
	}
	for index, block := range article.Body {
		if !translate.ShouldTranslate(block.Text, "") {
			continue
		}
		translated := strings.TrimSpace(result.blocks[index].Text)
		if translated == "" || translated == block.Text {
			return false
		}
	}
	return true
}

func applyArticleTranslation(article *model.Article, result articleTranslation) {
	if len(result.blocks) != len(article.Body) {
		return
	}
	article.Translation = append([]model.ArticleBlock(nil), result.blocks...)
	if result.title != "" {
		article.TranslatedTitle = result.title
	}
}

func (s *Service) storeArticleTranslationLocked(key articleTranslateKey, result articleTranslation) {
	if key.ptr != nil {
		return
	}
	if len(s.translateResults) >= 200 {
		for existing := range s.translateResults {
			delete(s.translateResults, existing)
			break
		}
	}
	s.translateResults[key] = result
}

func (s *Service) translateArticleContent(ctx context.Context, article *model.Article) articleTranslation {
	body := article.Body
	title := article.Title
	translated := make([]model.ArticleBlock, len(body))
	translatedTitle := ""
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for index, block := range body {
		translated[index] = block
		if !translate.ShouldTranslate(block.Text, "") {
			continue
		}
		wg.Add(1)
		go func(i int, source, kind string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			output, err := s.cfg.Translator.Translate(ctx, source)
			if err != nil || output == "" {
				metrics.IncTranslateFailure(metrics.TranslateArticle, metrics.ReasonForError(ctx, err))
				return
			}
			translated[i] = model.ArticleBlock{Type: kind, Text: output}
		}(index, block.Text, block.Type)
	}
	if translate.ShouldTranslate(title, "") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			output, err := s.cfg.Translator.Translate(ctx, title)
			if err != nil || output == "" {
				metrics.IncTranslateFailure(metrics.TranslateArticle, metrics.ReasonForError(ctx, err))
				return
			}
			translatedTitle = output
		}()
	}
	wg.Wait()
	return articleTranslation{blocks: translated, title: translatedTitle}
}

func NeedsMore(tweet *model.Tweet) bool {
	if tweet == nil {
		return false
	}
	return (tweet.Translation == "" && translate.ShouldTranslate(tweet.Text, tweet.Lang)) ||
		tweet.Quote != nil || tweet.ReplyingTo != nil
}

var (
	ErrInvalidURL = errors.New("invalid url")
	ErrNotFound   = errors.New("not found")
)

func clone(tweet *model.Tweet) *model.Tweet {
	if tweet == nil {
		return nil
	}
	copyTweet := *tweet
	copyTweet.Media = append([]model.Media(nil), tweet.Media...)
	copyTweet.Author = tweet.Author
	if tweet.Views != nil {
		views := *tweet.Views
		copyTweet.Views = &views
	}
	if tweet.Poll != nil {
		poll := *tweet.Poll
		poll.Options = append([]model.PollOption(nil), tweet.Poll.Options...)
		copyTweet.Poll = &poll
	}
	if tweet.Article != nil {
		article := *tweet.Article
		article.Body = append([]model.ArticleBlock(nil), tweet.Article.Body...)
		article.Translation = append([]model.ArticleBlock(nil), tweet.Article.Translation...)
		copyTweet.Article = &article
	}
	if tweet.CommunityNote != nil {
		note := *tweet.CommunityNote
		copyTweet.CommunityNote = &note
	}
	if tweet.LinkCard != nil {
		link := *tweet.LinkCard
		copyTweet.LinkCard = &link
	}
	if tweet.ReplyingTo != nil {
		reply := *tweet.ReplyingTo
		copyTweet.ReplyingTo = &reply
	}
	if tweet.Quote != nil {
		copyTweet.Quote = clone(tweet.Quote)
	}
	if tweet.Parent != nil {
		copyTweet.Parent = clone(tweet.Parent)
	}
	return &copyTweet
}
