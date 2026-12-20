package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"xpost/internal/admin"
)

func TestAdminModelsEndpointMountedThroughApp(t *testing.T) {
	apiKey := "sk-app-models-secret-12345"
	adminPassword := "app-models-admin-password"
	var mu sync.Mutex
	hits := 0
	lastPath := ""
	lastAuth := ""
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":" app-model "},{"id":"other-model"},{"id":"app-model"}]}`)
	}))
	defer upstream.Close()

	storePath := filepath.Join(t.TempDir(), "providers.json")
	storeKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	t.Setenv("ALLOW_PRIVATE_AI_BASE", "1")
	t.Setenv("PROVIDER_STORE_PATH", storePath)
	t.Setenv("PROVIDER_CONFIG_KEY", storeKey)
	t.Setenv("TRANSLATE_BASE", upstream.URL+"/v1")
	t.Setenv("TRANSLATE_KEY", apiKey)
	t.Setenv("TRANSLATE_MODEL", "legacy-model")
	t.Setenv("TRANSLATE_TIMEOUT", "5s")
	t.Setenv(admin.PasswordEnv, adminPassword)

	cfg := ConfigFromEnv()
	if cfg.ProviderStore == nil || cfg.ProviderStoreErr != nil {
		t.Fatalf("provider store not opened: store=%v err=%v", cfg.ProviderStore, cfg.ProviderStoreErr)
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
		t.Fatalf("decode session: %v body=%s", err, body)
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
	var login struct {
		CSRF string `json:"csrf"`
	}
	if err := json.Unmarshal(body, &login); err != nil || login.CSRF == "" {
		t.Fatalf("decode login: %v body=%s", err, body)
	}

	status, header, body := adminRequest(t, client, http.MethodPost,
		server.URL+"/admin/api/providers/legacy-translate/models", `{}`, map[string]string{
			"Content-Type": "application/json",
			"Origin":       server.URL,
			"X-CSRF-Token": login.CSRF,
		})
	if status != http.StatusOK {
		t.Fatalf("models = %d body=%s", status, body)
	}
	if header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", header.Get("Cache-Control"))
	}
	var result admin.ProviderModelsResponse
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if result.ProviderID != "legacy-translate" || result.Count != 2 ||
		strings.Join(result.Models, ",") != "app-model,other-model" {
		t.Fatalf("models result = %+v", result)
	}
	if strings.Contains(string(body), apiKey) {
		t.Fatalf("models response leaked api key: %s", body)
	}
	mu.Lock()
	gotHits, gotPath, gotAuth := hits, lastPath, lastAuth
	mu.Unlock()
	if gotHits != 1 || gotPath != "/v1/models" || gotAuth != "Bearer "+apiKey {
		t.Fatalf("upstream request hits=%d path=%q auth=%q", gotHits, gotPath, gotAuth)
	}
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("models fetch unexpectedly wrote provider store: err=%v", err)
	}

	// The admin route remains protected through the app mount.
	status, _, body = adminRequest(t, adminClient(t), http.MethodPost,
		server.URL+"/admin/api/providers/legacy-translate/models", `{}`, map[string]string{
			"Content-Type": "application/json",
			"Origin":       server.URL,
			"X-CSRF-Token": "not-a-session",
		})
	if status != http.StatusUnauthorized || !strings.Contains(string(body), `"UNAUTHENTICATED"`) {
		t.Fatalf("unauthenticated models request = %d body=%s", status, body)
	}
}
