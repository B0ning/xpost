package dependency_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/dependency"
	"xpost/internal/provider"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

type operationResult struct {
	duration time.Duration
	err      error
}

func TestMixedUpstreamAndProviderHTTPAdmission(t *testing.T) {
	mirrorArrived := make(chan struct{}, 24)
	mirrorRelease := make(chan struct{})
	var mirrorReleaseOnce sync.Once
	var mirrorActive, mirrorMax atomic.Int32
	mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active := mirrorActive.Add(1)
		defer mirrorActive.Add(-1)
		for old := mirrorMax.Load(); active > old && !mirrorMax.CompareAndSwap(old, active); old = mirrorMax.Load() {
		}
		select {
		case mirrorArrived <- struct{}{}:
		default:
		}
		select {
		case <-mirrorRelease:
			w.Header().Set("content-type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":{"id":%q,"text":"hello","author":{"screen_name":"alice"}}}`, strings.TrimPrefix(r.URL.Path, "/2/status/"))
		case <-time.After(time.Second):
			http.Error(w, "mirror wait expired", http.StatusGatewayTimeout)
		}
	}))
	defer func() {
		mirrorReleaseOnce.Do(func() { close(mirrorRelease) })
		mirrorServer.Close()
	}()
	mirror := upstream.New(upstream.Config{
		FXBase: mirrorServer.URL, VXBase: mirrorServer.URL, FXFallback: mirrorServer.URL,
		Timeout: time.Second, HTTPClient: mirrorServer.Client(),
	})

	providerArrived := make(chan struct{}, 16)
	providerRelease := make(chan struct{})
	var providerReleaseOnce sync.Once
	var providerActive, providerMax atomic.Int32
	var provider429 atomic.Int32
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active := providerActive.Add(1)
		defer providerActive.Add(-1)
		for old := providerMax.Load(); active > old && !providerMax.CompareAndSwap(old, active); old = providerMax.Load() {
		}
		body, _ := io.ReadAll(r.Body)
		providerArrived <- struct{}{}
		select {
		case <-providerRelease:
		case <-r.Context().Done():
			return
		}
		if strings.Contains(string(body), "limited-provider-source") && provider429.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"这是中文结果。"}}]}`)
	}))
	defer func() {
		providerReleaseOnce.Do(func() { close(providerRelease) })
		providerServer.Close()
	}()
	keyBytes := make([]byte, 32)
	for index := range keyBytes {
		keyBytes[index] = byte(index + 1)
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	store, err := provider.NewFileStore(provider.StoreOptions{
		Path: filepath.Join(t.TempDir(), "providers.json"), Key: key, AllowPrivateBase: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	apiKey := "fixture"
	_, err = store.Save(context.Background(), provider.ConfigInput{
		Providers: []provider.ProviderInput{{
			ID: "fixture", Name: "Fixture", Enabled: true, BaseURL: providerServer.URL,
			Model: "fixture-model", APIKey: &apiKey, TimeoutMS: 1000, MaxAttempts: 1, Temperature: provider.DefaultTemperature,
		}},
		Groups: []provider.Group{{ID: "default", Name: "Default", Enabled: true, ProviderIDs: []string{"fixture"}}},
	}, store.Snapshot().Revision())
	if err != nil {
		t.Fatal(err)
	}
	translator := translate.New(translate.Config{Providers: store})
	provider429Before := providerRateLimitMetric(t)

	results := make(chan operationResult, 37)
	startMirror := func(index int, background bool) {
		ctx := context.Background()
		if background {
			ctx = dependency.Background(ctx)
		}
		go func() {
			started := time.Now()
			_, err := mirror.FetchStatus(ctx, fmt.Sprint(200000+index))
			results <- operationResult{duration: time.Since(started), err: err}
		}()
	}
	startProvider := func(index int, background bool, source string) {
		ctx := context.Background()
		if background {
			ctx = dependency.Background(ctx)
		}
		go func() {
			started := time.Now()
			_, err := translator.Translate(ctx, fmt.Sprintf("%s-%d", source, index))
			results <- operationResult{duration: time.Since(started), err: err}
		}()
	}

	for index := range 24 {
		startMirror(index, index < 4)
	}
	for range 24 {
		select {
		case <-mirrorArrived:
		case <-time.After(2 * time.Second):
			t.Fatal("real Mirror requests did not reach the 24-slot bound")
		}
	}
	mirrorCtx, cancelMirror := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancelMirror()
	mirrorStarted := time.Now()
	_, mirrorLimitErr := mirror.FetchStatus(dependency.Background(mirrorCtx), "299999")
	mirrorWait := time.Since(mirrorStarted)
	if mirrorLimitErr == nil || mirrorWait >= 500*time.Millisecond {
		t.Fatalf("25th Mirror background request err=%v waited=%s", mirrorLimitErr, mirrorWait)
	}

	for index := range 12 {
		source := "mixed-provider-source"
		if index == 0 {
			source = "limited-provider-source"
		}
		startProvider(index, index < 2, source)
	}
	for range 12 {
		select {
		case <-providerArrived:
		case <-time.After(2 * time.Second):
			providerReleaseOnce.Do(func() { close(providerRelease) })
			t.Fatal("real Provider requests did not reach the 12-slot bound")
		}
	}
	providerCtx, cancelProvider := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancelProvider()
	providerStarted := time.Now()
	_, providerLimitErr := translator.Translate(dependency.Background(providerCtx), "background-provider-over-limit")
	providerWait := time.Since(providerStarted)
	if providerLimitErr == nil || providerWait >= 500*time.Millisecond {
		t.Fatalf("13th Provider background request err=%v waited=%s", providerLimitErr, providerWait)
	}
	providerCancelCtx, cancelProviderWait := context.WithTimeout(context.Background(), 20*time.Millisecond)
	providerCancelStarted := time.Now()
	_, providerCancelErr := translator.Translate(providerCancelCtx, "foreground-provider-over-limit")
	providerCancelWait := time.Since(providerCancelStarted)
	cancelProviderWait()
	if providerCancelErr == nil || providerCancelWait >= 500*time.Millisecond {
		t.Fatalf("canceled foreground Provider waiter err=%v waited=%s", providerCancelErr, providerCancelWait)
	}

	providerReleaseOnce.Do(func() { close(providerRelease) })
	mirrorReleaseOnce.Do(func() { close(mirrorRelease) })
	latencies := make([]time.Duration, 0, 36)
	for range 36 {
		select {
		case result := <-results:
			latencies = append(latencies, result.duration)
		case <-time.After(2 * time.Second):
			t.Fatal("mixed HTTP workload did not drain")
		}
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p95 := latencies[(len(latencies)*95+99)/100-1]
	provider429After := providerRateLimitMetric(t)
	if mirrorMax.Load() > 24 || providerMax.Load() > 12 || p95 >= 500*time.Millisecond || provider429.Load() != 1 || provider429After-provider429Before != 1 {
		t.Fatalf("mixed HTTP limits mirror=%d provider=%d P95=%s provider_429=%d metric_delta=%d", mirrorMax.Load(), providerMax.Load(), p95, provider429.Load(), provider429After-provider429Before)
	}
	t.Logf("mixed live HTTP workload: mirror_max=%d provider_max=%d P95=%s provider_429=%d rejected_background_mirror_wait=%s rejected_background_provider_wait=%s canceled_foreground_provider_wait=%s",
		mirrorMax.Load(), providerMax.Load(), p95, provider429.Load(), mirrorWait, providerWait, providerCancelWait)
}

func providerRateLimitMetric(t *testing.T) int64 {
	t.Helper()
	const prefix = `xpost_dependency_remote_429_total{dependency="provider"} `
	var metrics strings.Builder
	dependency.WritePrometheus(&metrics)
	for _, line := range strings.Split(metrics.String(), "\n") {
		if strings.HasPrefix(line, prefix) {
			value, err := strconv.ParseInt(strings.TrimPrefix(line, prefix), 10, 64)
			if err != nil {
				t.Fatalf("parse Provider 429 metric: %v", err)
			}
			return value
		}
	}
	t.Fatal("Provider 429 metric missing")
	return -1
}
