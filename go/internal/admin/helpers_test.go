package admin

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"xpost/internal/logging"
	"xpost/internal/provider"
)

const testAdminPassword = "correct-horse-battery-staple"

type testClock struct {
	mu      sync.Mutex
	current time.Time
}

func newTestClock() *testClock {
	return &testClock{current: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *testClock) Advance(delta time.Duration) {
	c.mu.Lock()
	c.current = c.current.Add(delta)
	c.mu.Unlock()
}

func testProviderKey() string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return base64.StdEncoding.EncodeToString(key)
}

func newTestStore(t *testing.T, allowPrivate bool) *provider.FileStore {
	t.Helper()
	store, err := provider.NewFileStore(provider.StoreOptions{
		Path:             filepath.Join(t.TempDir(), "providers.json"),
		Key:              testProviderKey(),
		AllowPrivateBase: allowPrivate,
		Now:              func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	return store
}

func startAdmin(t *testing.T, cfg Config) (*httptest.Server, *testClock) {
	t.Helper()
	clock := newTestClock()
	if cfg.Now == nil {
		cfg.Now = clock.Now
	}
	server := httptest.NewServer(New(cfg))
	t.Cleanup(server.Close)
	return server, clock
}

type testResponse struct {
	Status  int
	Header  http.Header
	Body    []byte
	JSON    map[string]any
	Cookies []*http.Cookie
}

func doRequest(t *testing.T, client *http.Client, method, url, body string, headers map[string]string) testResponse {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequest(method, url, reader)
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
	var decoded map[string]any
	if len(data) > 0 {
		_ = json.Unmarshal(data, &decoded)
	}
	return testResponse{
		Status: response.StatusCode, Header: response.Header, Body: data,
		JSON: decoded, Cookies: response.Cookies(),
	}
}

func newJarClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func jsonBody(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(data)
}

func getSession(t *testing.T, client *http.Client, base string) testResponse {
	t.Helper()
	response := doRequest(t, client, http.MethodGet, base+"/admin/api/session", "", nil)
	if response.Status != http.StatusOK {
		t.Fatalf("GET session = %d body=%s", response.Status, response.Body)
	}
	return response
}

func sessionCSRF(t *testing.T, response testResponse) string {
	t.Helper()
	csrf, _ := response.JSON["csrf"].(string)
	if csrf == "" {
		t.Fatalf("session response missing csrf: %s", response.Body)
	}
	return csrf
}

func loginAdmin(t *testing.T, client *http.Client, base, password string) (string, testResponse) {
	t.Helper()
	session := getSession(t, client, base)
	csrf := sessionCSRF(t, session)
	response := doRequest(t, client, http.MethodPost, base+"/admin/api/login", jsonBody(t, map[string]string{"password": password}), map[string]string{
		"Content-Type": "application/json",
		"Origin":       base,
		"X-CSRF-Token": csrf,
	})
	if next, _ := response.JSON["csrf"].(string); next != "" {
		csrf = next
	}
	return csrf, response
}

func adminHeaders(base, csrf string) map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"Origin":       base,
		"X-CSRF-Token": csrf,
	}
}

func assertAdminHeaders(t *testing.T, header http.Header) {
	t.Helper()
	if got := header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q", got)
	}
	if got := header.Get("Content-Security-Policy"); got != "default-src 'self'; frame-ancestors 'none'" {
		t.Fatalf("CSP = %q", got)
	}
	if got := header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	robots := strings.ToLower(header.Get("X-Robots-Tag"))
	if !strings.Contains(robots, "noindex") || !strings.Contains(robots, "nofollow") {
		t.Fatalf("X-Robots-Tag = %q", header.Get("X-Robots-Tag"))
	}
	if got := header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("unexpected CORS header %q", got)
	}
}

func assertAPIError(t *testing.T, response testResponse, status int, code, category string) map[string]any {
	t.Helper()
	if response.Status != status {
		t.Fatalf("status = %d, want %d; body=%s", response.Status, status, response.Body)
	}
	assertAdminHeaders(t, response.Header)
	errorValue, ok := response.JSON["error"].(map[string]any)
	if !ok {
		t.Fatalf("missing error object: %s", response.Body)
	}
	if errorValue["code"] != code {
		t.Fatalf("error code = %v, want %s; body=%s", errorValue["code"], code, response.Body)
	}
	if errorValue["category"] != category {
		t.Fatalf("error category = %v, want %s; body=%s", errorValue["category"], category, response.Body)
	}
	if _, ok := errorValue["durationMs"].(float64); !ok {
		t.Fatalf("missing durationMs: %s", response.Body)
	}
	return errorValue
}

func findResponseCookie(response testResponse, name string) *http.Cookie {
	for _, cookie := range response.Cookies {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	return &logs
}

func assertCookieAttributes(t *testing.T, cookie *http.Cookie, maxAge int, secure bool) {
	t.Helper()
	if cookie == nil {
		t.Fatal("missing cookie")
	}
	if cookie.Path != "/admin" {
		t.Fatalf("cookie path = %q", cookie.Path)
	}
	if !cookie.HttpOnly {
		t.Fatal("cookie must be HttpOnly")
	}
	if cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie SameSite = %v", cookie.SameSite)
	}
	if cookie.MaxAge != maxAge {
		t.Fatalf("cookie MaxAge = %d, want %d", cookie.MaxAge, maxAge)
	}
	if cookie.Secure != secure {
		t.Fatalf("cookie Secure = %v, want %v", cookie.Secure, secure)
	}
}

func requireIntHeader(t *testing.T, header http.Header, name string) int {
	t.Helper()
	value := header.Get(name)
	if value == "" {
		t.Fatalf("missing %s", name)
	}
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		t.Fatalf("%s = %q", name, value)
	}
	return number
}

// directRequest executes against a Handler without a network listener; useful
// for asserting Secure cookies over an HTTPS request.
func directRequest(handler http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "https://xpost.example"+path, strings.NewReader(body))
	request.TLS = &tls.ConnectionState{}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func loginPayload(password string) string {
	data, _ := json.Marshal(map[string]string{"password": password})
	return string(data)
}
