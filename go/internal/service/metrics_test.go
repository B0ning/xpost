package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"xpost/internal/metrics"
	"xpost/internal/model"
	"xpost/internal/translate"
	"xpost/internal/upstream"
)

func TestServiceCountsUpstreamNotFoundFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()
	svc := New(Config{Upstream: upstream.New(upstream.Config{
		FXBase: server.URL, VXBase: server.URL, FXFallback: server.URL,
		Timeout: time.Second, HTTPClient: server.Client(),
	})})
	before := metrics.UpstreamFailureCount(metrics.UpstreamStatus, metrics.ReasonNotFound)
	if _, err := svc.Base(context.Background(), "123"); !errors.Is(err, upstream.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if got := metrics.UpstreamFailureCount(metrics.UpstreamStatus, metrics.ReasonNotFound); got != before+1 {
		t.Fatalf("upstream not_found count = %d, want %d", got, before+1)
	}
}

func TestServiceCountsTranslationFailures(t *testing.T) {
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"status":{"id":"1","text":"English post that must be translated.","lang":"en","author":{"name":"Alice","screen_name":"alice"}}}`)
	}))
	defer upstreamServer.Close()
	translatorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer translatorServer.Close()

	svc := New(Config{
		Upstream: upstream.New(upstream.Config{
			FXBase: upstreamServer.URL, VXBase: upstreamServer.URL, FXFallback: upstreamServer.URL,
			Timeout: time.Second, HTTPClient: upstreamServer.Client(),
		}),
		Translator: translate.New(translate.Config{
			Base: translatorServer.URL, Key: "k", Model: "m",
			Timeout: time.Second, Client: translatorServer.Client(),
		}),
		FullBudget: 5 * time.Second,
	})
	beforeTweet := metrics.TranslateFailureCount(metrics.TranslateTweet, metrics.ReasonError)
	if _, err := svc.Full(context.Background(), "1"); err != nil {
		t.Fatalf("full: %v", err)
	}
	if got := metrics.TranslateFailureCount(metrics.TranslateTweet, metrics.ReasonError); got != beforeTweet+1 {
		t.Fatalf("tweet translation failures = %d, want %d", got, beforeTweet+1)
	}

	beforeArticle := metrics.TranslateFailureCount(metrics.TranslateArticle, metrics.ReasonError)
	svc.TranslateArticle(context.Background(), &model.Article{
		ID:    "123456",
		Title: "English title",
		Body:  []model.ArticleBlock{{Type: "unstyled", Text: "English paragraph."}},
	})
	if got := metrics.TranslateFailureCount(metrics.TranslateArticle, metrics.ReasonError); got != beforeArticle+2 {
		t.Fatalf("article translation failures = %d, want %d (body + title)", got, beforeArticle+2)
	}
}
