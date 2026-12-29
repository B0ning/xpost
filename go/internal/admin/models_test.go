package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/provider"
)

type modelsUpstreamStats struct {
	hits        int
	method      string
	path        string
	host        string
	auth        string
	accept      string
	contentType string
	bodyLen     int
}

type modelsUpstream struct {
	server *httptest.Server

	mu          sync.Mutex
	status      int
	body        string
	redirect    string
	delay       time.Duration
	hits        int
	lastMethod  string
	lastPath    string
	lastHost    string
	lastAuth    string
	lastAccept  string
	lastType    string
	lastBodyLen int
}

func newModelsUpstream(t *testing.T) *modelsUpstream {
	t.Helper()
	upstream := &modelsUpstream{
		status: http.StatusOK,
		body:   `{"data":[]}`,
	}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		upstream.mu.Lock()
		upstream.hits++
		upstream.lastMethod = r.Method
		upstream.lastPath = r.URL.Path
		upstream.lastHost = r.Host
		upstream.lastAuth = r.Header.Get("Authorization")
		upstream.lastAccept = r.Header.Get("Accept")
		upstream.lastType = r.Header.Get("Content-Type")
		upstream.lastBodyLen = len(body)
		status := upstream.status
		responseBody := upstream.body
		redirect := upstream.redirect
		delay := upstream.delay
		upstream.mu.Unlock()

		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}
		if redirect != "" && r.URL.Path == "/v1/models" {
			http.Redirect(w, r, redirect, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, responseBody)
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *modelsUpstream) configure(status int, body string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status, u.body, u.redirect, u.delay = status, body, "", 0
	u.hits = 0
	u.lastMethod, u.lastPath, u.lastHost, u.lastAuth, u.lastAccept, u.lastType, u.lastBodyLen = "", "", "", "", "", "", 0
}

func (u *modelsUpstream) configureSlow(status int, body string, delay time.Duration) {
	u.configure(status, body)
	u.mu.Lock()
	u.delay = delay
	u.mu.Unlock()
}

func (u *modelsUpstream) configureRedirect(target string) {
	u.configure(http.StatusOK, `{"data":[{"id":"redirected-model"}]}`)
	u.mu.Lock()
	u.redirect = target
	u.mu.Unlock()
}

func (u *modelsUpstream) stats() modelsUpstreamStats {
	u.mu.Lock()
	defer u.mu.Unlock()
	return modelsUpstreamStats{
		hits: u.hits, method: u.lastMethod, path: u.lastPath, host: u.lastHost,
		auth: u.lastAuth, accept: u.lastAccept,
		contentType: u.lastType, bodyLen: u.lastBodyLen,
	}
}

type modelsStoreState struct {
	revision uint64
	data     []byte
	names    string
	backup   bool
}

func readModelsStoreState(t *testing.T, store *provider.FileStore) modelsStoreState {
	t.Helper()
	data, err := os.ReadFile(store.Path())
	if err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("read provider store: %v", err)
		}
		data = nil
	}
	entries, err := os.ReadDir(filepath.Dir(store.Path()))
	if err != nil {
		t.Fatalf("read provider store dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	_, backupErr := os.Stat(store.BackupPath())
	return modelsStoreState{
		revision: store.Snapshot().Revision(),
		data:     data,
		names:    strings.Join(names, "\n"),
		backup:   backupErr == nil,
	}
}

func assertModelsStoreUnchanged(t *testing.T, store *provider.FileStore, before modelsStoreState) {
	t.Helper()
	after := readModelsStoreState(t, store)
	if after.revision != before.revision {
		t.Fatalf("provider revision changed: %d -> %d", before.revision, after.revision)
	}
	if !bytes.Equal(after.data, before.data) {
		t.Fatal("provider store file changed during models fetch")
	}
	if after.names != before.names || after.backup != before.backup {
		t.Fatalf("provider store files changed: names=%q backup=%v", after.names, after.backup)
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(store.Path()), ".providers-*.tmp")); len(matches) != 0 {
		t.Fatalf("leftover provider temp files: %v", matches)
	}
}

func setupModelsServer(t *testing.T, store provider.ProviderStore, cfg Config) (*httptest.Server, *http.Client, string, *testClock) {
	t.Helper()
	cfg.Password = testAdminPassword
	if cfg.Store == nil && cfg.StoreErr == nil {
		cfg.Store = store
	}
	server, clock := startAdmin(t, cfg)
	client := newJarClient(t)
	csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
	if login.Status != http.StatusOK {
		t.Fatalf("login = %d body=%s", login.Status, login.Body)
	}
	return server, client, csrf, clock
}

func modelsEndpoint(base, id string) string {
	return base + "/admin/api/providers/" + id + "/models"
}

func TestProviderModelsSuccessNormalizationAndNoSideEffects(t *testing.T) {
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logs := captureLogs(t)
	apiKey := "sk-models-secret-one-12345"
	upstream := newModelsUpstream(t)

	longID := strings.Repeat("长", provider.MaxModelLength)
	tooLong := strings.Repeat("长", provider.MaxModelLength+1)
	payload := map[string]any{"data": []map[string]any{
		{"id": " gpt-4o-mini ", "owned_by": "vendor", "created": 1},
		{"id": "deepseek-chat"},
		{"id": " gpt-4o-mini "},
		{"id": "gpt-4o-mini"},
		{"id": ""},
		{"id": "   "},
		{"id": "bad\nid"},
		{"id": "bad\u0085id"},
		{"id": tooLong},
		{"id": longID},
		{"id": "safe", "owned_by": "ignored"},
		{"id": apiKey},
	}}
	upstream.configure(http.StatusOK, jsonBody(t, payload))

	store := newTestStore(t, true)
	saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
	before := readModelsStoreState(t, store)
	server, client, csrf, _ := setupModelsServer(t, store, Config{})

	response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
	if response.Status != http.StatusOK {
		t.Fatalf("models = %d body=%s", response.Status, response.Body)
	}
	assertAdminHeaders(t, response.Header)
	if got := response.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q", got)
	}
	var result ProviderModelsResponse
	if err := json.Unmarshal(response.Body, &result); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	want := []string{"gpt-4o-mini", "deepseek-chat", longID, "safe"}
	if result.ProviderID != "p1" || result.Count != len(want) || result.LatencyMS < 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
	for _, wantLog := range []string{
		`"msg":"provider models fetched"`,
		`"provider_id":"p1"`,
		`"model_count":4`,
		`"duration_ms":`,
	} {
		if !strings.Contains(logs.String(), wantLog) {
			t.Fatalf("models success log missing %q: %s", wantLog, logs.String())
		}
	}
	if strings.Join(result.Models, "\n") != strings.Join(want, "\n") {
		t.Fatalf("models = %#v, want %#v", result.Models, want)
	}
	body := string(response.Body)
	for _, forbidden := range []string{apiKey, "owned_by", "created", "upstream-secret-body", "Authorization", "Bearer"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("response leaked %q: %s", forbidden, body)
		}
	}
	stats := upstream.stats()
	if stats.hits != 1 || stats.method != http.MethodGet || stats.path != "/v1/models" ||
		stats.auth != "Bearer "+apiKey || stats.accept != "application/json" ||
		stats.contentType != "" || stats.bodyLen != 0 {
		t.Fatalf("upstream request = %+v", stats)
	}
	assertModelsStoreUnchanged(t, store, before)

	// Empty body and {} both succeed; data:[] returns an explicit empty array.
	upstream.configure(http.StatusOK, `{"data":[]}`)
	for _, requestBody := range []string{"", "{}"} {
		empty := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), requestBody, adminHeaders(server.URL, csrf))
		if empty.Status != http.StatusOK {
			t.Fatalf("empty list (%q) = %d body=%s", requestBody, empty.Status, empty.Body)
		}
		assertAdminHeaders(t, empty.Header)
		if !strings.Contains(string(empty.Body), `"models":[]`) || !strings.Contains(string(empty.Body), `"count":0`) {
			t.Fatalf("empty list body = %s", empty.Body)
		}
		var decoded ProviderModelsResponse
		if err := json.Unmarshal(empty.Body, &decoded); err != nil {
			t.Fatalf("decode empty list: %v", err)
		}
		if decoded.ProviderID != "p1" || decoded.Count != 0 || len(decoded.Models) != 0 || decoded.LatencyMS < 0 {
			t.Fatalf("empty list result = %+v", decoded)
		}
		assertModelsStoreUnchanged(t, store, before)
	}
	if got := logs.String(); strings.Contains(got, apiKey) {
		t.Fatalf("logs leaked api key: %s", got)
	}
}

func TestProviderModelsDraftFieldsForUnsavedAndSavedProviders(t *testing.T) {
	t.Run("unsaved provider uses draft base url api key and timeout", func(t *testing.T) {
		logs := captureLogs(t)
		draftKey := "sk-models-draft-unsaved-11111"
		upstream := newModelsUpstream(t)
		upstream.configure(http.StatusOK, `{"data":[{"id":"draft-model"}]}`)
		store := newTestStore(t, true)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{
			"base_url":   upstream.server.URL + "/v1",
			"api_key":    draftKey,
			"timeout_ms": 15000,
		})
		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "draft-new"), body, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("draft models = %d body=%s", response.Status, response.Body)
		}
		var result ProviderModelsResponse
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode models: %v", err)
		}
		if result.ProviderID != "draft-new" || result.Count != 1 || len(result.Models) != 1 || result.Models[0] != "draft-model" {
			t.Fatalf("draft models result = %+v", result)
		}
		if strings.Contains(string(response.Body), draftKey) {
			t.Fatalf("draft models response leaked key: %s", response.Body)
		}
		stats := upstream.stats()
		wantHost := strings.TrimPrefix(upstream.server.URL, "http://")
		if stats.hits != 1 || stats.method != http.MethodGet || stats.path != "/v1/models" ||
			stats.host != wantHost || stats.auth != "Bearer "+draftKey {
			t.Fatalf("draft upstream request = %+v, want host %q auth %q", stats, wantHost, "Bearer "+draftKey)
		}
		assertModelsStoreUnchanged(t, store, before)
		if got := logs.String(); strings.Contains(got, draftKey) {
			t.Fatalf("logs leaked draft key: %s", got)
		}
	})

	t.Run("saved provider draft base url and key override saved values", func(t *testing.T) {
		savedKey := "sk-models-saved-key-22222"
		draftKey := "sk-models-draft-key-33333"
		oldUpstream := newModelsUpstream(t)
		oldUpstream.configure(http.StatusOK, `{"data":[{"id":"old-model"}]}`)
		newUpstream := newModelsUpstream(t)
		newUpstream.configure(http.StatusOK, `{"data":[{"id":"new-model"}]}`)
		store := newTestStore(t, true)
		saveTestProvider(t, store, oldUpstream.server.URL, "test-model", savedKey)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{
			"base_url": newUpstream.server.URL + "/v1",
			"api_key":  draftKey,
		})
		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), body, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("draft override models = %d body=%s", response.Status, response.Body)
		}
		var result ProviderModelsResponse
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode models: %v", err)
		}
		if len(result.Models) != 1 || result.Models[0] != "new-model" {
			t.Fatalf("draft override models = %+v", result)
		}
		if stats := oldUpstream.stats(); stats.hits != 0 {
			t.Fatalf("saved upstream was contacted: %+v", stats)
		}
		stats := newUpstream.stats()
		if stats.hits != 1 || stats.path != "/v1/models" || stats.auth != "Bearer "+draftKey {
			t.Fatalf("draft override upstream request = %+v", stats)
		}
		assertModelsStoreUnchanged(t, store, before)
	})

	t.Run("origin change without api_key is rejected", func(t *testing.T) {
		savedKey := "sk-models-saved-fallback-44444"
		upstream := newModelsUpstream(t)
		upstream.configure(http.StatusOK, `{"data":[{"id":"saved-model"}]}`)
		other := newModelsUpstream(t)
		other.configure(http.StatusOK, `{"data":[{"id":"other-model"}]}`)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "test-model", savedKey)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{"base_url": other.server.URL + "/v2"})
		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), body, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusBadRequest, "INVALID_CONFIG", "validation")
		if !strings.Contains(string(response.Body), "origin changed") {
			t.Fatalf("origin change problem missing: %s", response.Body)
		}
		if stats := upstream.stats(); stats.hits != 0 {
			t.Fatalf("origin-change rejection contacted upstream: %+v", stats)
		}
	})

	t.Run("explicit empty api_key clears authorization", func(t *testing.T) {
		savedKey := "sk-models-saved-cleared-55555"
		upstream := newModelsUpstream(t)
		upstream.configure(http.StatusOK, `{"data":[{"id":"no-auth-model"}]}`)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "test-model", savedKey)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{"api_key": ""})
		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), body, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("empty key models = %d body=%s", response.Status, response.Body)
		}
		stats := upstream.stats()
		if stats.hits != 1 || stats.auth != "" {
			t.Fatalf("empty key upstream request = %+v", stats)
		}
	})

	t.Run("invalid draft base url rejected without upstream call", func(t *testing.T) {
		draftKey := "sk-models-invalid-url-key-66666"
		upstream := newModelsUpstream(t)
		upstream.configure(http.StatusOK, `{"data":[{"id":"m"}]}`)
		store := newTestStore(t, false)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		for _, base := range []string{"https://127.0.0.1/v1", "https://user:cred@example.com/v1"} {
			body := jsonBody(t, map[string]any{
				"base_url": base,
				"api_key":  draftKey,
			})
			response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "draft-new"), body, adminHeaders(server.URL, csrf))
			assertAPIError(t, response, http.StatusBadRequest, "INVALID_CONFIG", "validation")
			text := string(response.Body)
			for _, forbidden := range []string{draftKey, base, "cred@"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("validation response leaked %q: %s", forbidden, text)
				}
			}
		}
		if stats := upstream.stats(); stats.hits != 0 {
			t.Fatalf("invalid draft base contacted upstream: %+v", stats)
		}
		assertModelsStoreUnchanged(t, store, before)
	})

	t.Run("invalid draft timeout rejected without upstream call", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		upstream.configure(http.StatusOK, `{"data":[{"id":"m"}]}`)
		store := newTestStore(t, true)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		for _, timeoutMS := range []int{provider.MinTimeoutMS - 1, provider.MaxTimeoutMS + 1} {
			body := jsonBody(t, map[string]any{
				"base_url":   upstream.server.URL + "/v1",
				"timeout_ms": timeoutMS,
			})
			response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "draft-new"), body, adminHeaders(server.URL, csrf))
			assertAPIError(t, response, http.StatusBadRequest, "INVALID_CONFIG", "validation")
			if !strings.Contains(string(response.Body), "timeout_ms") {
				t.Fatalf("timeout problem missing: %s", response.Body)
			}
		}
		if stats := upstream.stats(); stats.hits != 0 {
			t.Fatalf("invalid draft timeout contacted upstream: %+v", stats)
		}
	})

	t.Run("draft timeout is still capped by handler timeout", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		upstream.configureSlow(http.StatusOK, `{"data":[]}`, 300*time.Millisecond)
		store := newTestStore(t, true)
		server, client, csrf, _ := setupModelsServer(t, store, Config{ProviderModelsTimeout: 50 * time.Millisecond})

		body := jsonBody(t, map[string]any{
			"base_url":   upstream.server.URL + "/v1",
			"timeout_ms": 60000,
		})
		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "draft-new"), body, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusGatewayTimeout, "MODELS_FETCH_FAILED", "timeout")
	})

	t.Run("draft key echoed in model id is suppressed", func(t *testing.T) {
		draftKey := "sk-models-draft-echo-77777"
		upstream := newModelsUpstream(t)
		upstream.configure(http.StatusOK, jsonBody(t, map[string]any{"data": []map[string]any{
			{"id": "prefix-" + draftKey + "-suffix"},
			{"id": draftKey},
			{"id": "clean-model"},
		}}))
		store := newTestStore(t, true)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{
			"base_url": upstream.server.URL + "/v1",
			"api_key":  draftKey,
		})
		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "draft-new"), body, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("echo models = %d body=%s", response.Status, response.Body)
		}
		var result ProviderModelsResponse
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(result.Models) != 1 || result.Models[0] != "clean-model" || strings.Contains(string(response.Body), draftKey) {
			t.Fatalf("echoed key not suppressed: %s", response.Body)
		}
		assertModelsStoreUnchanged(t, store, before)
	})

	t.Run("unknown provider without draft base url stays 404", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		store := newTestStore(t, true)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})
		for _, body := range []string{`{}`, `{"api_key":"sk-only-key"}`, `{"base_url":"  "}`} {
			response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "missing"), body, adminHeaders(server.URL, csrf))
			assertAPIError(t, response, http.StatusNotFound, "PROVIDER_NOT_FOUND", "not_found")
		}
		if stats := upstream.stats(); stats.hits != 0 {
			t.Fatalf("unknown provider contacted upstream: %+v", stats)
		}
	})
}

func TestProviderModelsNoKeyProvider(t *testing.T) {
	upstream := newModelsUpstream(t)
	upstream.configure(http.StatusOK, `{"data":[{"id":"local-model"}]}`)
	store := newTestStore(t, true)
	saveTestProvider(t, store, upstream.server.URL, "test-model", "")
	if saved, _ := store.Snapshot().Provider("p1"); saved.APIKey != "" {
		t.Fatal("expected provider without API key")
	}
	before := readModelsStoreState(t, store)
	server, client, csrf, _ := setupModelsServer(t, store, Config{})

	response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
	if response.Status != http.StatusOK {
		t.Fatalf("models without key = %d body=%s", response.Status, response.Body)
	}
	var result ProviderModelsResponse
	if err := json.Unmarshal(response.Body, &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(result.Models) != 1 || result.Models[0] != "local-model" {
		t.Fatalf("models = %+v", result)
	}
	stats := upstream.stats()
	if stats.hits != 1 || stats.method != http.MethodGet || stats.path != "/v1/models" || stats.auth != "" {
		t.Fatalf("no-key upstream request = %+v", stats)
	}
	assertModelsStoreUnchanged(t, store, before)
}

func TestProviderModelsUpstreamFailureClassification(t *testing.T) {
	logs := captureLogs(t)
	apiKey := "sk-models-secret-failure-67890"
	oversized := `{"data":[{"id":"` + strings.Repeat("a", MaxProviderModelsResponseBytes+100) + `"}]}`
	cases := []struct {
		name         string
		status       int
		body         string
		wantStatus   int
		wantCategory string
	}{
		{"401 auth", http.StatusUnauthorized, "upstream-secret-body", http.StatusBadGateway, "auth"},
		{"403 auth", http.StatusForbidden, "upstream-secret-body", http.StatusBadGateway, "auth"},
		{"429 upstream rate limit", http.StatusTooManyRequests, "upstream-secret-body", http.StatusBadGateway, "rate_limited"},
		{"500 http error", http.StatusInternalServerError, "upstream-secret-body", http.StatusBadGateway, "http_error"},
		{"503 http error", http.StatusServiceUnavailable, "upstream-secret-body", http.StatusBadGateway, "http_error"},
		{"malformed json", http.StatusOK, "not-json", http.StatusBadGateway, "invalid_response"},
		{"trailing garbage", http.StatusOK, `{"data":[]} trailing`, http.StatusBadGateway, "invalid_response"},
		{"missing data", http.StatusOK, `{}`, http.StatusBadGateway, "invalid_response"},
		{"data null", http.StatusOK, `{"data":null}`, http.StatusBadGateway, "invalid_response"},
		{"data object", http.StatusOK, `{"data":{}}`, http.StatusBadGateway, "invalid_response"},
		{"missing item id", http.StatusOK, `{"data":[{"owned_by":"vendor"}]}`, http.StatusBadGateway, "invalid_response"},
		{"non-string item id", http.StatusOK, `{"data":[{"id":123}]}`, http.StatusBadGateway, "invalid_response"},
		{"null item", http.StatusOK, `{"data":[null]}`, http.StatusBadGateway, "invalid_response"},
		{"oversized response", http.StatusOK, oversized, http.StatusBadGateway, "invalid_response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newModelsUpstream(t)
			upstream.configure(tc.status, tc.body)
			store := newTestStore(t, true)
			saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
			before := readModelsStoreState(t, store)
			server, client, csrf, _ := setupModelsServer(t, store, Config{})

			response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
			assertAPIError(t, response, tc.wantStatus, "MODELS_FETCH_FAILED", tc.wantCategory)
			body := string(response.Body)
			for _, forbidden := range []string{apiKey, "upstream-secret-body", "not-json", "owned_by", upstream.server.URL} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("error response leaked %q: %s", forbidden, body)
				}
			}
			if stats := upstream.stats(); stats.hits != 1 {
				t.Fatalf("upstream hits = %d, want exactly one attempt", stats.hits)
			}
			assertModelsStoreUnchanged(t, store, before)
		})
	}
	if got := logs.String(); strings.Contains(got, apiKey) || strings.Contains(got, "upstream-secret-body") {
		t.Fatalf("failure paths leaked secrets to logs: %s", got)
	} else if !strings.Contains(got, "provider models fetch failed") || strings.Contains(got, "http://") {
		t.Fatalf("failure log missing safe summary or leaked URL: %s", got)
	}
}

func TestProviderModelsTimeoutCanceledNetworkAndTimeoutSelection(t *testing.T) {
	apiKey := "sk-models-secret-timeout-24680"

	t.Run("timeout uses configured cap over provider timeout", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		upstream.configureSlow(http.StatusOK, `{"data":[]}`, 300*time.Millisecond)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
		server, client, csrf, _ := setupModelsServer(t, store, Config{ProviderModelsTimeout: 50 * time.Millisecond})

		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusGatewayTimeout, "MODELS_FETCH_FAILED", "timeout")
		if stats := upstream.stats(); stats.hits != 1 {
			t.Fatalf("upstream hits = %d, want no retry", stats.hits)
		}
	})

	t.Run("provider timeout smaller than cap", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		upstream.configureSlow(http.StatusOK, `{"data":[]}`, 300*time.Millisecond)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
		handler := New(Config{Password: testAdminPassword, Store: store, ProviderModelsTimeout: 5 * time.Second})
		snapshot := store.Snapshot()
		item, ok := snapshot.Provider("p1")
		if !ok {
			t.Fatal("missing provider")
		}
		item.TimeoutMS = 30
		result, category := handler.runProviderModels(context.Background(), snapshot, item)
		if category != "timeout" {
			t.Fatalf("category = %q, want timeout; result=%+v", category, result)
		}
		if stats := upstream.stats(); stats.hits != 1 {
			t.Fatalf("upstream hits = %d, want no retry", stats.hits)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		upstream.configureSlow(http.StatusOK, `{"data":[]}`, 300*time.Millisecond)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
		handler := New(Config{Password: testAdminPassword, Store: store})
		snapshot := store.Snapshot()
		item, _ := snapshot.Provider("p1")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, category := handler.runProviderModels(ctx, snapshot, item)
		if category != "canceled" {
			t.Fatalf("category = %q, want canceled; result=%+v", category, result)
		}
	})

	t.Run("network failure", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
		upstream.server.Close()
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusBadGateway, "MODELS_FETCH_FAILED", "network")
		assertModelsStoreUnchanged(t, store, before)
	})

	t.Run("default timeout constant", func(t *testing.T) {
		handler := New(Config{Password: testAdminPassword})
		if handler.providerModelsTimeout != DefaultProviderModelsTimeout ||
			DefaultProviderModelsTimeout != 8*time.Second {
			t.Fatalf("provider models timeout = %v", handler.providerModelsTimeout)
		}
	})
}

func TestProviderModelsRedirectsAndPrivateBasePolicy(t *testing.T) {
	apiKey := "sk-models-secret-redirect-13579"

	t.Run("same-origin redirect allowed", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		upstream.configureRedirect("/v1/models-final")
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("same-origin redirect = %d body=%s", response.Status, response.Body)
		}
		var result ProviderModelsResponse
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(result.Models) != 1 || result.Models[0] != "redirected-model" {
			t.Fatalf("models = %+v", result)
		}
		if stats := upstream.stats(); stats.hits != 2 || stats.path != "/v1/models-final" {
			t.Fatalf("redirect request stats = %+v", stats)
		}
	})

	t.Run("cross-origin redirect rejected", func(t *testing.T) {
		target := newModelsUpstream(t)
		target.configure(http.StatusOK, `{"data":[{"id":"target-model"}]}`)
		source := newModelsUpstream(t)
		source.configureRedirect(target.server.URL + "/v1/models")
		store := newTestStore(t, true)
		saveTestProvider(t, store, source.server.URL, "test-model", apiKey)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusBadGateway, "MODELS_FETCH_FAILED", "network")
		if stats := source.stats(); stats.hits != 1 {
			t.Fatalf("source hits = %d, want 1", stats.hits)
		}
		if stats := target.stats(); stats.hits != 0 {
			t.Fatalf("cross-origin redirect target was contacted: %+v", stats)
		}
		if strings.Contains(string(response.Body), apiKey) || strings.Contains(string(response.Body), "target-model") {
			t.Fatalf("redirect error leaked data: %s", response.Body)
		}
		assertModelsStoreUnchanged(t, store, before)
	})

	t.Run("private base rejected unless allowed", func(t *testing.T) {
		upstream := newModelsUpstream(t)
		store := newTestStore(t, false)
		key := apiKey
		_, err := store.Save(context.Background(), provider.ConfigInput{
			Providers: []provider.ProviderInput{{
				ID: "p1", Name: "Private", Enabled: true,
				BaseURL: upstream.server.URL + "/v1", Model: "test-model", APIKey: &key,
				TimeoutMS: 15000, MaxAttempts: 2, Temperature: 0.2,
			}},
			Groups: []provider.Group{{ID: "g1", Name: "Default", Enabled: true, ProviderIDs: []string{"p1"}}},
		}, 0)
		if err == nil {
			t.Fatal("private/loopback base was accepted without ALLOW_PRIVATE_AI_BASE")
		}
		if strings.Contains(err.Error(), apiKey) {
			t.Fatalf("validation error leaked api key: %v", err)
		}
		if store.Snapshot().Revision() != 0 {
			t.Fatalf("rejected private base changed revision: %d", store.Snapshot().Revision())
		}
		if stats := upstream.stats(); stats.hits != 0 {
			t.Fatalf("rejected private base made upstream request: %+v", stats)
		}
	})
}

func TestProviderModelsRequestValidationAuthAndRoutes(t *testing.T) {
	upstream := newModelsUpstream(t)
	upstream.configure(http.StatusOK, `{"data":[{"id":"m"}]}`)
	store := newTestStore(t, true)
	saveTestProvider(t, store, upstream.server.URL, "test-model", "sk-models-secret-route-11223")
	server, client, csrf, clock := setupModelsServer(t, store, Config{})
	url := modelsEndpoint(server.URL, "p1")

	unauth := doRequest(t, newJarClient(t), http.MethodPost, url, `{}`, adminHeaders(server.URL, csrf))
	assertAPIError(t, unauth, http.StatusUnauthorized, "UNAUTHENTICATED", "auth")

	cases := []struct {
		name    string
		method  string
		url     string
		body    string
		headers map[string]string
		status  int
		code    string
		cat     string
	}{
		{
			name: "missing origin and referer", method: http.MethodPost, url: url, body: `{}`,
			headers: map[string]string{"Content-Type": "application/json", "X-CSRF-Token": csrf},
			status:  http.StatusForbidden, code: "ORIGIN_FORBIDDEN", cat: "origin",
		},
		{
			name: "foreign origin", method: http.MethodPost, url: url, body: `{}`,
			headers: map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example", "X-CSRF-Token": csrf},
			status:  http.StatusForbidden, code: "ORIGIN_FORBIDDEN", cat: "origin",
		},
		{
			name: "missing csrf", method: http.MethodPost, url: url, body: `{}`,
			headers: map[string]string{"Content-Type": "application/json", "Origin": server.URL},
			status:  http.StatusForbidden, code: "CSRF_FAILED", cat: "csrf",
		},
		{
			name: "wrong csrf", method: http.MethodPost, url: url, body: `{}`,
			headers: map[string]string{"Content-Type": "application/json", "Origin": server.URL, "X-CSRF-Token": "wrong"},
			status:  http.StatusForbidden, code: "CSRF_FAILED", cat: "csrf",
		},
		{
			name: "missing content type", method: http.MethodPost, url: url, body: `{}`,
			headers: map[string]string{"Origin": server.URL, "X-CSRF-Token": csrf},
			status:  http.StatusUnsupportedMediaType, code: "UNSUPPORTED_MEDIA_TYPE", cat: "request",
		},
		{
			name: "wrong content type", method: http.MethodPost, url: url, body: `{}`,
			headers: map[string]string{"Content-Type": "text/plain", "Origin": server.URL, "X-CSRF-Token": csrf},
			status:  http.StatusUnsupportedMediaType, code: "UNSUPPORTED_MEDIA_TYPE", cat: "request",
		},
		{
			name: "malformed json", method: http.MethodPost, url: url, body: `{`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusBadRequest, code: "INVALID_JSON", cat: "request",
		},
		{
			name: "unknown field", method: http.MethodPost, url: url, body: `{"unexpected":true}`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusBadRequest, code: "INVALID_JSON", cat: "request",
		},
		{
			name: "array body", method: http.MethodPost, url: url, body: `[]`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusBadRequest, code: "INVALID_JSON", cat: "request",
		},
		{
			name: "null body", method: http.MethodPost, url: url, body: `null`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusBadRequest, code: "INVALID_JSON", cat: "request",
		},
		{
			name: "body too large", method: http.MethodPost, url: url,
			body:    `{` + strings.Repeat(" ", MaxRequestBodyBytes+256) + `}`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusRequestEntityTooLarge, code: "BODY_TOO_LARGE", cat: "request",
		},
		{
			name: "missing provider", method: http.MethodPost, url: modelsEndpoint(server.URL, "nope"), body: `{}`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusNotFound, code: "PROVIDER_NOT_FOUND", cat: "not_found",
		},
		{
			name: "unknown provider action", method: http.MethodPost, url: server.URL + "/admin/api/providers/p1/other", body: `{}`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusNotFound, code: "NOT_FOUND", cat: "not_found",
		},
		{
			name: "extra path segment", method: http.MethodPost, url: url + "/extra", body: `{}`,
			headers: adminHeaders(server.URL, csrf),
			status:  http.StatusNotFound, code: "NOT_FOUND", cat: "not_found",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := doRequest(t, client, tc.method, tc.url, tc.body, tc.headers)
			assertAPIError(t, response, tc.status, tc.code, tc.cat)
			if stats := upstream.stats(); stats.hits != 0 {
				t.Fatalf("invalid request contacted upstream: %+v", stats)
			}
		})
	}

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodOptions} {
		t.Run("method "+method, func(t *testing.T) {
			response := doRequest(t, client, method, url, "", nil)
			assertAPIError(t, response, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "request")
			if got := response.Header.Get("Allow"); got != http.MethodPost {
				t.Fatalf("Allow = %q", got)
			}
		})
	}

	// Referer is accepted when Origin is absent.
	refererHeaders := map[string]string{
		"Content-Type": "application/json",
		"Referer":      server.URL + "/admin/",
		"X-CSRF-Token": csrf,
	}
	referer := doRequest(t, client, http.MethodPost, url, `{}`, refererHeaders)
	if referer.Status != http.StatusOK {
		t.Fatalf("referer request = %d body=%s", referer.Status, referer.Body)
	}
	if stats := upstream.stats(); stats.hits != 1 {
		t.Fatalf("referer request upstream hits = %d", stats.hits)
	}

	// Content-Type charset, empty body, and {} are accepted.
	upstream.configure(http.StatusOK, `{"data":[{"id":"m"}]}`)
	clock.Advance(time.Minute)
	charsetHeaders := adminHeaders(server.URL, csrf)
	charsetHeaders["Content-Type"] = "application/json; charset=utf-8"
	charset := doRequest(t, client, http.MethodPost, url, "", charsetHeaders)
	if charset.Status != http.StatusOK {
		t.Fatalf("charset/empty body = %d body=%s", charset.Status, charset.Body)
	}
	clock.Advance(time.Minute)
	emptyObject := doRequest(t, client, http.MethodPost, url, `{}`, adminHeaders(server.URL, csrf))
	if emptyObject.Status != http.StatusOK {
		t.Fatalf("empty object = %d body=%s", emptyObject.Status, emptyObject.Body)
	}
}

func TestProviderModelsRateLimitSharesTestQuota(t *testing.T) {
	upstream := newModelsUpstream(t)
	upstream.configure(http.StatusOK, `{"data":[{"id":"m"}]}`)
	store := newTestStore(t, true)
	saveTestProvider(t, store, upstream.server.URL, "test-model", "sk-models-secret-rate-33445")
	server, client, csrf, clock := setupModelsServer(t, store, Config{})
	headers := adminHeaders(server.URL, csrf)
	url := modelsEndpoint(server.URL, "p1")

	for attempt := 1; attempt <= ProviderTestPerIPLimit; attempt++ {
		response := doRequest(t, client, http.MethodPost, url, `{}`, headers)
		if response.Status != http.StatusOK {
			t.Fatalf("attempt %d = %d body=%s", attempt, response.Status, response.Body)
		}
	}
	if stats := upstream.stats(); stats.hits != ProviderTestPerIPLimit {
		t.Fatalf("upstream hits = %d, want %d", stats.hits, ProviderTestPerIPLimit)
	}
	limited := doRequest(t, client, http.MethodPost, url, `{}`, headers)
	assertAPIError(t, limited, http.StatusTooManyRequests, "RATE_LIMITED", "rate_limit")
	requireIntHeader(t, limited.Header, "Retry-After")
	if stats := upstream.stats(); stats.hits != ProviderTestPerIPLimit {
		t.Fatalf("rate-limited request reached upstream: hits=%d", stats.hits)
	}

	// The models endpoint shares the Admin test limiter with provider tests.
	shared := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/providers/p1/test", `{}`, headers)
	assertAPIError(t, shared, http.StatusTooManyRequests, "RATE_LIMITED", "rate_limit")
	requireIntHeader(t, shared.Header, "Retry-After")

	clock.Advance(time.Minute)
	reset := doRequest(t, client, http.MethodPost, url, `{}`, headers)
	if reset.Status != http.StatusOK {
		t.Fatalf("after rate window = %d body=%s", reset.Status, reset.Body)
	}
}

func TestProviderModelsPersistenceErrors(t *testing.T) {
	cases := []struct {
		name   string
		store  provider.ProviderStore
		err    error
		status int
		code   string
	}{
		{"key missing", nil, provider.ErrKeyMissing, http.StatusServiceUnavailable, "STORE_KEY_MISSING"},
		{"corrupt", nil, provider.ErrCorrupt, http.StatusServiceUnavailable, "STORE_CORRUPT"},
		{"invalid", nil, &provider.ValidationError{Problems: []string{"bad"}}, http.StatusServiceUnavailable, "STORE_INVALID"},
		{"unavailable", nil, nil, http.StatusServiceUnavailable, "STORE_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, client, csrf, _ := setupModelsServer(t, tc.store, Config{Store: tc.store, StoreErr: tc.err})
			response := doRequest(t, client, http.MethodPost, modelsEndpoint(server.URL, "p1"), `{}`, adminHeaders(server.URL, csrf))
			assertAPIError(t, response, tc.status, tc.code, "persistence")
		})
	}
}
