package app

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	maxCardFailureEntries = 500
	maxCardVersions       = 512
)

// Invalidation and flight publication use the same lock, including across
// the service invalidation, so a new card cannot start with the old parse.
func (s *server) invalidateTweet(id string) {
	s.cardMu.Lock()
	defer s.cardMu.Unlock()
	s.cfg.Tweets.Invalidate(id)
	s.invalidateCardsLocked(id)
}

func (s *server) invalidateCardsLocked(id string) {
	for key, call := range s.flights {
		if cardBelongsTo(key, id) {
			delete(s.flights, key)
			call.cancel()
		}
	}
	deleteCardVariants(s.cards, id)
	deleteCardVariants(s.linkPanels, id)
	deleteCardVariants(s.covers, id)
	deleteCardVariants(s.fails, id)
	s.cardRefresh++
	if len(s.cardVersions) == maxCardVersions {
		// Advance the floor rather than reuse a URL cached for an evicted ID.
		clear(s.cardVersions)
		s.cardFloor = s.cardRefresh
	}
	if s.cardVersions == nil {
		s.cardVersions = make(map[string]uint64)
	}
	s.cardVersions[id] = s.cardRefresh
}

func deleteCardVariants[V any](m map[string]V, id string) {
	for key := range m {
		if cardBelongsTo(key, id) {
			delete(m, key)
		}
	}
}

func cardBelongsTo(key, id string) bool {
	owner, _, _ := strings.Cut(key, "#")
	return owner == id
}

func (s *server) syncCardRevisionLocked() {
	if s.cfg.Tweets == nil {
		return
	}
	t := s.cfg.Tweets.Translator()
	if t == nil {
		return
	}
	revision := t.Revision()
	if revision <= s.cardRevision {
		return
	}
	s.cardRevision = revision
	for _, call := range s.flights {
		call.cancel()
	}
	clear(s.flights)
	clear(s.cards)
	clear(s.linkPanels)
	clear(s.covers)
	clear(s.fails)
}

func (s *server) cardVersion(id string) string {
	s.cardMu.Lock()
	s.syncCardRevisionLocked()
	revision, generation := s.cardRevision, max(s.cardFloor, s.cardVersions[id])
	s.cardMu.Unlock()
	if generation != 0 {
		return strconv.FormatUint(revision, 36) + "-" + strconv.FormatInt(s.cfg.StartedAt.UnixNano(), 36) + "-" + strconv.FormatUint(generation, 36)
	}
	if revision != 0 {
		return strconv.FormatUint(revision, 36)
	}
	return ""
}

func (s *server) finishCard(key string, call *cardCall, cache map[string]*cardEntry, maxEntries int, maxBytes int64, entry *cardEntry, err error, coolDown bool) {
	s.cardMu.Lock()
	defer s.cardMu.Unlock()
	defer close(call.done)
	s.syncCardRevisionLocked()
	if s.flights[key] != call {
		// The predecessor still wakes its own waiters, never the successor's.
		call.err = context.Canceled
		if call.releaseFair != nil {
			call.releaseFair()
			call.releaseFair = nil
		}
		close(call.done)
		return
	}
	delete(s.flights, key)
	call.entry, call.err = entry, err
	if err != nil {
		if coolDown {
			s.rememberFailure(key, err)
		}
	} else if !entry.noStore {
		putCardCacheEntry(cache, key, entry, maxEntries, maxBytes, time.Now())
	}
	// Publish the completed cache/result and release the card fairness token
	// before waking waiters. A waiter can immediately request cover=1 and must
	// not see the predecessor's token as still occupied.
	if call.releaseFair != nil {
		call.releaseFair()
		call.releaseFair = nil
	}
	close(call.done)
}

func cardOutcome(err error) string {
	switch {
	case err == nil:
		return "ready"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "failed"
	}
}
