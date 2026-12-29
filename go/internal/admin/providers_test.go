package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/provider"
)

func providerInputMap(id, name, baseURL, model string, apiKey *string) map[string]any {
	value := map[string]any{
		"id":           id,
		"name":         name,
		"enabled":      true,
		"base_url":     baseURL,
		"model":        model,
		"timeout_ms":   15000,
		"max_attempts": 2,
		"temperature":  0.2,
	}
	if apiKey != nil {
		value["api_key"] = *apiKey
	}
	return value
}

func groupMap(id, name string, enabled bool, providerIDs ...string) map[string]any {
	return map[string]any{
		"id": id, "name": name, "enabled": enabled, "provider_ids": providerIDs,
	}
}

func providersUpdateBody(expected *uint64, providers, groups []map[string]any) map[string]any {
	body := map[string]any{"providers": providers, "groups": groups}
	if expected != nil {
		body["expectedRevision"] = *expected
	}
	return body
}

func putProviders(t *testing.T, client *http.Client, base, csrf, ifMatch string, body any) testResponse {
	t.Helper()
	headers := adminHeaders(base, csrf)
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	return doRequest(t, client, http.MethodPut, base+"/admin/api/providers", jsonBody(t, body), headers)
}

func TestProviderCRUDHotReloadAndKeySafety(t *testing.T) {
	logs := captureLogs(t)
	store := newTestStore(t, false)
	server, _ := startAdmin(t, Config{Password: testAdminPassword, Store: store})
	client := newJarClient(t)

	unauth := doRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
	assertAPIError(t, unauth, http.StatusUnauthorized, "UNAUTHENTICATED", "auth")

	csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
	if login.Status != http.StatusOK {
		t.Fatalf("login = %d body=%s", login.Status, login.Body)
	}

	initial := doRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
	if initial.Status != http.StatusOK {
		t.Fatalf("GET providers = %d body=%s", initial.Status, initial.Body)
	}
	assertAdminHeaders(t, initial.Header)
	if initial.Header.Get("ETag") != `"rev-0"` {
		t.Fatalf("initial ETag = %q", initial.Header.Get("ETag"))
	}
	if strings.Contains(string(initial.Body), `"api_key"`) {
		t.Fatalf("GET leaked api_key field: %s", initial.Body)
	}

	key1 := "sk-provider-secret-one-12345"
	key2 := "sk-provider-secret-two-67890"
	key3 := "sk-provider-secret-three-abcde"
	baseURL := "https://api.example.com/v1"
	providers := []map[string]any{providerInputMap("p1", "Provider One", baseURL, "model-1", &key1)}
	groups := []map[string]any{groupMap("g1", "Default", true, "p1")}

	noPrecondition := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(nil, providers, groups))
	assertAPIError(t, noPrecondition, http.StatusPreconditionRequired, "PRECONDITION_REQUIRED", "request")

	created := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(0)), providers, groups))
	if created.Status != http.StatusOK {
		t.Fatalf("create config = %d body=%s", created.Status, created.Body)
	}
	assertAdminHeaders(t, created.Header)
	if created.Header.Get("ETag") != `"rev-1"` {
		t.Fatalf("ETag after create = %q", created.Header.Get("ETag"))
	}
	if strings.Contains(string(created.Body), key1) || strings.Contains(string(created.Body), `"api_key"`) {
		t.Fatalf("PUT response leaked key: %s", created.Body)
	}
	var createdPayload ProvidersResponse
	if err := json.Unmarshal(created.Body, &createdPayload); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if createdPayload.Revision != 1 || len(createdPayload.Providers) != 1 || !createdPayload.Providers[0].HasAPIKey {
		t.Fatalf("unexpected created payload: %+v", createdPayload)
	}
	if len(createdPayload.EffectiveChain) != 1 || createdPayload.EffectiveChain[0].ProviderID != "p1" ||
		createdPayload.EffectiveChain[0].GroupID != "g1" {
		t.Fatalf("unexpected effective chain: %+v", createdPayload.EffectiveChain)
	}
	if saved, _ := store.Snapshot().Provider("p1"); saved.APIKey != key1 {
		t.Fatal("stored key missing after create")
	}

	reloaded := doRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
	if reloaded.Status != http.StatusOK || strings.Contains(string(reloaded.Body), key1) {
		t.Fatalf("hot reload GET = %d body=%s", reloaded.Status, reloaded.Body)
	}

	stale := putProviders(t, client, server.URL, csrf, `"rev-0"`, providersUpdateBody(nil, providers, groups))
	assertAPIError(t, stale, http.StatusPreconditionFailed, "REVISION_CONFLICT", "revision")
	if stale.Header.Get("ETag") != `"rev-1"` {
		t.Fatalf("conflict ETag = %q", stale.Header.Get("ETag"))
	}
	mismatch := putProviders(t, client, server.URL, csrf, `"rev-1"`, providersUpdateBody(new(uint64(0)), providers, groups))
	assertAPIError(t, mismatch, http.StatusBadRequest, "PRECONDITION_MISMATCH", "request")
	badHeader := putProviders(t, client, server.URL, csrf, "bogus", providersUpdateBody(new(uint64(1)), providers, groups))
	assertAPIError(t, badHeader, http.StatusBadRequest, "INVALID_IF_MATCH", "request")

	// Omitting api_key preserves the existing secret; If-Match alone is enough.
	preserve := []map[string]any{providerInputMap("p1", "Provider One", baseURL, "model-1", nil)}
	preserved := putProviders(t, client, server.URL, csrf, `"rev-1"`, providersUpdateBody(nil, preserve, groups))
	if preserved.Status != http.StatusOK || preserved.Header.Get("ETag") != `"rev-2"` {
		t.Fatalf("preserve = %d etag=%q body=%s", preserved.Status, preserved.Header.Get("ETag"), preserved.Body)
	}
	if saved, _ := store.Snapshot().Provider("p1"); saved.APIKey != key1 {
		t.Fatal("omitted api_key cleared existing key")
	}

	// Empty string clears; non-empty replaces.
	empty := ""
	cleared := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(2)),
		[]map[string]any{providerInputMap("p1", "Provider One", baseURL, "model-1", &empty)}, groups))
	if cleared.Status != http.StatusOK || cleared.Header.Get("ETag") != `"rev-3"` {
		t.Fatalf("clear = %d etag=%q body=%s", cleared.Status, cleared.Header.Get("ETag"), cleared.Body)
	}
	if view := store.Snapshot().View(); view.Providers[0].HasAPIKey {
		t.Fatal("empty api_key did not clear key")
	}
	replaced := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(3)),
		[]map[string]any{providerInputMap("p1", "Provider One", baseURL, "model-1", &key2)}, groups))
	if replaced.Status != http.StatusOK || replaced.Header.Get("ETag") != `"rev-4"` {
		t.Fatalf("replace = %d etag=%q body=%s", replaced.Status, replaced.Header.Get("ETag"), replaced.Body)
	}
	if strings.Contains(string(replaced.Body), key2) {
		t.Fatalf("replace response leaked key: %s", replaced.Body)
	}
	if saved, _ := store.Snapshot().Provider("p1"); saved.APIKey != key2 {
		t.Fatal("non-empty api_key did not replace key")
	}

	// Duplicate id is a validation error and must not echo the submitted key.
	duplicate := []map[string]any{
		providerInputMap("p1", "Provider One", baseURL, "model-1", &key3),
		providerInputMap("p1", "Provider Duplicate", baseURL, "model-1", nil),
	}
	invalid := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(4)), duplicate, []map[string]any{}))
	errorValue := assertAPIError(t, invalid, http.StatusBadRequest, "INVALID_CONFIG", "validation")
	problems, _ := errorValue["problems"].([]any)
	if len(problems) == 0 {
		t.Fatalf("validation error missing problems: %s", invalid.Body)
	}
	if strings.Contains(string(invalid.Body), key1) || strings.Contains(string(invalid.Body), key2) ||
		strings.Contains(string(invalid.Body), key3) {
		t.Fatalf("validation error leaked api key: %s", invalid.Body)
	}
	if store.Snapshot().Revision() != 4 {
		t.Fatalf("failed validation changed revision: %d", store.Snapshot().Revision())
	}

	// Missing provider/group ids are generated server-side.
	auto := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(4)),
		[]map[string]any{providerInputMap("", "Auto Provider", baseURL, "model-auto", nil)},
		[]map[string]any{groupMap("", "Auto Group", true)}))
	if auto.Status != http.StatusOK {
		t.Fatalf("auto ids = %d body=%s", auto.Status, auto.Body)
	}
	var autoPayload ProvidersResponse
	if err := json.Unmarshal(auto.Body, &autoPayload); err != nil {
		t.Fatalf("decode auto: %v", err)
	}
	if len(autoPayload.Providers) != 1 || autoPayload.Providers[0].ID == "" || len(autoPayload.Providers[0].ID) < 20 {
		t.Fatalf("provider id not generated: %+v", autoPayload.Providers)
	}
	if len(autoPayload.Groups) != 1 || autoPayload.Groups[0].ID == "" || len(autoPayload.Groups[0].ID) < 20 {
		t.Fatalf("group id not generated: %+v", autoPayload.Groups)
	}

	// Middleware checks on writes.
	validHeaders := adminHeaders(server.URL, csrf)
	missingOrigin := putProvidersWithHeaders(t, client, server.URL, map[string]string{
		"Content-Type": "application/json", "X-CSRF-Token": csrf,
	}, `{"expectedRevision":5,"providers":[],"groups":[]}`)
	assertAPIError(t, missingOrigin, http.StatusForbidden, "ORIGIN_FORBIDDEN", "origin")
	missingCSRF := putProvidersWithHeaders(t, client, server.URL, map[string]string{
		"Content-Type": "application/json", "Origin": server.URL,
	}, `{"expectedRevision":5,"providers":[],"groups":[]}`)
	assertAPIError(t, missingCSRF, http.StatusForbidden, "CSRF_FAILED", "csrf")
	wrongType := putProvidersWithHeaders(t, client, server.URL, map[string]string{
		"Content-Type": "text/plain", "Origin": server.URL, "X-CSRF-Token": csrf,
	}, `{"expectedRevision":5,"providers":[],"groups":[]}`)
	assertAPIError(t, wrongType, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "request")
	invalidJSON := putProvidersWithHeaders(t, client, server.URL, validHeaders, `{`)
	assertAPIError(t, invalidJSON, http.StatusBadRequest, "INVALID_JSON", "request")
	unknownField := putProvidersWithHeaders(t, client, server.URL, validHeaders, `{"expectedRevision":5,"providers":[],"groups":[],"extra":1}`)
	assertAPIError(t, unknownField, http.StatusBadRequest, "INVALID_JSON", "request")
	huge := `{"expectedRevision":5,"providers":[],"groups":[]` + strings.Repeat(" ", MaxRequestBodyBytes+256) + `}`
	tooLarge := putProvidersWithHeaders(t, client, server.URL, validHeaders, huge)
	assertAPIError(t, tooLarge, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request")
	options := doRequest(t, client, http.MethodOptions, server.URL+"/admin/api/providers", "", nil)
	assertAPIError(t, options, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "request")

	// Referer is accepted when Origin is absent.
	referer := putProvidersWithHeaders(t, client, server.URL, map[string]string{
		"Content-Type": "application/json", "Referer": server.URL + "/admin/", "X-CSRF-Token": csrf,
	}, `{"expectedRevision":5,"providers":[],"groups":[]}`)
	if referer.Status != http.StatusOK {
		t.Fatalf("referer PUT = %d body=%s", referer.Status, referer.Body)
	}

	for _, secret := range []string{key1, key2, key3, testAdminPassword} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked secret: %s", logs.String())
		}
	}
}

func putProvidersWithHeaders(t *testing.T, client *http.Client, base string, headers map[string]string, body string) testResponse {
	t.Helper()
	return doRequest(t, client, http.MethodPut, base+"/admin/api/providers", body, headers)
}

func TestEffectiveChainOrderSkipsDisabled(t *testing.T) {
	store := newTestStore(t, false)
	server, _ := startAdmin(t, Config{Password: testAdminPassword, Store: store})
	client := newJarClient(t)
	csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
	if login.Status != http.StatusOK {
		t.Fatalf("login = %d", login.Status)
	}
	baseURL := "https://api.example.com/v1"
	providers := []map[string]any{
		providerInputMap("p1", "One", baseURL, "m1", nil),
		providerInputMap("p2", "Two", baseURL, "m2", nil),
		providerInputMap("p3", "Three", baseURL, "m3", nil),
		providerInputMap("p4", "Four", baseURL, "m4", nil),
	}
	providers[2]["enabled"] = false
	groups := []map[string]any{
		groupMap("g1", "Primary", true, "p1", "p2"),
		groupMap("g2", "Disabled", false, "p4"),
		groupMap("g3", "Fallback", true, "p3", "p1", "p4"),
	}
	response := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(0)), providers, groups))
	if response.Status != http.StatusOK {
		t.Fatalf("PUT = %d body=%s", response.Status, response.Body)
	}
	var payload ProvidersResponse
	if err := json.Unmarshal(response.Body, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var got []string
	for _, step := range payload.EffectiveChain {
		got = append(got, step.GroupID+"/"+step.ProviderID)
	}
	want := []string{"g1/p1", "g1/p2", "g3/p4"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("effective chain = %v, want %v", got, want)
	}
	if payload.EffectiveChain[0].ProviderName != "One" || payload.EffectiveChain[0].Model != "m1" {
		t.Fatalf("chain step details missing: %+v", payload.EffectiveChain[0])
	}
}

func TestPersistenceErrorClassification(t *testing.T) {
	t.Run("key missing", func(t *testing.T) {
		server, _ := startAdmin(t, Config{Password: testAdminPassword, StoreErr: provider.ErrKeyMissing})
		client := newJarClient(t)
		session := getSession(t, client, server.URL)
		persistence, _ := session.JSON["persistence"].(map[string]any)
		if persistence["ready"] != false || persistence["code"] != "STORE_KEY_MISSING" || persistence["category"] != "persistence" {
			t.Fatalf("persistence = %s", session.Body)
		}
		_, login := loginAdmin(t, client, server.URL, testAdminPassword)
		if login.Status != http.StatusOK {
			t.Fatalf("login = %d", login.Status)
		}
		response := doRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
		assertAPIError(t, response, http.StatusServiceUnavailable, "STORE_KEY_MISSING", "persistence")
		if strings.Contains(strings.ToLower(string(response.Body)), "base64") {
			t.Fatalf("error leaked store detail: %s", response.Body)
		}
	})

	t.Run("store unavailable", func(t *testing.T) {
		server, _ := startAdmin(t, Config{Password: testAdminPassword})
		client := newJarClient(t)
		session := getSession(t, client, server.URL)
		persistence, _ := session.JSON["persistence"].(map[string]any)
		if persistence["ready"] != false || persistence["code"] != "STORE_UNAVAILABLE" {
			t.Fatalf("persistence = %s", session.Body)
		}
		_, login := loginAdmin(t, client, server.URL, testAdminPassword)
		if login.Status != http.StatusOK {
			t.Fatalf("login = %d", login.Status)
		}
		response := doRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
		assertAPIError(t, response, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "persistence")
	})
}

type testUpstream struct {
	server    *httptest.Server
	mu        sync.Mutex
	mode      string
	lastAuth  string
	lastPath  string
	lastModel string
	lastUser  string
}

func newTestUpstream(t *testing.T) *testUpstream {
	t.Helper()
	upstream := &testUpstream{mode: "ok"}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &payload)
		user := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				user = message.Content
			}
		}
		upstream.mu.Lock()
		mode := upstream.mode
		upstream.lastAuth = r.Header.Get("Authorization")
		upstream.lastPath = r.URL.Path
		upstream.lastModel = payload.Model
		upstream.lastUser = user
		upstream.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "ok":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"你好"}}]}`))
		case "auth":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("upstream-secret-body"))
		case "rate":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("upstream-secret-body"))
		case "server":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("upstream-secret-body"))
		case "badjson":
			_, _ = w.Write([]byte("not-json"))
		case "empty":
			_, _ = w.Write([]byte(`{"choices":[]}`))
		case "slow":
			time.Sleep(300 * time.Millisecond)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"你好"}}]}`))
		}
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *testUpstream) setMode(mode string) {
	u.mu.Lock()
	u.mode = mode
	u.mu.Unlock()
}

func saveTestProvider(t *testing.T, store *provider.FileStore, baseURL, model, apiKey string) {
	t.Helper()
	key := apiKey
	snapshot, err := store.Save(context.Background(), provider.ConfigInput{
		Providers: []provider.ProviderInput{{
			ID: "p1", Name: "Provider One", Enabled: true,
			BaseURL: baseURL + "/v1", Model: model, APIKey: &key,
			TimeoutMS: 15000, MaxAttempts: 2, Temperature: 0.2,
		}},
		Groups: []provider.Group{{ID: "g1", Name: "Default", Enabled: true, ProviderIDs: []string{"p1"}}},
	}, 0)
	if err != nil {
		t.Fatalf("save provider: %v", err)
	}
	if snapshot.Revision() != 1 {
		t.Fatalf("revision = %d", snapshot.Revision())
	}
}

func TestProviderTestSuccessFailureClassificationAndRateLimit(t *testing.T) {
	t.Setenv(logging.LevelEnv, "info")
	t.Setenv(logging.FormatEnv, "json")
	logs := captureLogs(t)
	apiKey := "sk-admin-provider-test-123456"
	upstream := newTestUpstream(t)
	store := newTestStore(t, true)
	saveTestProvider(t, store, upstream.server.URL, "test-model", apiKey)
	server, _ := startAdmin(t, Config{
		Password: testAdminPassword, Store: store, ProviderTestTimeout: 120 * time.Millisecond,
	})
	client := newJarClient(t)
	csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
	if login.Status != http.StatusOK {
		t.Fatalf("login = %d", login.Status)
	}
	testHeaders := adminHeaders(server.URL, csrf)
	testURL := server.URL + "/admin/api/providers/p1/test"

	success := doRequest(t, client, http.MethodPost, testURL, `{}`, testHeaders)
	if success.Status != http.StatusOK {
		t.Fatalf("provider test = %d body=%s", success.Status, success.Body)
	}
	assertAdminHeaders(t, success.Header)
	var result ProviderTestResponse
	if err := json.Unmarshal(success.Body, &result); err != nil {
		t.Fatalf("decode provider test: %v", err)
	}
	if !result.OK || result.ProviderID != "p1" || result.Model != "test-model" ||
		result.Category != "ok" || result.Code != "OK" || result.LatencyMS < 0 {
		t.Fatalf("unexpected test result: %+v", result)
	}
	if strings.Contains(string(success.Body), apiKey) || strings.Contains(string(success.Body), "upstream-secret-body") {
		t.Fatalf("provider test leaked key/body: %s", success.Body)
	}
	for _, want := range []string{
		`"msg":"provider test succeeded"`,
		`"provider_id":"p1"`,
		`"duration_ms":`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("provider test success log missing %q: %s", want, logs.String())
		}
	}
	upstream.mu.Lock()
	if upstream.lastAuth != "Bearer "+apiKey || upstream.lastPath != "/v1/chat/completions" ||
		upstream.lastModel != "test-model" || upstream.lastUser != "Hello" {
		t.Fatalf("upstream request wrong auth=%q path=%q model=%q user=%q",
			upstream.lastAuth, upstream.lastPath, upstream.lastModel, upstream.lastUser)
	}
	upstream.mu.Unlock()

	customText := doRequest(t, client, http.MethodPost, testURL, `{"text":"Hi there"}`, testHeaders)
	if customText.Status != http.StatusOK {
		t.Fatalf("custom text = %d", customText.Status)
	}
	upstream.mu.Lock()
	if upstream.lastUser != "Hi there" {
		t.Fatalf("custom text not sent: %q", upstream.lastUser)
	}
	upstream.mu.Unlock()

	for _, tc := range []struct {
		mode     string
		category string
	}{
		{"auth", "auth"},
		{"rate", "rate_limited"},
		{"server", "http_error"},
		{"badjson", "invalid_response"},
		{"empty", "invalid_response"},
		{"slow", "timeout"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			upstream.setMode(tc.mode)
			response := doRequest(t, client, http.MethodPost, testURL, `{}`, testHeaders)
			if response.Status != http.StatusOK {
				t.Fatalf("status = %d body=%s", response.Status, response.Body)
			}
			var classified ProviderTestResponse
			if err := json.Unmarshal(response.Body, &classified); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if classified.OK || classified.Category != tc.category || classified.Code != "PROVIDER_TEST_FAILED" {
				t.Fatalf("classified = %+v, want category %s", classified, tc.category)
			}
			if strings.Contains(string(response.Body), apiKey) || strings.Contains(string(response.Body), "upstream-secret-body") {
				t.Fatalf("failure leaked key/body: %s", response.Body)
			}
		})
	}
	upstream.setMode("ok")

	missing := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/providers/nope/test", `{}`, testHeaders)
	assertAPIError(t, missing, http.StatusNotFound, "PROVIDER_NOT_FOUND", "not_found")

	// Missing CSRF on provider test is rejected.
	noCSRF := adminHeaders(server.URL, csrf)
	delete(noCSRF, "X-CSRF-Token")
	csrfFailure := doRequest(t, client, http.MethodPost, testURL, `{}`, noCSRF)
	assertAPIError(t, csrfFailure, http.StatusForbidden, "CSRF_FAILED", "csrf")

	for _, secret := range []string{apiKey, testAdminPassword} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked secret: %s", logs.String())
		}
	}

	t.Run("network", func(t *testing.T) {
		dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		deadURL := dead.URL
		dead.Close()
		networkStore := newTestStore(t, true)
		saveTestProvider(t, networkStore, deadURL, "test-model", apiKey)
		networkServer, _ := startAdmin(t, Config{
			Password: testAdminPassword, Store: networkStore, ProviderTestTimeout: 200 * time.Millisecond,
		})
		networkClient := newJarClient(t)
		networkCSRF, networkLogin := loginAdmin(t, networkClient, networkServer.URL, testAdminPassword)
		if networkLogin.Status != http.StatusOK {
			t.Fatalf("login = %d", networkLogin.Status)
		}
		response := doRequest(t, networkClient, http.MethodPost,
			networkServer.URL+"/admin/api/providers/p1/test", `{}`, adminHeaders(networkServer.URL, networkCSRF))
		var classified ProviderTestResponse
		if err := json.Unmarshal(response.Body, &classified); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if classified.OK || classified.Category != "network" {
			t.Fatalf("network test = %+v", classified)
		}
	})

	t.Run("rate limit", func(t *testing.T) {
		rateUpstream := newTestUpstream(t)
		rateStore := newTestStore(t, true)
		saveTestProvider(t, rateStore, rateUpstream.server.URL, "test-model", apiKey)
		rateServer, _ := startAdmin(t, Config{Password: testAdminPassword, Store: rateStore})
		rateClient := newJarClient(t)
		rateCSRF, rateLogin := loginAdmin(t, rateClient, rateServer.URL, testAdminPassword)
		if rateLogin.Status != http.StatusOK {
			t.Fatalf("login = %d", rateLogin.Status)
		}
		headers := adminHeaders(rateServer.URL, rateCSRF)
		for attempt := 1; attempt <= ProviderTestPerIPLimit; attempt++ {
			response := doRequest(t, rateClient, http.MethodPost,
				rateServer.URL+"/admin/api/providers/p1/test", `{}`, headers)
			if response.Status != http.StatusOK {
				t.Fatalf("attempt %d = %d body=%s", attempt, response.Status, response.Body)
			}
		}
		limited := doRequest(t, rateClient, http.MethodPost,
			rateServer.URL+"/admin/api/providers/p1/test", `{}`, headers)
		assertAPIError(t, limited, http.StatusTooManyRequests, "RATE_LIMITED", "rate_limit")
		requireIntHeader(t, limited.Header, "Retry-After")
	})
}

func TestChainTesterInjectionSanitizationAndUnavailable(t *testing.T) {
	apiKey := "sk-chain-secret-123456"
	store := newTestStore(t, true)
	key := apiKey
	if _, err := store.Save(context.Background(), provider.ConfigInput{
		Providers: []provider.ProviderInput{{
			ID: "p1", Name: "Provider One", Enabled: true,
			BaseURL: "https://api.example.com/v1", Model: "model-1",
			APIKey: &key, TimeoutMS: 15000, MaxAttempts: 2, Temperature: 0.2,
		}},
		Groups: []provider.Group{{ID: "g1", Name: "Default", Enabled: true, ProviderIDs: []string{"p1"}}},
	}, 0); err != nil {
		t.Fatalf("save store: %v", err)
	}

	t.Run("unavailable", func(t *testing.T) {
		server, _ := startAdmin(t, Config{Password: testAdminPassword, Store: store})
		client := newJarClient(t)
		csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
		if login.Status != http.StatusOK {
			t.Fatalf("login = %d", login.Status)
		}
		response := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/chain/test",
			`{"text":"Hello"}`, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusServiceUnavailable, "CHAIN_TESTER_UNAVAILABLE", "unavailable")
	})

	t.Run("injected", func(t *testing.T) {
		var gotText string
		var gotRevision uint64
		tester := ChainTesterFunc(func(ctx context.Context, snapshot *provider.Snapshot, text string) (ChainTestResult, error) {
			gotText = text
			gotRevision = snapshot.Revision()
			return ChainTestResult{
				OK: true, ProviderID: "p1", GroupID: "g1",
				Output: "translated " + apiKey, LatencyMS: -5,
				Attempts: []ChainAttempt{{ProviderID: "p1", OK: true, LatencyMS: -2}},
			}, nil
		})
		server, _ := startAdmin(t, Config{
			Password: testAdminPassword, Store: store, ChainTester: tester,
		})
		client := newJarClient(t)
		csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
		if login.Status != http.StatusOK {
			t.Fatalf("login = %d", login.Status)
		}
		response := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/chain/test",
			`{"text":"Hello chain"}`, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("chain test = %d body=%s", response.Status, response.Body)
		}
		assertAdminHeaders(t, response.Header)
		var result ChainTestResult
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode chain: %v", err)
		}
		if gotText != "Hello chain" || gotRevision != 1 {
			t.Fatalf("tester got text=%q revision=%d", gotText, gotRevision)
		}
		if !result.OK || result.Category != "ok" || result.Code != "OK" || result.LatencyMS != 0 {
			t.Fatalf("result = %+v", result)
		}
		if strings.Contains(result.Output, apiKey) || !strings.Contains(result.Output, "translated ") {
			t.Fatalf("output not sanitized: %q", result.Output)
		}
		if len(result.Attempts) != 1 || result.Attempts[0].Category != "ok" || result.Attempts[0].LatencyMS != 0 {
			t.Fatalf("attempt sanitized wrong: %+v", result.Attempts)
		}
	})

	t.Run("errors", func(t *testing.T) {
		tester := ChainTesterFunc(func(context.Context, *provider.Snapshot, string) (ChainTestResult, error) {
			return ChainTestResult{}, context.DeadlineExceeded
		})
		server, _ := startAdmin(t, Config{
			Password: testAdminPassword, Store: store, ChainTester: tester,
			ChainTestTimeout: 20 * time.Millisecond,
		})
		client := newJarClient(t)
		csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
		if login.Status != http.StatusOK {
			t.Fatalf("login = %d", login.Status)
		}
		headers := adminHeaders(server.URL, csrf)
		timeout := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/chain/test",
			`{"text":"Hello"}`, headers)
		assertAPIError(t, timeout, http.StatusGatewayTimeout, "CHAIN_TEST_TIMEOUT", "timeout")
		empty := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/chain/test",
			`{"text":" "}`, headers)
		assertAPIError(t, empty, http.StatusBadRequest, "INVALID_REQUEST", "request")
		response := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/chain/test",
			jsonBody(t, map[string]string{"text": strings.Repeat("a", MaxChainTextRunes+1)}), headers)
		assertAPIError(t, response, http.StatusBadRequest, "INVALID_REQUEST", "request")
	})
}

func TestProviderTestDraftFieldsForUnsavedAndSavedProviders(t *testing.T) {
	t.Run("unsaved provider uses draft base url key and model", func(t *testing.T) {
		logs := captureLogs(t)
		draftKey := "sk-test-draft-unsaved-11111"
		upstream := newTestUpstream(t)
		store := newTestStore(t, true)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{
			"text":       "Hello",
			"base_url":   upstream.server.URL + "/v1",
			"api_key":    draftKey,
			"model":      "draft-model",
			"timeout_ms": 5000,
		})
		response := doRequest(t, client, http.MethodPost,
			server.URL+"/admin/api/providers/draft-new/test", body, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("draft test = %d body=%s", response.Status, response.Body)
		}
		var result ProviderTestResponse
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode test: %v", err)
		}
		if !result.OK || result.ProviderID != "draft-new" || result.Model != "draft-model" ||
			result.Code != "OK" || result.Category != "ok" || result.LatencyMS < 0 {
			t.Fatalf("draft test result = %+v", result)
		}
		if strings.Contains(string(response.Body), draftKey) {
			t.Fatalf("draft test response leaked key: %s", response.Body)
		}
		upstream.mu.Lock()
		if upstream.lastAuth != "Bearer "+draftKey || upstream.lastPath != "/v1/chat/completions" ||
			upstream.lastModel != "draft-model" || upstream.lastUser != "Hello" {
			t.Fatalf("draft upstream request wrong auth=%q path=%q model=%q user=%q",
				upstream.lastAuth, upstream.lastPath, upstream.lastModel, upstream.lastUser)
		}
		upstream.mu.Unlock()
		assertModelsStoreUnchanged(t, store, before)
		if got := logs.String(); strings.Contains(got, draftKey) || strings.Contains(got, upstream.server.URL) {
			t.Fatalf("logs leaked key/url: %s", got)
		}
	})

	t.Run("saved provider draft base url overrides while key and model fall back", func(t *testing.T) {
		savedKey := "sk-test-saved-key-22222"
		oldUpstream := newTestUpstream(t)
		newUpstream := newTestUpstream(t)
		store := newTestStore(t, true)
		saveTestProvider(t, store, oldUpstream.server.URL, "saved-model", savedKey)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{"base_url": newUpstream.server.URL + "/v1", "api_key": savedKey})
		response := doRequest(t, client, http.MethodPost,
			server.URL+"/admin/api/providers/p1/test", body, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("saved draft override test = %d body=%s", response.Status, response.Body)
		}
		var result ProviderTestResponse
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode test: %v", err)
		}
		if !result.OK || result.Model != "saved-model" {
			t.Fatalf("saved draft override result = %+v", result)
		}
		oldUpstream.mu.Lock()
		oldAuth, oldModel := oldUpstream.lastAuth, oldUpstream.lastModel
		oldUpstream.mu.Unlock()
		if oldAuth != "" || oldModel != "" {
			t.Fatalf("saved upstream was contacted: auth=%q model=%q", oldAuth, oldModel)
		}
		newUpstream.mu.Lock()
		if newUpstream.lastAuth != "Bearer "+savedKey || newUpstream.lastModel != "saved-model" {
			t.Fatalf("override upstream request wrong auth=%q model=%q", newUpstream.lastAuth, newUpstream.lastModel)
		}
		newUpstream.mu.Unlock()
		assertModelsStoreUnchanged(t, store, before)
	})

	t.Run("draft model override and empty model validation", func(t *testing.T) {
		draftKey := "sk-test-draft-model-33333"
		upstream := newTestUpstream(t)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "saved-model", draftKey)
		before := readModelsStoreState(t, store)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})
		testURL := server.URL + "/admin/api/providers/p1/test"

		override := doRequest(t, client, http.MethodPost, testURL,
			jsonBody(t, map[string]any{"model": "override-model"}), adminHeaders(server.URL, csrf))
		if override.Status != http.StatusOK {
			t.Fatalf("draft model override = %d body=%s", override.Status, override.Body)
		}
		var result ProviderTestResponse
		if err := json.Unmarshal(override.Body, &result); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !result.OK || result.Model != "override-model" {
			t.Fatalf("draft model override result = %+v", result)
		}
		upstream.mu.Lock()
		if upstream.lastModel != "override-model" {
			t.Fatalf("upstream model = %q, want override-model", upstream.lastModel)
		}
		upstream.mu.Unlock()

		emptySaved := doRequest(t, client, http.MethodPost, testURL,
			`{"model":""}`, adminHeaders(server.URL, csrf))
		assertAPIError(t, emptySaved, http.StatusBadRequest, "INVALID_CONFIG", "validation")
		if !strings.Contains(string(emptySaved.Body), "model is required") {
			t.Fatalf("empty saved model problem missing: %s", emptySaved.Body)
		}
		emptyNew := doRequest(t, client, http.MethodPost,
			server.URL+"/admin/api/providers/draft-new/test",
			jsonBody(t, map[string]any{"base_url": upstream.server.URL + "/v1", "api_key": draftKey}),
			adminHeaders(server.URL, csrf))
		assertAPIError(t, emptyNew, http.StatusBadRequest, "INVALID_CONFIG", "validation")
		if !strings.Contains(string(emptyNew.Body), "model is required") {
			t.Fatalf("empty new model problem missing: %s", emptyNew.Body)
		}
		assertModelsStoreUnchanged(t, store, before)
	})

	t.Run("draft model equals key is redacted in response", func(t *testing.T) {
		draftKey := "sk-test-draft-echo-model-44444"
		upstream := newTestUpstream(t)
		store := newTestStore(t, true)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})

		body := jsonBody(t, map[string]any{
			"base_url": upstream.server.URL + "/v1",
			"api_key":  draftKey,
			"model":    draftKey,
		})
		response := doRequest(t, client, http.MethodPost,
			server.URL+"/admin/api/providers/draft-new/test", body, adminHeaders(server.URL, csrf))
		if response.Status != http.StatusOK {
			t.Fatalf("echo model test = %d body=%s", response.Status, response.Body)
		}
		if strings.Contains(string(response.Body), draftKey) {
			t.Fatalf("test response leaked key echoed as model: %s", response.Body)
		}
		var result ProviderTestResponse
		if err := json.Unmarshal(response.Body, &result); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if result.Model != "[REDACTED]" {
			t.Fatalf("echoed model not redacted: %+v", result)
		}
	})

	t.Run("invalid draft fields rejected without upstream call", func(t *testing.T) {
		upstream := newTestUpstream(t)
		store := newTestStore(t, false)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})
		testURL := server.URL + "/admin/api/providers/draft-new/test"

		cases := []struct {
			body string
			want string
		}{
			{`{"base_url":"https://127.0.0.1/v1","model":"m"}`, "base_url"},
			{`{"base_url":"https://example.com/v1","model":"m","timeout_ms":999}`, "timeout_ms"},
			{`{"base_url":"https://example.com/v1","model":"bad\nmodel"}`, "model"},
			{`{"base_url":"https://example.com/v1","model":"m","api_key":"bad\nkey"}`, "api_key"},
		}
		for _, tc := range cases {
			response := doRequest(t, client, http.MethodPost, testURL, tc.body, adminHeaders(server.URL, csrf))
			assertAPIError(t, response, http.StatusBadRequest, "INVALID_CONFIG", "validation")
			if !strings.Contains(string(response.Body), tc.want) {
				t.Fatalf("validation problem missing %q: %s", tc.want, response.Body)
			}
			if strings.Contains(string(response.Body), "bad\nkey") || strings.Contains(string(response.Body), "https://example.com/v1") {
				t.Fatalf("validation response leaked raw input: %s", response.Body)
			}
		}
		upstream.mu.Lock()
		if upstream.lastAuth != "" || upstream.lastModel != "" {
			t.Fatalf("invalid draft test contacted upstream: auth=%q model=%q", upstream.lastAuth, upstream.lastModel)
		}
		upstream.mu.Unlock()
	})

	t.Run("unknown provider without draft base url stays 404", func(t *testing.T) {
		store := newTestStore(t, true)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})
		for _, body := range []string{`{}`, `{"model":"m"}`, `{"base_url":" "}`} {
			response := doRequest(t, client, http.MethodPost,
				server.URL+"/admin/api/providers/missing/test", body, adminHeaders(server.URL, csrf))
			assertAPIError(t, response, http.StatusNotFound, "PROVIDER_NOT_FOUND", "not_found")
		}
	})

	t.Run("unknown field still rejected", func(t *testing.T) {
		upstream := newTestUpstream(t)
		store := newTestStore(t, true)
		saveTestProvider(t, store, upstream.server.URL, "saved-model", "sk-test-unknown-field-55555")
		server, client, csrf, _ := setupModelsServer(t, store, Config{})
		response := doRequest(t, client, http.MethodPost,
			server.URL+"/admin/api/providers/p1/test", `{"unexpected":true}`, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusBadRequest, "INVALID_JSON", "request")
		upstream.mu.Lock()
		if upstream.lastAuth != "" || upstream.lastModel != "" {
			t.Fatalf("unknown field contacted upstream: auth=%q model=%q", upstream.lastAuth, upstream.lastModel)
		}
		upstream.mu.Unlock()
	})
}

func TestProvidersValidationFailureLogsSafeProblems(t *testing.T) {
	logs := captureLogs(t)
	store := newTestStore(t, false)
	server, _ := startAdmin(t, Config{Password: testAdminPassword, Store: store})
	client := newJarClient(t)
	csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
	if login.Status != http.StatusOK {
		t.Fatalf("login = %d", login.Status)
	}
	secret := "sk-validation-log-secret-99999"
	baseURL := "https://api.example.com/v1"
	providers := []map[string]any{
		providerInputMap("p1", "Saved Provider", baseURL, "model-1", nil),
		providerInputMap("p2", "Private", baseURL, "", &secret),
	}
	groups := []map[string]any{
		groupMap("g1", "My Group", true, "missing-provider"),
	}
	response := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(0)), providers, groups))
	errorValue := assertAPIError(t, response, http.StatusBadRequest, "INVALID_CONFIG", "validation")
	problems, _ := errorValue["problems"].([]any)
	joined := make([]string, 0, len(problems))
	for _, item := range problems {
		if text, ok := item.(string); ok {
			joined = append(joined, text)
		}
	}
	allProblems := strings.Join(joined, "\n")
	if !strings.Contains(allProblems, "providers[1] (Private).model is required") {
		t.Fatalf("provider name hint missing: %s", allProblems)
	}
	if !strings.Contains(allProblems, "groups[0] (My Group).provider_ids[0] references an unknown provider") {
		t.Fatalf("group name hint missing: %s", allProblems)
	}
	if strings.Contains(string(response.Body), secret) || strings.Contains(string(response.Body), baseURL) {
		t.Fatalf("validation response leaked secret/base url: %s", response.Body)
	}
	logText := logs.String()
	for _, want := range []string{
		"provider config validation failed",
		"INVALID_CONFIG",
		"validation",
		"providers[1] (Private).model is required",
		"groups[0] (My Group)",
		`"providers":2`,
		`"groups":1`,
		`"duration_ms":`,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("validation log missing %q: %s", want, logText)
		}
	}
	for _, forbidden := range []string{secret, baseURL, "api.example.com", "Authorization", "Bearer"} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("validation log leaked %q: %s", forbidden, logText)
		}
	}
	if store.Snapshot().Revision() != 0 {
		t.Fatalf("failed validation changed revision: %d", store.Snapshot().Revision())
	}
}

func TestProviderConfigSavedAndDraftRejectionLogs(t *testing.T) {
	t.Run("saved", func(t *testing.T) {
		t.Setenv(logging.LevelEnv, "info")
		t.Setenv(logging.FormatEnv, "json")
		logs := captureLogs(t)
		store := newTestStore(t, false)
		server, _ := startAdmin(t, Config{Password: testAdminPassword, Store: store})
		client := newJarClient(t)
		csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
		if login.Status != http.StatusOK {
			t.Fatalf("login = %d", login.Status)
		}
		key := "sk-saved-log-secret-123456"
		baseURL := "https://api.example.com/v1"
		providers := []map[string]any{providerInputMap("p1", "Provider One", baseURL, "model-1", &key)}
		groups := []map[string]any{groupMap("g1", "Default", true, "p1")}
		response := putProviders(t, client, server.URL, csrf, "", providersUpdateBody(new(uint64(0)), providers, groups))
		if response.Status != http.StatusOK {
			t.Fatalf("put providers = %d body=%s", response.Status, response.Body)
		}
		logText := logs.String()
		for _, want := range []string{
			`"msg":"provider config saved"`,
			`"revision":1`,
			`"providers":1`,
			`"groups":1`,
			`"duration_ms":`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("save log missing %q: %s", want, logText)
			}
		}
		for _, forbidden := range []string{key, baseURL, "api.example.com"} {
			if strings.Contains(logText, forbidden) {
				t.Fatalf("save log leaked %q: %s", forbidden, logText)
			}
		}
	})

	t.Run("not found", func(t *testing.T) {
		t.Setenv(logging.LevelEnv, "info")
		t.Setenv(logging.FormatEnv, "json")
		logs := captureLogs(t)
		store := newTestStore(t, true)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})
		response := doRequest(t, client, http.MethodPost,
			server.URL+"/admin/api/providers/missing/test", `{}`, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusNotFound, "PROVIDER_NOT_FOUND", "not_found")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"provider draft rejected"`,
			`"provider_id":"missing"`,
			`"code":"PROVIDER_NOT_FOUND"`,
			`"category":"not_found"`,
			`"duration_ms":`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("draft rejection log missing %q: %s", want, logText)
			}
		}
	})

	t.Run("validation", func(t *testing.T) {
		t.Setenv(logging.LevelEnv, "info")
		t.Setenv(logging.FormatEnv, "json")
		logs := captureLogs(t)
		store := newTestStore(t, true)
		server, client, csrf, _ := setupModelsServer(t, store, Config{})
		draftKey := "sk-draft-secret-123456"
		baseURL := "https://draft.example.com/v1"
		body := jsonBody(t, map[string]any{
			"base_url":   baseURL,
			"api_key":    draftKey,
			"model":      "draft-model",
			"timeout_ms": 999999,
		})
		response := doRequest(t, client, http.MethodPost,
			server.URL+"/admin/api/providers/draft-new/test", body, adminHeaders(server.URL, csrf))
		assertAPIError(t, response, http.StatusBadRequest, "INVALID_CONFIG", "validation")
		logText := logs.String()
		for _, want := range []string{
			`"msg":"provider draft rejected"`,
			`"provider_id":"draft-new"`,
			`"code":"INVALID_CONFIG"`,
			`"category":"validation"`,
			`"problem_count":1`,
			`"duration_ms":`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("draft rejection log missing %q: %s", want, logText)
			}
		}
		for _, forbidden := range []string{draftKey, baseURL, "draft.example.com", "Authorization", "Bearer"} {
			if strings.Contains(logText, forbidden) {
				t.Fatalf("draft rejection log leaked %q: %s", forbidden, logText)
			}
		}
	})
}
