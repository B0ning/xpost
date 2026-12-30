package dependency

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestMirrorAdmissionHasIndependentReservedPool(t *testing.T) {
	mirrorPool := &pools[Mirror]
	if len(mirrorPool.total) != 0 || len(mirrorPool.background) != 0 {
		t.Fatal("mirror pool is not empty at test start")
	}
	releases := make([]func(int), 0, 24)
	for range 20 {
		release, err := Mirror.Acquire(context.Background())
		if err != nil {
			t.Fatalf("interactive mirror slot: %v", err)
		}
		releases = append(releases, release)
	}
	for range 4 {
		release, err := Mirror.Acquire(Background(context.Background()))
		if err != nil {
			t.Fatalf("reserved mirror slot: %v", err)
		}
		releases = append(releases, release)
	}
	if len(mirrorPool.total) != 24 || len(mirrorPool.background) != 4 {
		t.Fatalf("mirror in flight total=%d background=%d, want 24/4", len(mirrorPool.total), len(mirrorPool.background))
	}
	providerRelease, err := Provider.Acquire(context.Background())
	if err != nil {
		t.Fatalf("mirror saturation blocked independent Provider pool: %v", err)
	}
	providerRelease(200)
	for _, release := range releases {
		release(200)
	}
	if len(mirrorPool.total) != 0 || len(mirrorPool.background) != 0 {
		t.Fatalf("mirror slots were not released: total=%d background=%d", len(mirrorPool.total), len(mirrorPool.background))
	}
}

func TestMixedProviderAdmissionKeepsReservedCapacityAndBoundedWait(t *testing.T) {
	pool := &pools[Provider]
	if len(pool.total) != 0 || len(pool.background) != 0 {
		t.Fatal("provider pool is not empty at test start")
	}
	beforeCount := pool.count.Load()
	before429 := pool.rateLimited.Load()
	beforeRejected := pool.rejected.Load()
	type held struct {
		release func(int)
		started time.Time
	}
	active := make([]held, 0, 12)
	for range 10 {
		release, err := Provider.Acquire(context.Background())
		if err != nil {
			t.Fatalf("interactive provider slot: %v", err)
		}
		active = append(active, held{release: release, started: time.Now()})
	}
	for range 2 {
		release, err := Provider.Acquire(Background(context.Background()))
		if err != nil {
			t.Fatalf("reserved background provider slot: %v", err)
		}
		active = append(active, held{release: release, started: time.Now()})
	}
	if len(pool.total) != 12 || len(pool.background) != 2 {
		t.Fatalf("in flight total=%d background=%d, want 12/2", len(pool.total), len(pool.background))
	}
	if _, err := Provider.Acquire(Background(context.Background())); !errors.Is(err, ErrLimit) {
		t.Fatalf("background sublimit error = %v, want ErrLimit", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := Provider.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("saturated interactive admission error = %v, want caller deadline", err)
	}
	time.Sleep(2 * time.Millisecond)
	latencies := make([]time.Duration, 0, len(active))
	for index, item := range active {
		latencies = append(latencies, time.Since(item.started))
		status := 200
		if index == 0 {
			status = 429
		}
		item.release(status)
	}
	if len(pool.total) != 0 || len(pool.background) != 0 {
		t.Fatalf("released pool remains occupied: total=%d background=%d", len(pool.total), len(pool.background))
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p95 := latencies[(len(latencies)*95+99)/100-1]
	if p95 >= 500*time.Millisecond {
		t.Fatalf("mixed admission P95 = %s, exceeds bounded wait", p95)
	}
	if got := pool.count.Load() - beforeCount; got != 12 {
		t.Fatalf("completed dependency observations = %d, want 12", got)
	}
	if got := pool.rateLimited.Load() - before429; got != 1 {
		t.Fatalf("remote 429 observations = %d, want 1", got)
	}
	if got := pool.rejected.Load() - beforeRejected; got != 1 {
		t.Fatalf("admission rejections = %d, want one background sublimit rejection", got)
	}
	var metrics strings.Builder
	WritePrometheus(&metrics)
	for _, want := range []string{
		`xpost_dependency_in_flight{dependency="provider"} 0`,
		`xpost_dependency_remote_429_total{dependency="provider"}`,
		`xpost_dependency_duration_seconds_count{dependency="provider"} ` + fmt.Sprint(beforeCount+12),
	} {
		if !strings.Contains(metrics.String(), want) {
			t.Fatalf("dependency metrics missing %q:\n%s", want, metrics.String())
		}
	}
	t.Logf("mixed Provider admission: max_in_flight=12 background_reserved=2 wait_budget=500ms observed_p95=%s", p95)
}
