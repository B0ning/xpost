package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"xpost/internal/admin"
	"xpost/internal/provider"
)

func TestAdminChainTestWiresFallbackTester(t *testing.T) {
	const keyOne = "admin-chain-key-one"
	const keyTwo = "admin-chain-key-two"
	const upstreamMarker = "admin-chain-upstream-body"
	var mu sync.Mutex
	calls := map[string]int{}
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		calls[payload.Model]++
		mu.Unlock()
		if payload.Model == "first" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"` + upstreamMarker + ` ` + keyOne + `"}`))
			return
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "管理链路测试中文译文。"}}},
		})
	}))
	defer providerServer.Close()

	storePath := filepath.Join(t.TempDir(), "providers.json")
	var raw [32]byte
	for i := range raw {
		raw[i] = byte(i + 51)
	}
	storeKey := base64.StdEncoding.EncodeToString(raw[:])
	store, err := provider.NewFileStore(provider.StoreOptions{
		Path: storePath, Key: storeKey, AllowPrivateBase: true,
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	keyOneValue, keyTwoValue := keyOne, keyTwo
	if _, err := store.Save(context.Background(), provider.ConfigInput{
		Providers: []provider.ProviderInput{
			{
				ID: "p1", Name: "Provider One", Enabled: true,
				BaseURL: providerServer.URL + "/v1", Model: "first", APIKey: &keyOneValue,
				TimeoutMS: 2000, MaxAttempts: 2, Temperature: 0.4,
			},
			{
				ID: "p2", Name: "Provider Two", Enabled: true,
				BaseURL: providerServer.URL + "/v1", Model: "second", APIKey: &keyTwoValue,
				TimeoutMS: 2000, MaxAttempts: 2, Temperature: 0.4,
			},
		},
		Groups: []provider.Group{
			{ID: "g1", Name: "Primary", Enabled: true, ProviderIDs: []string{"p1"}},
			{ID: "g2", Name: "Backup", Enabled: true, ProviderIDs: []string{"p2"}},
		},
	}, 0); err != nil {
		t.Fatalf("Save provider config: %v", err)
	}

	adminPassword := "chain-admin-password-123"
	t.Setenv(admin.PasswordEnv, adminPassword)
	t.Setenv("PROVIDER_STORE_PATH", storePath)
	t.Setenv("PROVIDER_CONFIG_KEY", storeKey)
	t.Setenv("ALLOW_PRIVATE_AI_BASE", "1")
	cfg := ConfigFromEnv()
	if cfg.ProviderStore == nil || cfg.ProviderStoreErr != nil {
		t.Fatalf("provider store not opened: store=%v err=%v", cfg.ProviderStore, cfg.ProviderStoreErr)
	}
	if cfg.ChainTester != nil {
		t.Fatal("ConfigFromEnv should leave ChainTester for app.New auto-wiring")
	}
	server := httptest.NewServer(New(cfg))
	defer server.Close()
	client := adminClient(t)

	status, _, body := adminRequest(t, client, http.MethodGet, server.URL+"/admin/api/session", "", nil)
	if status != http.StatusOK {
		t.Fatalf("session = %d body=%s", status, body)
	}
	var session struct {
		CSRF string `json:"csrf"`
	}
	if err := json.Unmarshal(body, &session); err != nil || session.CSRF == "" {
		t.Fatalf("session decode: %v body=%s", err, body)
	}
	loginBody, err := json.Marshal(map[string]string{"password": adminPassword})
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{
		"Content-Type": "application/json", "Origin": server.URL, "X-CSRF-Token": session.CSRF,
	}
	status, _, body = adminRequest(t, client, http.MethodPost, server.URL+"/admin/api/login", string(loginBody), headers)
	if status != http.StatusOK {
		t.Fatalf("login = %d body=%s", status, body)
	}
	var login struct {
		CSRF string `json:"csrf"`
	}
	if err := json.Unmarshal(body, &login); err != nil || login.CSRF == "" {
		t.Fatalf("login decode: %v body=%s", err, body)
	}
	headers["X-CSRF-Token"] = login.CSRF

	const source = "Admin chain test unique source text."
	chainBody, _ := json.Marshal(map[string]string{"text": source})
	status, _, body = adminRequest(t, client, http.MethodPost, server.URL+"/admin/api/chain/test", string(chainBody), headers)
	if status != http.StatusOK {
		t.Fatalf("chain test = %d body=%s", status, body)
	}
	var result admin.ChainTestResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode chain test: %v body=%s", err, body)
	}
	if !result.OK || result.ProviderID != "p2" || result.GroupID != "g2" ||
		result.Category != "ok" || result.Code != "OK" || result.LatencyMS < 0 ||
		!strings.Contains(result.Output, "管理链路测试中文译文") {
		t.Fatalf("chain test result = %+v body=%s", result, body)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %+v body=%s", result.Attempts, body)
	}
	if result.ErrorClass != "" {
		t.Fatalf("successful chain result errorClass = %q, want empty", result.ErrorClass)
	}
	if first := result.Attempts[0]; first.GroupID != "g1" || first.ProviderID != "p1" || first.OK ||
		first.Category != "auth" || first.ErrorClass != "auth" || first.LatencyMS < 0 {
		t.Fatalf("first attempt = %+v", first)
	}
	if second := result.Attempts[1]; second.GroupID != "g2" || second.ProviderID != "p2" || !second.OK ||
		second.Category != "ok" || second.ErrorClass != "" || second.LatencyMS < 0 {
		t.Fatalf("second attempt = %+v", second)
	}
	responseText := string(body)
	if !strings.Contains(responseText, `"errorClass":"auth"`) {
		t.Fatalf("chain test JSON missing errorClass for failed attempt: %s", responseText)
	}
	for _, forbidden := range []string{keyOne, keyTwo, upstreamMarker, source, providerServer.URL} {
		if strings.Contains(responseText, forbidden) {
			t.Fatalf("chain test response leaked %q: %s", forbidden, responseText)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if calls["first"] != 1 || calls["second"] != 1 {
		t.Fatalf("provider calls = %v, want first=1 second=1", calls)
	}
}
