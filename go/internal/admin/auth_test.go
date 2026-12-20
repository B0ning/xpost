package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdminDisabledWithoutPassword(t *testing.T) {
	for _, password := range []string{"", "   \t"} {
		handler := New(Config{Password: password})
		requests := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/admin/api/session", ""},
			{http.MethodPost, "/admin/api/login", `{}`},
			{http.MethodGet, "/admin/api/providers", ""},
			{http.MethodGet, "/admin", ""},
			{http.MethodGet, "/admin/unknown", ""},
		}
		for _, item := range requests {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(item.method, item.path, strings.NewReader(item.body))
			handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("password=%q %s %s = %d, want 404", password, item.method, item.path, recorder.Code)
			}
			assertAdminHeaders(t, recorder.Header())
			if strings.Contains(recorder.Body.String(), testAdminPassword) {
				t.Fatalf("disabled response leaked password material: %s", recorder.Body)
			}
		}
	}
}

func TestLoginSessionCookieRotationLogoutAndHeaders(t *testing.T) {
	store := newTestStore(t, false)
	server, _ := startAdmin(t, Config{Password: testAdminPassword, Store: store})
	client := newJarClient(t)

	session := getSession(t, client, server.URL)
	assertAdminHeaders(t, session.Header)
	if session.JSON["authenticated"] != false {
		t.Fatalf("anonymous session authenticated=true: %s", session.Body)
	}
	csrf := sessionCSRF(t, session)
	initialCSRF := csrf
	if len(csrf) < 32 {
		t.Fatalf("csrf too short: %q", csrf)
	}
	persistence, _ := session.JSON["persistence"].(map[string]any)
	if persistence["ready"] != true || persistence["code"] != "OK" {
		t.Fatalf("persistence status wrong: %s", session.Body)
	}
	csrfCookie := findResponseCookie(session, CSRFCookieName)
	assertCookieAttributes(t, csrfCookie, SessionMaxAgeSeconds, false)

	validHeaders := func() map[string]string {
		return adminHeaders(server.URL, csrf)
	}
	cases := []struct {
		name       string
		headers    map[string]string
		pathSuffix string
		body       string
		status     int
		code       string
		category   string
	}{
		{"wrong content type", map[string]string{"Content-Type": "text/plain", "Origin": server.URL, "X-CSRF-Token": csrf}, "", loginPayload(testAdminPassword), http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "request"},
		{"missing origin", map[string]string{"Content-Type": "application/json", "X-CSRF-Token": csrf}, "", loginPayload(testAdminPassword), http.StatusForbidden, "ORIGIN_FORBIDDEN", "origin"},
		{"wrong origin", map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example", "X-CSRF-Token": csrf}, "", loginPayload(testAdminPassword), http.StatusForbidden, "ORIGIN_FORBIDDEN", "origin"},
		{"missing csrf", map[string]string{"Content-Type": "application/json", "Origin": server.URL}, "", loginPayload(testAdminPassword), http.StatusForbidden, "CSRF_FAILED", "csrf"},
		{"wrong csrf", map[string]string{"Content-Type": "application/json", "Origin": server.URL, "X-CSRF-Token": "wrong-token"}, "", loginPayload(testAdminPassword), http.StatusForbidden, "CSRF_FAILED", "csrf"},
		{"password in query rejected", validHeaders(), "?password=" + testAdminPassword, loginPayload(testAdminPassword), http.StatusBadRequest, "INVALID_REQUEST", "request"},
		{"wrong password", validHeaders(), "", loginPayload("wrong-password"), http.StatusUnauthorized, "INVALID_CREDENTIALS", "auth"},
		{"empty password", validHeaders(), "", loginPayload(""), http.StatusUnauthorized, "INVALID_CREDENTIALS", "auth"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/login"+tc.pathSuffix, tc.body, tc.headers)
			assertAPIError(t, response, tc.status, tc.code, tc.category)
			if strings.Contains(string(response.Body), testAdminPassword) || strings.Contains(string(response.Body), "wrong-password") {
				t.Fatalf("error response leaked password: %s", response.Body)
			}
		})
	}

	csrf, login := loginAdmin(t, client, server.URL, testAdminPassword)
	if login.Status != http.StatusOK {
		t.Fatalf("login = %d body=%s", login.Status, login.Body)
	}
	assertAdminHeaders(t, login.Header)
	if login.JSON["authenticated"] != true {
		t.Fatalf("login authenticated=%v", login.JSON["authenticated"])
	}
	if csrf == initialCSRF {
		t.Fatal("login did not rotate csrf")
	}
	sessionCookie := findResponseCookie(login, SessionCookieName)
	assertCookieAttributes(t, sessionCookie, SessionMaxAgeSeconds, false)
	if len(sessionCookie.Value) < 32 || sessionCookie.Value == csrf {
		t.Fatalf("unexpected session cookie/csrf")
	}
	if _, ok := login.JSON["expiresAt"].(string); !ok {
		t.Fatalf("login missing expiresAt: %s", login.Body)
	}

	authenticated := getSession(t, client, server.URL)
	if authenticated.JSON["authenticated"] != true || sessionCSRF(t, authenticated) != csrf {
		t.Fatalf("authenticated session wrong: %s", authenticated.Body)
	}

	// Logging in again rotates the session id and invalidates the old cookie.
	rotatedCSRF, rotated := loginAdmin(t, client, server.URL, testAdminPassword)
	if rotated.Status != http.StatusOK {
		t.Fatalf("rotate login = %d body=%s", rotated.Status, rotated.Body)
	}
	rotatedCookie := findResponseCookie(rotated, SessionCookieName)
	if rotatedCookie == nil || rotatedCookie.Value == sessionCookie.Value {
		t.Fatal("login did not rotate session id")
	}
	oldClient := &http.Client{Timeout: 5 * time.Second, Transport: roundTripWithCookie(sessionCookie)}
	oldSession := getSession(t, oldClient, server.URL)
	if oldSession.JSON["authenticated"] != false {
		t.Fatalf("old session survived rotation: %s", oldSession.Body)
	}

	logoutHeaders := adminHeaders(server.URL, rotatedCSRF)
	delete(logoutHeaders, "X-CSRF-Token")
	noCSRF := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/logout", `{}`, logoutHeaders)
	assertAPIError(t, noCSRF, http.StatusForbidden, "CSRF_FAILED", "csrf")

	logout := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/logout", `{}`, adminHeaders(server.URL, rotatedCSRF))
	if logout.Status != http.StatusOK {
		t.Fatalf("logout = %d body=%s", logout.Status, logout.Body)
	}
	assertAdminHeaders(t, logout.Header)
	if logout.JSON["authenticated"] != false {
		t.Fatalf("logout body: %s", logout.Body)
	}
	cleared := findResponseCookie(logout, SessionCookieName)
	if cleared == nil || cleared.Value != "" || cleared.MaxAge >= 0 {
		t.Fatalf("session cookie not cleared: %+v", cleared)
	}
	if clearCSRF := findResponseCookie(logout, CSRFCookieName); clearCSRF == nil || clearCSRF.Value != "" || clearCSRF.MaxAge >= 0 {
		t.Fatalf("csrf cookie not cleared: %+v", clearCSRF)
	}
	afterLogout := &http.Client{Timeout: 5 * time.Second, Transport: roundTripWithCookie(rotatedCookie)}
	if response := doRequest(t, afterLogout, http.MethodGet, server.URL+"/admin/api/providers", "", nil); response.Status != http.StatusUnauthorized {
		t.Fatalf("providers after logout = %d", response.Status)
	}
	if response := doRequest(t, client, http.MethodPost, server.URL+"/admin/api/logout", `{}`, adminHeaders(server.URL, rotatedCSRF)); response.Status != http.StatusUnauthorized {
		t.Fatalf("second logout = %d", response.Status)
	}
}

type cookieTransport struct {
	cookie *http.Cookie
}

func roundTripWithCookie(cookie *http.Cookie) http.RoundTripper {
	return &cookieTransport{cookie: cookie}
}

func (c *cookieTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	if c.cookie != nil {
		clone.AddCookie(c.cookie)
	}
	return http.DefaultTransport.RoundTrip(clone)
}

func TestSecureCookieAttributesOnHTTPS(t *testing.T) {
	store := newTestStore(t, false)
	handler := New(Config{Password: testAdminPassword, PublicBase: "https://xpost.example", Store: store})
	get := directRequest(handler, http.MethodGet, "/admin/api/session", "", nil)
	if get.Code != http.StatusOK {
		t.Fatalf("session = %d", get.Code)
	}
	csrfCookie := findRecorderCookie(get, CSRFCookieName)
	assertCookieAttributes(t, csrfCookie, SessionMaxAgeSeconds, true)
	var sessionBody map[string]any
	if err := json.Unmarshal(get.Body.Bytes(), &sessionBody); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	csrf, _ := sessionBody["csrf"].(string)
	if csrf == "" {
		t.Fatal("missing csrf")
	}
	headers := map[string]string{
		"Content-Type": "application/json",
		"Origin":       "https://xpost.example",
		"X-CSRF-Token": csrf,
		"Cookie":       CSRFCookieName + "=" + csrfCookie.Value,
	}
	login := directRequest(handler, http.MethodPost, "/admin/api/login", loginPayload(testAdminPassword), headers)
	if login.Code != http.StatusOK {
		t.Fatalf("login = %d body=%s", login.Code, login.Body)
	}
	sessionCookie := findRecorderCookie(login, SessionCookieName)
	assertCookieAttributes(t, sessionCookie, SessionMaxAgeSeconds, true)
}

func findRecorderCookie(recorder *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func postLogin(t *testing.T, client *http.Client, base, csrf, password, ip string) testResponse {
	t.Helper()
	headers := map[string]string{
		"Content-Type": "application/json",
		"Origin":       base,
		"X-CSRF-Token": csrf,
	}
	if ip != "" {
		headers["X-Forwarded-For"] = ip
	}
	return doRequest(t, client, http.MethodPost, base+"/admin/api/login", loginPayload(password), headers)
}

func TestLoginRateLimitsPerIPAndGlobal(t *testing.T) {
	t.Run("per IP", func(t *testing.T) {
		server, clock := startAdmin(t, Config{Password: testAdminPassword, Store: newTestStore(t, false)})
		client := newJarClient(t)
		session := getSession(t, client, server.URL)
		csrf := sessionCSRF(t, session)
		for attempt := 1; attempt <= LoginPerIPLimit; attempt++ {
			response := postLogin(t, client, server.URL, csrf, "wrong", "203.0.113.10")
			assertAPIError(t, response, http.StatusUnauthorized, "INVALID_CREDENTIALS", "auth")
		}
		limited := postLogin(t, client, server.URL, csrf, "wrong", "203.0.113.10")
		assertAPIError(t, limited, http.StatusTooManyRequests, "RATE_LIMITED", "rate_limit")
		requireIntHeader(t, limited.Header, "Retry-After")
		if correct := postLogin(t, client, server.URL, csrf, testAdminPassword, "203.0.113.10"); correct.Status != http.StatusTooManyRequests {
			t.Fatalf("correct password while limited = %d", correct.Status)
		}
		clock.Advance(LoginRateWindow + time.Second)
		success := postLogin(t, client, server.URL, csrf, testAdminPassword, "203.0.113.10")
		if success.Status != http.StatusOK {
			t.Fatalf("login after window = %d body=%s", success.Status, success.Body)
		}
	})

	t.Run("global", func(t *testing.T) {
		server, _ := startAdmin(t, Config{Password: testAdminPassword, Store: newTestStore(t, false)})
		client := newJarClient(t)
		session := getSession(t, client, server.URL)
		csrf := sessionCSRF(t, session)
		for ipIndex := 0; ipIndex < 4; ipIndex++ {
			ip := "198.51.100." + string(rune('1'+ipIndex))
			for attempt := 1; attempt <= LoginPerIPLimit; attempt++ {
				response := postLogin(t, client, server.URL, csrf, "wrong", ip)
				assertAPIError(t, response, http.StatusUnauthorized, "INVALID_CREDENTIALS", "auth")
			}
		}
		limited := postLogin(t, client, server.URL, csrf, "wrong", "198.51.100.99")
		assertAPIError(t, limited, http.StatusTooManyRequests, "RATE_LIMITED", "rate_limit")
		requireIntHeader(t, limited.Header, "Retry-After")
	})
}

func TestSessionExpiryAndCapacity(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		server, clock := startAdmin(t, Config{Password: testAdminPassword, Store: newTestStore(t, false)})
		client := newJarClient(t)
		_, login := loginAdmin(t, client, server.URL, testAdminPassword)
		if login.Status != http.StatusOK {
			t.Fatalf("login = %d", login.Status)
		}
		clock.Advance(SessionTTL + time.Second)
		session := getSession(t, client, server.URL)
		if session.JSON["authenticated"] != false {
			t.Fatalf("expired session still authenticated: %s", session.Body)
		}
		providers := doRequest(t, client, http.MethodGet, server.URL+"/admin/api/providers", "", nil)
		assertAPIError(t, providers, http.StatusUnauthorized, "UNAUTHENTICATED", "auth")
	})

	t.Run("capacity", func(t *testing.T) {
		server, clock := startAdmin(t, Config{Password: testAdminPassword, Store: newTestStore(t, false)})
		firstClient := newJarClient(t)
		var lastClient *http.Client
		for index := 0; index < MaxSessions+1; index++ {
			if index > 0 {
				clock.Advance(LoginRateWindow + time.Second)
			}
			client := newJarClient(t)
			_, login := loginAdmin(t, client, server.URL, testAdminPassword)
			if login.Status != http.StatusOK {
				t.Fatalf("login %d = %d body=%s", index, login.Status, login.Body)
			}
			if index == 0 {
				firstClient = client
			}
			lastClient = client
		}
		first := getSession(t, firstClient, server.URL)
		if first.JSON["authenticated"] != false {
			t.Fatalf("oldest session was not evicted")
		}
		last := getSession(t, lastClient, server.URL)
		if last.JSON["authenticated"] != true {
			t.Fatalf("newest session was evicted: %s", last.Body)
		}
	})
}
