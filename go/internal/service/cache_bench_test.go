package service

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"xpost/internal/model"
)

// Same hot/tail workload used for the baseline: 192 hot reads, 96 distinct
// keys, one big response, one controlled expiration, and 16 entry slots.
func BenchmarkBaseCacheHotTail(b *testing.B) {
	const size = 96
	ids := make([]string, size)
	posts := make([]*model.Tweet, size)
	for i := range posts {
		ids[i] = strconv.Itoa(i)
		length := 512 + i*1536
		if i == 0 {
			length = 2 << 20
		}
		posts[i] = &model.Tweet{ID: ids[i], Text: strings.Repeat("x", length)}
	}
	var hits, expires, evictions, oversize, bytes uint64
	var peakPayload, endPayload int
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		cache := newBoundedCache[string, cacheEntry](16, baseCacheBytes, baseEntryBytes)
		now := time.Unix(1, 0)
		for i, id := range ids {
			if i == size/2 {
				cache.entries[ids[1]].at = now.Add(-2 * time.Minute)
			}
			for _, j := range []int{1, 2} {
				if _, _, ok := cache.get(ids[j], now); !ok {
					cache.put(ids[j], cacheEntry{tweet: posts[j]}, len(ids[j])+tweetBytes(posts[j]), now, time.Minute)
				}
			}
			if i != 1 && i != 2 {
				cache.put(id, cacheEntry{tweet: posts[i]}, len(id)+tweetBytes(posts[i]), now, time.Minute)
			}
			if b.N == 1 {
				payload := 0
				for key, entry := range cache.entries {
					payload += len(key) + len(entry.value.tweet.Text)
				}
				peakPayload = max(peakPayload, payload)
			}
		}
		for key, entry := range cache.entries {
			endPayload += len(key) + len(entry.value.tweet.Text)
		}
		hits += cache.stats.Hits
		expires += cache.stats.Expired
		evictions += cache.stats.Evicted
		oversize += cache.stats.Oversize
		bytes += uint64(cache.stats.Bytes)
	}
	b.ReportMetric(float64(hits)/float64(b.N), "hot-hits/op")
	b.ReportMetric(float64(expires)/float64(b.N), "expired/op")
	b.ReportMetric(float64(evictions)/float64(b.N), "evicted/op")
	b.ReportMetric(float64(oversize)/float64(b.N), "oversize/op")
	b.ReportMetric(float64(bytes)/float64(b.N), "estimated-B/op")
	b.ReportMetric(float64(endPayload)/float64(b.N), "payload-B/op")
	if peakPayload != 0 {
		b.ReportMetric(float64(peakPayload), "peak-payload-B")
	}
}
