package translate

import (
	"context"
	"strings"
	"testing"
)

func TestCacheStatsExposeBoundedHitMissAndBytes(t *testing.T) {
	tr := New(Config{Base: "https://provider.example/v1", Key: "key", Model: "m"})
	tr.mu.Lock()
	tr.cache["source"] = "译文"
	tr.cacheBytes = len("source") + len("译文")
	tr.mu.Unlock()
	if _, err := tr.Translate(context.Background(), "source"); err != nil {
		// The manually seeded value is not an externally observable cache setup;
		// this only exercises the bounded accounting surface below.
		t.Fatal(err)
	}
	stats := tr.CacheStats()
	if stats.Bytes < len("source")+len("译文") || stats.Hits == 0 {
		t.Fatalf("cache stats = %+v", stats)
	}
}

func TestProtectedTextRoundTripsExactly(t *testing.T) {
	masked, protected := maskProtectedText("请运行 `go test ./...`，以及\n```sh\necho secret\n```")
	if len(protected) != 2 || !strings.Contains(masked, "XPOST_PROTECTED_0") || !strings.Contains(masked, "XPOST_PROTECTED_1") {
		t.Fatalf("masked=%q protected=%q", masked, protected)
	}
	restored, err := restoreProtectedText(masked, protected)
	if err != nil || restored != "请运行 `go test ./...`，以及\n```sh\necho secret\n```" {
		t.Fatalf("restored=%q err=%v", restored, err)
	}
	if _, err := restoreProtectedText("[[XPOST_PROTECTED_1]] [[XPOST_PROTECTED_0]]", protected); err == nil {
		t.Fatal("reordered protected placeholders accepted")
	}
}
