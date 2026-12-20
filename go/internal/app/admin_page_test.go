package app

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xpost/internal/admin"
)

func adminPagePublicDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "public")
	if info, err := os.Stat(filepath.Join(dir, "admin", "providers.html")); err != nil || info.IsDir() {
		t.Fatalf("admin page assets missing in %s: %v", dir, err)
	}
	return dir
}

func TestAdminProvidersPageServedWhenAdminDisabled(t *testing.T) {
	t.Setenv(admin.PasswordEnv, "")
	cfg := ConfigFromEnv()
	cfg.PublicDir = adminPagePublicDir(t)
	srv := httptest.NewServer(New(cfg))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/admin/providers")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page status = %d body=%s", resp.StatusCode, body)
	}
	html := string(body)
	for _, want := range []string{
		`<meta name="robots" content="noindex,nofollow">`,
		`id="login-form"`,
		`/admin/providers.css`,
		`/admin/providers.js`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("page missing %q", want)
		}
	}
	for _, forbidden := range []string{"provider-editor", "Legacy Translate", "index-translate"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("unauthenticated page shell leaked %q", forbidden)
		}
	}
	if got := resp.Header.Get("X-Robots-Tag"); !strings.Contains(got, "noindex") || !strings.Contains(got, "nofollow") {
		t.Fatalf("page X-Robots-Tag = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("page Cache-Control = %q", got)
	}
	if got := resp.Header.Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") || !strings.Contains(got, "frame-ancestors 'none'") {
		t.Fatalf("page CSP = %q", got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("page X-Frame-Options = %q", got)
	}

	for path, contentType := range map[string]string{
		"/admin/providers.js":  "javascript",
		"/admin/providers.css": "text/css",
	} {
		asset, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		asset.Body.Close()
		if asset.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", path, asset.StatusCode)
		}
		if got := asset.Header.Get("Content-Type"); !strings.Contains(got, contentType) {
			t.Fatalf("%s Content-Type = %q", path, got)
		}
		if got := asset.Header.Get("X-Robots-Tag"); !strings.Contains(got, "noindex") {
			t.Fatalf("%s X-Robots-Tag = %q", path, got)
		}
	}

	for _, path := range []string{"/admin/api/session", "/admin/api/providers"} {
		api, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		api.Body.Close()
		if api.StatusCode != http.StatusNotFound {
			t.Fatalf("%s with admin disabled = %d, want 404", path, api.StatusCode)
		}
	}
	for _, path := range []string{"/", "/api/health"} {
		public, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		public.Body.Close()
		if public.StatusCode != http.StatusOK {
			t.Fatalf("public %s = %d", path, public.StatusCode)
		}
	}
}

func TestAdminProvidersPageKeepsAdminAPIProtected(t *testing.T) {
	pageDir := adminPagePublicDir(t)
	handler := New(Config{
		StartedAt:        time.Now(),
		PublicDir:        pageDir,
		AdminPassword:    "admin-page-test-password",
		ProviderStoreErr: errors.New("store intentionally unavailable in test"),
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	page, err := http.Get(srv.URL + "/admin/providers")
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Fatalf("page status = %d", page.StatusCode)
	}

	session, err := http.Get(srv.URL + "/admin/api/session")
	if err != nil {
		t.Fatal(err)
	}
	sessionBody, _ := io.ReadAll(session.Body)
	session.Body.Close()
	if session.StatusCode != http.StatusOK || !strings.Contains(string(sessionBody), `"authenticated":false`) {
		t.Fatalf("session = %d body=%s", session.StatusCode, sessionBody)
	}

	providers, err := http.Get(srv.URL + "/admin/api/providers")
	if err != nil {
		t.Fatal(err)
	}
	providersBody, _ := io.ReadAll(providers.Body)
	providers.Body.Close()
	if providers.StatusCode != http.StatusUnauthorized || !strings.Contains(string(providersBody), `"UNAUTHENTICATED"`) {
		t.Fatalf("unauthenticated providers = %d body=%s", providers.StatusCode, providersBody)
	}

	unknown, err := http.Get(srv.URL + "/admin/does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	unknown.Body.Close()
	if unknown.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown admin route = %d", unknown.StatusCode)
	}

	for _, name := range []string{"index.html", "tweet.html", "style.css"} {
		data, err := os.ReadFile(filepath.Join(pageDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "/admin/providers") {
			t.Fatalf("public %s must not link to the admin surface", name)
		}
	}
}
