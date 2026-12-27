package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xpost/internal/admin"
)

func adminClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func adminRequest(t *testing.T, client *http.Client, method, url, body string, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	request, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return response.StatusCode, response.Header, data
}

func TestAdminDisabledWithoutPasswordEnv(t *testing.T) {
	t.Setenv(admin.PasswordEnv, "")
	t.Setenv("PROVIDER_STORE_PATH", filepath.Join(t.TempDir(), "providers.json"))

	cfg := ConfigFromEnv()
	if cfg.ProviderStore != nil || cfg.ProviderStoreErr != nil {
		t.Fatalf("provider store must stay closed while admin is disabled")
	}
	server := httptest.NewServer(New(cfg))
	defer server.Close()

	for _, path := range []string{"/admin", "/admin/", "/admin/api/session", "/admin/api/providers"} {
		status, header, body := adminRequest(t, http.DefaultClient, http.MethodGet, server.URL+path, "", nil)
		if status != http.StatusNotFound {
			t.Fatalf("%s = %d body=%s", path, status, body)
		}
		if got := header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s Cache-Control = %q", path, got)
		}
		if !strings.Contains(string(body), `"code":"NOT_FOUND"`) {
			t.Fatalf("%s body = %s", path, body)
		}
	}

	status, _, body := adminRequest(t, http.DefaultClient, http.MethodGet, server.URL+"/api/health", "", nil)
	if status != http.StatusOK {
		t.Fatalf("health while admin disabled = %d body=%s", status, body)
	}
}

func TestAdminRouteMountedWithEnvStore(t *testing.T) {
	storeKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	t.Setenv("PROVIDER_STORE_PATH", filepath.Join(t.TempDir(), "providers.json"))
	t.Setenv("PROVIDER_CONFIG_KEY", storeKey)
	t.Setenv("TRANSLATE_BASE", "https://translate.example.test/v1")
	t.Setenv("TRANSLATE_KEY", "sk-integration-legacy")
	t.Setenv("TRANSLATE_MODEL", "integration-model")
	t.Setenv("TRANSLATE_TIMEOUT", "5s")
	adminPassword := "integration-admin-password"
	t.Setenv(admin.PasswordEnv, adminPassword)

	cfg := ConfigFromEnv()
	if cfg.ProviderStore == nil || cfg.ProviderStoreErr != nil {
		t.Fatalf("provider store not opened from env: store=%v err=%v", cfg.ProviderStore, cfg.ProviderStoreErr)
	}
	server := httptest.NewServer(New(cfg))
	defer server.Close()
	client := adminClient(t)

	status, header, body := adminRequest(t, client, http.MethodGet, server.URL+"/admin/api/session", "", nil)
	if status != http.StatusOK {
		t.Fatalf("session = %d body=%s", status, body)
	}
	if header.Get("Cache-Control") != "no-store" {
		t.Fatalf("session Cache-Control = %q", header.Get("Cache-Control"))
	}
	var session struct {
		Authenticated bool   `json:"authenticated"`
		CSRF          string `json:"csrf"`
		Persistence   struct {
			Ready    bool   `json:"ready"`
			Source   string `json:"source"`
			Category string `json:"category"`
		} `json:"persistence"`
	}
	if err := json.Unmarshal(body, &session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if session.Authenticated || session.CSRF == "" || !session.Persistence.Ready ||
		session.Persistence.Source != "legacy_env" || session.Persistence.Category != "ok" {
		t.Fatalf("unexpected session: %s", body)
	}

	status, _, healthBody := adminRequest(t, http.DefaultClient, http.MethodGet, server.URL+"/api/health", "", nil)
	if status != http.StatusOK || strings.Contains(string(healthBody), "sk-integration-legacy") {
		t.Fatalf("health diagnostic status=%d body=%s", status, healthBody)
	}
	var health struct {
		ProviderStore struct {
			Ready              bool   `json:"ready"`
			Source             string `json:"source"`
			Revision           uint64 `json:"revision"`
			ProviderCount      int    `json:"providerCount"`
			ConfiguredKeyCount int    `json:"configuredKeyCount"`
		} `json:"providerStore"`
	}
	if err := json.Unmarshal(healthBody, &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if !health.ProviderStore.Ready || health.ProviderStore.Source != "legacy_env" ||
		health.ProviderStore.Revision != 0 || health.ProviderStore.ProviderCount != 1 ||
		health.ProviderStore.ConfiguredKeyCount != 1 {
		t.Fatalf("unexpected provider store diagnostic: %s", healthBody)
	}

	loginBody, err := json.Marshal(map[string]string{"password": adminPassword})
	if err != nil {
		t.Fatal(err)
	}
	loginHeaders := map[string]string{
		"Content-Type": "application/json",
		"Origin":       server.URL,
		"X-CSRF-Token": session.CSRF,
	}
	status, _, body = adminRequest(t, client, http.MethodPost, server.URL+"/admin/api/login", string(loginBody), loginHeaders)
	if status != http.StatusOK {
		t.Fatalf("login = %d body=%s", status, body)
	}

	status, header, body = adminRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
	if status != http.StatusOK {
		t.Fatalf("providers = %d body=%s", status, body)
	}
	if header.Get("ETag") != `"rev-0"` {
		t.Fatalf("providers ETag = %q", header.Get("ETag"))
	}
	if strings.Contains(string(body), "sk-integration-legacy") || strings.Contains(string(body), `"api_key"`) {
		t.Fatalf("providers leaked key material: %s", body)
	}
	var providers struct {
		Revision  uint64 `json:"revision"`
		Providers []struct {
			ID        string `json:"id"`
			HasAPIKey bool   `json:"hasApiKey"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(body, &providers); err != nil {
		t.Fatalf("decode providers: %v", err)
	}
	if providers.Revision != 0 || len(providers.Providers) != 1 ||
		providers.Providers[0].ID != "legacy-translate" || !providers.Providers[0].HasAPIKey {
		t.Fatalf("unexpected providers: %s", body)
	}
}

func TestAdminStoreErrorDoesNotTakeDownPublicRoutes(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "providers.json")
	if err := os.WriteFile(storePath, []byte("unreadable"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROVIDER_STORE_PATH", storePath)
	t.Setenv("PROVIDER_CONFIG_KEY", "")
	adminPassword := "store-error-admin-password"
	t.Setenv(admin.PasswordEnv, adminPassword)

	cfg := ConfigFromEnv()
	if cfg.ProviderStore != nil || cfg.ProviderStoreErr == nil {
		t.Fatalf("expected store startup error: store=%v err=%v", cfg.ProviderStore, cfg.ProviderStoreErr)
	}
	server := httptest.NewServer(New(cfg))
	defer server.Close()
	client := adminClient(t)

	status, _, body := adminRequest(t, client, http.MethodGet, server.URL+"/api/health", "", nil)
	if status != http.StatusOK {
		t.Fatalf("health = %d body=%s", status, body)
	}

	status, _, body = adminRequest(t, client, http.MethodGet, server.URL+"/admin/api/session", "", nil)
	if status != http.StatusOK {
		t.Fatalf("session = %d body=%s", status, body)
	}
	var session struct {
		CSRF        string `json:"csrf"`
		Persistence struct {
			Ready    bool   `json:"ready"`
			Code     string `json:"code"`
			Category string `json:"category"`
		} `json:"persistence"`
	}
	if err := json.Unmarshal(body, &session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if session.CSRF == "" || session.Persistence.Ready ||
		session.Persistence.Code != "STORE_KEY_MISSING" || session.Persistence.Category != "persistence" {
		t.Fatalf("unexpected persistence status: %s", body)
	}

	loginBody, _ := json.Marshal(map[string]string{"password": adminPassword})
	status, _, body = adminRequest(t, client, http.MethodPost, server.URL+"/admin/api/login", string(loginBody), map[string]string{
		"Content-Type": "application/json",
		"Origin":       server.URL,
		"X-CSRF-Token": session.CSRF,
	})
	if status != http.StatusOK {
		t.Fatalf("login = %d body=%s", status, body)
	}

	status, header, body := adminRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("providers with store error = %d body=%s", status, body)
	}
	if header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), `"code":"STORE_KEY_MISSING"`) {
		t.Fatalf("unexpected providers error: headers=%v body=%s", header, body)
	}
}
