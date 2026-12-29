package service

import (
	"time"
	"unsafe"

	"xpost/internal/model"
)

const (
	baseCacheBytes    = 16 << 20
	baseEntryBytes    = 512 << 10
	fullCacheBytes    = 32 << 20
	fullEntryBytes    = 2 << 20
	articleCacheBytes = 8 << 20
	articleEntryBytes = 512 << 10
)

// CacheStats reports estimated retained bytes and lifetime counts. Shared
// backing storage is charged to each owner; these are budgets, not heap RSS.
type CacheStats struct {
	Bytes, Items                   int
	Hits, Misses, Expired, Evicted uint64
	Oversize                       uint64
}

// boundedCache uses the caller's lock. Reads remove expired entries and move
// hits to the front. Admission evicts least-recently-used entries until both
// limits fit; a value too large to admit does not evict anything else.
type boundedCache[K comparable, V any] struct {
	entries                     map[K]*cacheItem[K, V]
	newest, oldest              *cacheItem[K, V]
	maxItems, maxBytes, maxItem int
	stats                       CacheStats
}

type cacheItem[K comparable, V any] struct {
	key          K
	value        V
	at           time.Time
	ttl          time.Duration
	weight       int
	newer, older *cacheItem[K, V]
}

func newBoundedCache[K comparable, V any](items, bytes, item int) boundedCache[K, V] {
	return boundedCache[K, V]{entries: make(map[K]*cacheItem[K, V]), maxItems: items, maxBytes: bytes, maxItem: item}
}

func (c *boundedCache[K, V]) get(key K, now time.Time) (value V, age time.Duration, ok bool) {
	entry := c.entries[key]
	if entry != nil {
		age = now.Sub(entry.at)
		if entry.ttl == 0 || age < entry.ttl {
			c.stats.Hits++
			if entry != c.newest {
				c.unlink(entry)
				c.push(entry)
			}
			return entry.value, age, true
		}
		c.stats.Expired++
		c.remove(entry)
	}
	c.stats.Misses++
	return value, age, false
}

func (c *boundedCache[K, V]) put(key K, value V, payloadBytes int, now time.Time, ttl time.Duration) {
	const mapOverhead = 32 // Per-entry accounting for the map's key, pointer and buckets.
	weight := payloadBytes + int(unsafe.Sizeof(cacheItem[K, V]{})) + mapOverhead
	c.delete(key)
	if weight > min(c.maxItem, c.maxBytes) {
		c.stats.Oversize++
		return
	}
	for len(c.entries) >= c.maxItems || weight > c.maxBytes-c.stats.Bytes {
		c.remove(c.oldest)
		c.stats.Evicted++
	}
	entry := &cacheItem[K, V]{key: key, value: value, weight: weight, at: now, ttl: ttl}
	c.entries[key] = entry
	c.push(entry)
	c.stats.Bytes += weight
	c.stats.Items++
}

func (c *boundedCache[K, V]) delete(key K) {
	if entry := c.entries[key]; entry != nil {
		c.remove(entry)
	}
}

func (c *boundedCache[K, V]) clear() {
	clear(c.entries)
	c.newest, c.oldest = nil, nil
	c.stats.Bytes, c.stats.Items = 0, 0
}

func (c *boundedCache[K, V]) remove(entry *cacheItem[K, V]) {
	c.unlink(entry)
	delete(c.entries, entry.key)
	c.stats.Bytes -= entry.weight
	c.stats.Items--
}

func (c *boundedCache[K, V]) unlink(entry *cacheItem[K, V]) {
	if entry.newer != nil {
		entry.newer.older = entry.older
	} else {
		c.newest = entry.older
	}
	if entry.older != nil {
		entry.older.newer = entry.newer
	} else {
		c.oldest = entry.newer
	}
}

func (c *boundedCache[K, V]) push(entry *cacheItem[K, V]) {
	entry.newer, entry.older = nil, c.newest
	if c.newest != nil {
		c.newest.newer = entry
	} else {
		c.oldest = entry
	}
	c.newest = entry
}

// CacheStats snapshots the three weighted service caches without touching LRU order.
func (s *Service) CacheStats() (base, full, articleTranslation CacheStats) {
	s.baseMu.Lock()
	base = s.base.stats
	s.baseMu.Unlock()
	s.fullMu.Lock()
	full = s.fullEntries.stats
	s.fullMu.Unlock()
	s.translateMu.Lock()
	articleTranslation = s.translateResults.stats
	s.translateMu.Unlock()
	return
}

func blockBytes(blocks []model.ArticleBlock) int {
	size := cap(blocks) * int(unsafe.Sizeof(model.ArticleBlock{}))
	for _, block := range blocks {
		size += len(block.Type) + len(block.Text)
	}
	return size
}

func tweetBytes(tweet *model.Tweet) int {
	if tweet == nil {
		return 0
	}
	size := int(unsafe.Sizeof(*tweet)) + len(tweet.ID) + len(tweet.URL) + len(tweet.Text) +
		len(tweet.Translation) + len(tweet.CreatedAt) + len(tweet.Lang)
	author := tweet.Author
	size += len(author.ID) + len(author.Name) + len(author.ScreenName) + len(author.Avatar)
	if tweet.Views != nil {
		size += int(unsafe.Sizeof(*tweet.Views))
	}
	size += cap(tweet.Media) * int(unsafe.Sizeof(model.Media{}))
	for _, media := range tweet.Media {
		size += len(media.Type) + len(media.URL) + len(media.VideoURL) + len(media.DownloadURL) +
			len(media.HLSURL) + len(media.Thumb) + len(media.Alt) + cap(media.Qualities)*int(unsafe.Sizeof(model.Quality{}))
		for _, quality := range media.Qualities {
			size += len(quality.URL)
		}
	}
	if poll := tweet.Poll; poll != nil {
		size += int(unsafe.Sizeof(*poll)) + len(poll.EndsAt) + len(poll.Status) + cap(poll.Options)*int(unsafe.Sizeof(model.PollOption{}))
		for _, option := range poll.Options {
			size += len(option.Label)
		}
	}
	if article := tweet.Article; article != nil {
		size += int(unsafe.Sizeof(*article)) + len(article.ID) + len(article.Title) + len(article.PreviewText) +
			len(article.Cover) + len(article.URL) + len(article.TranslatedTitle) + len(article.TranslatedPreview) +
			blockBytes(article.Body) + blockBytes(article.Translation)
	}
	if note := tweet.CommunityNote; note != nil {
		size += int(unsafe.Sizeof(*note)) + len(note.Text)
	}
	if card := tweet.LinkCard; card != nil {
		size += int(unsafe.Sizeof(*card)) + len(card.URL) + len(card.Title) + len(card.Description) +
			len(card.Domain) + len(card.Image) + len(card.Kind) + len(card.Duration)
	}
	if reply := tweet.ReplyingTo; reply != nil {
		size += int(unsafe.Sizeof(*reply)) + len(reply.ID) + len(reply.ScreenName) + len(reply.DisplayName) + len(reply.URL)
	}
	return size + tweetBytes(tweet.Quote) + tweetBytes(tweet.Parent)
}
