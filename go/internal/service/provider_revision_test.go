package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/model"
	"xpost/internal/provider"
	"xpost/internal/upstream"
)

func serviceProviderStore(t *testing.T) *provider.FileStore {
	t.Helper()
	var raw [32]byte
	for i := range raw {
		raw[i] = byte(i + 31)
	}
	store, err := provider.NewFileStore(provider.StoreOptions{
		Path:             filepath.Join(t.TempDir(), "providers.json"),
		Key:              base64.StdEncoding.EncodeToString(raw[:]),
		AllowPrivateBase: true,
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	return store
}

func saveServiceProvider(t *testing.T, store *provider.FileStore, baseURL, modelName string) {
	t.Helper()
	key := "provider-key"
	input := provider.ConfigInput{
		Providers: []provider.ProviderInput{{
			ID: "p", Name: "Provider P", Enabled: true, BaseURL: baseURL + "/v1",
			Model: modelName, APIKey: &key, TimeoutMS: 2000, MaxAttempts: 2, Temperature: 0.4,
		}},
		Groups: []provider.Group{{ID: "g", Name: "g", Enabled: true, ProviderIDs: []string{"p"}}},
	}
	if _, err := store.Save(context.Background(), input, store.Snapshot().Revision()); err != nil {
		t.Fatalf("Save provider config: %v", err)
	}
}

func serviceProviderServer(t *testing.T) (*httptest.Server, func(string) int) {
	t.Helper()
	var mu sync.Mutex
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		calls[payload.Model]++
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		content := "第二版服务中文译文。"
		if payload.Model == "v1" {
			content = "第一版服务中文译文。"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		})
	}))
	t.Cleanup(server.Close)
	return server, func(modelName string) int {
		mu.Lock()
		defer mu.Unlock()
		return calls[modelName]
	}
}

func TestProviderRevisionInvalidatesServiceCaches(t *testing.T) {
	providerServer, providerCalls := serviceProviderServer(t)
	var upstreamCalls atomic.Int32
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":{"id":"1","text":"Provider revision source sentence.","lang":"en","author":{"name":"Alice","screen_name":"alice"}}}`))
	}))
	defer upstreamServer.Close()
	store := serviceProviderStore(t)
	saveServiceProvider(t, store, providerServer.URL, "v1")
	svc := New(Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		Providers:  store,
		FullBudget: 5 * time.Second,
	})

	first, err := svc.Full(context.Background(), "1")
	if err != nil || first.Translation != "第一版服务中文译文。" {
		t.Fatalf("first Full = %#v, err=%v", first, err)
	}
	second, err := svc.Full(context.Background(), "1")
	if err != nil || second.Translation != "第一版服务中文译文。" {
		t.Fatalf("cached Full = %#v, err=%v", second, err)
	}
	if providerCalls("v1") != 1 {
		t.Fatalf("v1 provider calls before revision = %d, want 1", providerCalls("v1"))
	}

	saveServiceProvider(t, store, providerServer.URL, "v2")
	third, err := svc.Full(context.Background(), "1")
	if err != nil || third.Translation != "第二版服务中文译文。" {
		t.Fatalf("post-revision Full = %#v, err=%v", third, err)
	}
	if providerCalls("v1") != 1 || providerCalls("v2") != 1 {
		t.Fatalf("provider calls v1=%d v2=%d, want 1/1", providerCalls("v1"), providerCalls("v2"))
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream base was needlessly refetched: %d", upstreamCalls.Load())
	}
	// The full cache is repopulated with the revision-2 translation.
	fourth, err := svc.Full(context.Background(), "1")
	if err != nil || fourth.Translation != "第二版服务中文译文。" {
		t.Fatalf("cached post-revision Full = %#v, err=%v", fourth, err)
	}
	if providerCalls("v2") != 1 {
		t.Fatalf("v2 provider calls after cache reuse = %d, want 1", providerCalls("v2"))
	}
}

func TestProviderRevisionRetriesStaleFullFlight(t *testing.T) {
	var v1Calls, v2Calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload.Model == "v1" {
			v1Calls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"旧版本中文译文。"}}]}`))
			return
		}
		v2Calls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"新版本中文译文。"}}]}`))
	}))
	t.Cleanup(providerServer.Close)
	t.Cleanup(unblock)
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":{"id":"1","text":"Revision race source sentence.","lang":"en","author":{"name":"Alice","screen_name":"alice"}}}`))
	}))
	defer upstreamServer.Close()
	store := serviceProviderStore(t)
	saveServiceProvider(t, store, providerServer.URL, "v1")
	svc := New(Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		Providers:  store,
		FullBudget: 5 * time.Second,
	})
	type fullResult struct {
		tweet *model.Tweet
		err   error
	}
	oldDone := make(chan fullResult, 1)
	go func() {
		tweet, err := svc.Full(context.Background(), "1")
		oldDone <- fullResult{tweet: tweet, err: err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("old provider request did not start")
	}
	saveServiceProvider(t, store, providerServer.URL, "v2")
	fresh, err := svc.Full(context.Background(), "1")
	if err != nil || fresh.Translation != "新版本中文译文。" {
		t.Fatalf("new revision Full = %#v, err=%v", fresh, err)
	}
	unblock()
	select {
	case got := <-oldDone:
		if got.err != nil || got.tweet == nil || got.tweet.Translation != "新版本中文译文。" {
			t.Fatalf("old full waiter = %#v, err=%v; want retried new revision", got.tweet, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old full request did not retry and finish")
	}
	if v1Calls.Load() != 1 || v2Calls.Load() != 1 {
		t.Fatalf("provider calls v1=%d v2=%d, want 1/1", v1Calls.Load(), v2Calls.Load())
	}
}

func TestProviderRevisionInvalidatesArticleTranslationCache(t *testing.T) {
	providerServer, providerCalls := serviceProviderServer(t)
	store := serviceProviderStore(t)
	saveServiceProvider(t, store, providerServer.URL, "v1")
	svc := New(Config{Providers: store, FullBudget: 5 * time.Second})
	article := &model.Article{
		ID:   "article-provider-revision",
		Body: []model.ArticleBlock{{Type: "p", Text: "Article revision source sentence."}},
	}
	svc.TranslateArticle(context.Background(), article)
	if len(article.Translation) != 1 || article.Translation[0].Text != "第一版服务中文译文。" {
		t.Fatalf("v1 article translation = %#v", article.Translation)
	}
	clone := &model.Article{ID: article.ID, Body: append([]model.ArticleBlock(nil), article.Body...)}
	svc.TranslateArticle(context.Background(), clone)
	if providerCalls("v1") != 1 {
		t.Fatalf("v1 calls after cached article = %d, want 1", providerCalls("v1"))
	}
	saveServiceProvider(t, store, providerServer.URL, "v2")
	after := &model.Article{ID: article.ID, Body: append([]model.ArticleBlock(nil), article.Body...)}
	svc.TranslateArticle(context.Background(), after)
	if len(after.Translation) != 1 || after.Translation[0].Text != "第二版服务中文译文。" {
		t.Fatalf("post-revision article translation = %#v", after.Translation)
	}
	if providerCalls("v1") != 1 || providerCalls("v2") != 1 {
		t.Fatalf("article provider calls v1=%d v2=%d, want 1/1", providerCalls("v1"), providerCalls("v2"))
	}
}
