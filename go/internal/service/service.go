package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	translateResults boundedCache[articleTranslateKey, articleTranslation]

	translateRevMu    sync.Mutex
	translateRev      atomic.Uint64
	translateRevReady bool

	cfg           Config
	baseMu        sync.Mutex
	base          boundedCache[string, cacheEntry]
	baseFlight    map[string]*baseCall
	fullMu        sync.Mutex
	fullEntries   boundedCache[fullKey, cacheEntry]
	fullFlight    map[fullKey]*fullCall
	articleMu     sync.Mutex
	article       map[string]articleEntry
	articleFlight map[string]*articleCall
}

type cacheEntry struct {
	tweet   *model.Tweet
	partial bool
	task    uint64
}

type operation struct {
	done   chan struct{}
	cancel context.CancelFunc
	task   uint64
}

var taskSequence atomic.Uint64

func newOperation(ctx context.Context, budget time.Duration) (context.Context, operation) {
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	return opCtx, operation{done: make(chan struct{}), cancel: cancel, task: taskSequence.Add(1)}
}

func (op operation) wait(ctx context.Context) error {
	select {
	case <-op.done:
	case <-ctx.Done():
	}
	return ctx.Err()
}

type baseCall struct {
	operation
	tweet *model.Tweet
	err   error
}

type threadView struct{ noFather, noSon bool }

type fullKey struct {
	id string
	threadView
}

type fullCall struct {
	operation
	tweet    *model.Tweet
	err      error
	partial  bool
	revision uint64
}

type articleEntry struct {
	id   string
	at   time.Time
	task uint64
}

type articleCall struct {
	operation
	id  string
	err error
}

func New(cfg Config) *Service {
	if cfg.Translator == nil && cfg.Providers != nil {
		cfg.Translator = translate.New(translate.Config{Providers: cfg.Providers})
	}
	if cfg.BaseTTL <= 0 {
		cfg.BaseTTL = 3 * time.Minute
	}
	if cfg.FullTTL <= 0 {
		cfg.FullTTL = 3 * time.Minute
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
	if cfg.QuoteDepth <= 0 || cfg.QuoteDepth > model.MaxQuoteDepth {
		cfg.QuoteDepth = model.MaxQuoteDepth
	}
	if cfg.ParentDepth <= 0 {
		cfg.ParentDepth = 6
	}
	return &Service{
		cfg:              cfg,
		base:             newBoundedCache[string, cacheEntry](cfg.MaxCache, baseCacheBytes, baseEntryBytes),
		baseFlight:       make(map[string]*baseCall),
		fullEntries:      newBoundedCache[fullKey, cacheEntry](cfg.MaxCache, fullCacheBytes, fullEntryBytes),
		fullFlight:       make(map[fullKey]*fullCall),
		article:          make(map[string]articleEntry),
		articleFlight:    make(map[string]*articleCall),
		translateCalls:   make(map[articleTranslateKey]*articleTranslateCall),
		translateResults: newBoundedCache[articleTranslateKey, articleTranslation](200, articleCacheBytes, articleEntryBytes),
	}
}

// Resolve accepts a status URL, an article URL, or a bare numeric status id.
func (s *Service) Resolve(ctx context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if match := statusPattern.FindStringSubmatch(raw); len(match) == 2 {
		return strings.Clone(match[1]), nil
	}
	return s.ResolveTarget(ctx, target)
}

// ResolveTarget resolves a previously validated target. This lets callers
// attach diagnostic context before the first outbound article lookup.
func (s *Service) ResolveTarget(ctx context.Context, target xlink.Target) (string, error) {
	if digitsPattern.MatchString(raw) {
		return raw, nil
	}
	if match := articlePattern.FindStringSubmatch(raw); len(match) == 2 {
		return s.resolveArticle(ctx, strings.Clone(match[1]))
	}
	return "", ErrInvalidURL
}

// Base returns a caller-owned version of the normalized status.
func (s *Service) Base(ctx context.Context, id string) (*model.Tweet, error) {
	tweet, err := s.baseStatus(ctx, id)
	return clone(tweet), err
}

// baseStatus lends immutable data to internal readers. A Full or Card builds
// only the nodes that it needs; nested data is copied at the public boundary.
func (s *Service) baseStatus(ctx context.Context, id string) (*model.Tweet, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.baseMu.Lock()
	hit, age, ok := s.base.get(id, time.Now())
	if ok {
		s.baseMu.Unlock()
		cacheTrace(ctx, "base", "hit", hit.task, 0, age)
		return hit.tweet, nil
	}
	call := s.baseFlight[id]
	if call != nil {
		s.baseMu.Unlock()
		cacheTrace(ctx, "base", "join", call.task, 0, 0)
	} else {
		// A short-lived traversal must not supply the deadline for the next
		// caller of this single-post flight.
		opCtx, op := newOperation(ctx, s.cfg.FullBudget)
		call = &baseCall{operation: op}
		s.baseFlight[id] = call
		s.baseMu.Unlock()
		cacheTrace(ctx, "base", missOutcome(age), call.task, 0, age)
		go func() {
			defer op.cancel()
			raw, err := s.cfg.Upstream.FetchStatus(upstream.WithParseOperation(opCtx, op.task), id)
			var tweet *model.Tweet
			if err == nil {
				tweet = model.Normalize(raw)
			}
			trace.Log(opCtx, "base-work", "outcome=%s operation_id=%d", parseOutcome(err), op.task)
			s.finishBase(id, call, tweet, err)
		}()
	}
	if err := call.wait(ctx); err != nil {
		cacheTrace(ctx, "base", parseOutcome(err), call.task, 0, 0)
		return nil, err
	}
	cacheTrace(ctx, "base", parseOutcome(call.err), call.task, 0, 0)
	return call.tweet, call.err
}

func (s *Service) finishBase(id string, call *baseCall, tweet *model.Tweet, err error) {
	weight := len(id) + tweetBytes(tweet)
	s.baseMu.Lock()
	active := s.baseFlight[id] == call
	if active && err == nil {
		s.base.put(id, cacheEntry{tweet: tweet, task: call.task}, weight, time.Now(), s.cfg.BaseTTL)
	}
	call.tweet, call.err = tweet, err
	if active {
		delete(s.baseFlight, id)
	}
	close(call.done)
	s.baseMu.Unlock()
}

// Invalidate drops all thread views rooted at id, along with the Base and any
// article reverse lookup using that key. Removed flights cannot repopulate them.
func (s *Service) Invalidate(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.baseMu.Lock()
	s.base.delete(id)
	if call := s.baseFlight[id]; call != nil {
		delete(s.baseFlight, id)
		call.cancel()
	}
	s.baseMu.Unlock()
	s.fullMu.Lock()
	for _, noFather := range []bool{false, true} {
		for _, noSon := range []bool{false, true} {
			key := fullKey{id: id, threadView: threadView{noFather, noSon}}
			s.fullEntries.delete(key)
			if call := s.fullFlight[key]; call != nil {
				delete(s.fullFlight, key)
				call.cancel()
			}
		}
	}
	s.fullMu.Unlock()
	s.articleMu.Lock()
	delete(s.article, id)
	if call := s.articleFlight[id]; call != nil {
		delete(s.articleFlight, id)
		call.cancel()
	}
	s.articleMu.Unlock()
}

// Translator returns the configured translator (may be nil).
func (s *Service) Translator() *translate.Translator {
	return s.cfg.Translator
}

// syncTranslateRevision clears translation-dependent caches when the provider
// configuration revision changes. Legacy TRANSLATE_* mode stays at revision 0.
func (s *Service) syncTranslateRevision() (changed bool) {
	if s.cfg.Translator == nil {
		return false
	}
	s.translateRevMu.Lock()
	defer s.translateRevMu.Unlock()
	revision := s.cfg.Translator.Revision()
	if s.translateRevReady && revision <= s.translateRev.Load() {
		return false
	}
	changed = s.translateRevReady
	s.translateRevReady = true
	s.translateMu.Lock()
	s.fullMu.Lock()
	s.translateRev.Store(revision)
	s.translateResults.clear()
	for key, call := range s.translateCalls {
		delete(s.translateCalls, key)
		call.cancel()
	}
	s.fullEntries.clear()
	for key, call := range s.fullFlight {
		delete(s.fullFlight, key)
		call.cancel()
	}
	s.fullMu.Unlock()
	s.translateMu.Unlock()
	return changed
}

// CachedFull returns a cached full parse without touching the network.
// Entries missing enrichment are only reused within PartialTTL, so callers
// see them briefly without treating them as complete for FullTTL.
func (s *Service) CachedFull(id string) *model.Tweet {
	s.syncTranslateRevision()
	s.fullMu.Lock()
	hit, _, _ := s.fullEntries.get(fullKey{id: id}, time.Now())
	s.fullMu.Unlock()
	return clone(hit.tweet)
}

func (s *Service) Full(ctx context.Context, id string) (*model.Tweet, error) {
	tweet, _, err := s.FullWithPartial(ctx, id)
	return tweet, err
}

// FullWithPartial also reports whether enrichment failed. A partial tweet is
// usable, but derived images must not outlive the short-lived parse.
func (s *Service) FullWithPartial(ctx context.Context, id string) (*model.Tweet, bool, error) {
	return s.FullWithView(ctx, id, model.View{})
}

// FullWithView skips fetching and translating hidden thread branches. It does
// not project translated text; Present still controls that display choice.
func (s *Service) FullWithView(ctx context.Context, id string, view model.View) (*model.Tweet, bool, error) {
	return s.full(ctx, fullKey{id: id, threadView: threadView{view.NoFather, view.NoSon}})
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
		projected = projectThread(tweet, view)
	}
	projected.Standalone = standalone
	return projected
}

// projectThread prunes nested branches too, including inline quotes in a
// quick response. The projected tree may borrow the caller's immutable data.
func projectThread(tweet *model.Tweet, view model.View) *model.Tweet {
	if tweet == nil {
		return nil
	}
	copy := *tweet
	if view.NoFather {
		copy.Parent = nil
	} else if view.NoSon {
		copy.Parent = projectThread(tweet.Parent, view)
	}
	if view.NoSon {
		copy.Quote, copy.QuoteOmitted, copy.QuoteUnavailable, copy.QuoteCycle = nil, 0, false, false
	} else if view.NoFather {
		copy.Quote = projectThread(tweet.Quote, view)
	}
	return &copy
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
		tweet.QuoteUnavailable, tweet.QuoteCycle = false, false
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

func (s *Service) resolveArticle(ctx context.Context, articleID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.articleMu.Lock()
	var age time.Duration
	if hit, ok := s.article[articleID]; ok {
		age = time.Since(hit.at)
		if age < 10*time.Minute {
			s.articleMu.Unlock()
			if hit.id == "" {
				cacheTrace(ctx, "article-resolve", "negative_hit", hit.task, 0, age)
				return "", ErrNotFound
			}
			cacheTrace(ctx, "article-resolve", "hit", hit.task, 0, age)
			return hit.id, nil
		}
		delete(s.article, articleID)
	}
	call := s.articleFlight[articleID]
	if call != nil {
		s.articleMu.Unlock()
		cacheTrace(ctx, "article-resolve", "join", call.task, 0, 0)
	} else {
		opCtx, op := newOperation(ctx, s.cfg.FullBudget)
		call = &articleCall{operation: op}
		s.articleFlight[articleID] = call
		s.articleMu.Unlock()
		cacheTrace(ctx, "article-resolve", missOutcome(age), op.task, 0, age)
		go func() {
			defer op.cancel()
			id, err := s.cfg.Upstream.ResolveArticleID(upstream.WithParseOperation(opCtx, op.task), articleID)
			if errors.Is(err, upstream.ErrNotFound) {
				err = ErrNotFound
			}
			trace.Log(opCtx, "article-resolve-work", "outcome=%s operation_id=%d", parseOutcome(err), op.task)
			s.articleMu.Lock()
			if s.articleFlight[articleID] == call {
				delete(s.articleFlight, articleID)
				if err == nil || err == ErrNotFound {
					if len(s.article) > 200 {
						for key := range s.article {
							delete(s.article, key)
							break
						}
					}
					s.article[articleID] = articleEntry{id: id, at: time.Now(), task: op.task}
				}
			}
			call.id, call.err = id, err
			close(call.done)
			s.articleMu.Unlock()
		}()
	}
	if err := call.wait(ctx); err != nil {
		cacheTrace(ctx, "article-resolve", parseOutcome(err), call.task, 0, 0)
		return "", err
	}
	cacheTrace(ctx, "article-resolve", parseOutcome(call.err), call.task, 0, 0)
	return call.id, call.err
}

func NeedsMore(tweet *model.Tweet, view model.View) bool {
	if tweet == nil {
		return false
	}
	return (tweet.Translation == "" && translate.ShouldTranslate(tweet.Text, tweet.Lang)) ||
		(!view.NoSon && (tweet.Quote != nil || tweet.QuoteUnavailable || tweet.QuoteOmitted > 0)) ||
		(!view.NoFather && tweet.ReplyingTo != nil)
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
	for i := range copyTweet.Media {
		copyTweet.Media[i].Qualities = append([]model.Quality(nil), copyTweet.Media[i].Qualities...)
	}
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
	copyTweet.Quote = clone(tweet.Quote)
	copyTweet.Parent = clone(tweet.Parent)
	return &copyTweet
}
