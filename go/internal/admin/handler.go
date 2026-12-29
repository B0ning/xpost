package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"xpost/internal/clientip"
	"xpost/internal/logging"
	"xpost/internal/provider"
	"xpost/internal/trace"
)

type adminResponseWriter struct {
	http.ResponseWriter
	status int
	code   string
}

func (w *adminResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *adminResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *adminResponseWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

// Handler serves /admin/*. Mount it at /admin and /admin/ in the main mux.
type Handler struct {
	cfg          Config
	passwordSet  bool
	passwordHash [32]byte
	publicOrigin string
	publicScheme string
	allowed      map[string]struct{}

	now                   func() time.Time
	providerTestTimeout   time.Duration
	providerModelsTimeout time.Duration
	chainTestTimeout      time.Duration

	mu           sync.Mutex
	sessions     map[string]*session
	loginLimiter *windowLimiter
	testLimiter  *windowLimiter
}

type session struct {
	csrf      string
	createdAt time.Time
	expiresAt time.Time
}

type apiError struct {
	Code       string   `json:"code"`
	Category   string   `json:"category"`
	DurationMS int64    `json:"durationMs"`
	Problems   []string `json:"problems,omitempty"`
}

type errorEnvelope struct {
	Error apiError `json:"error"`
}

// New builds the admin handler. Missing/whitespace Password disables the whole
// /admin surface; there is never a built-in default password.
func New(cfg Config) *Handler {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	h := &Handler{
		cfg:                   cfg,
		allowed:               map[string]struct{}{},
		now:                   now,
		providerTestTimeout:   cfg.ProviderTestTimeout,
		providerModelsTimeout: cfg.ProviderModelsTimeout,
		chainTestTimeout:      cfg.ChainTestTimeout,
		sessions:              map[string]*session{},
		loginLimiter:          newWindowLimiter(LoginPerIPLimit, LoginGlobalLimit, LoginRateWindow),
		testLimiter:           newWindowLimiter(ProviderTestPerIPLimit, ProviderTestGlobalLimit, ProviderTestRateWindow),
	}
	if h.providerTestTimeout <= 0 {
		h.providerTestTimeout = DefaultProviderTestTimeout
	}
	if h.providerModelsTimeout <= 0 {
		h.providerModelsTimeout = DefaultProviderModelsTimeout
	}
	if h.chainTestTimeout <= 0 {
		h.chainTestTimeout = DefaultChainTestTimeout
	}
	if strings.TrimSpace(cfg.Password) != "" {
		h.passwordSet = true
		h.passwordHash = sha256.Sum256([]byte(cfg.Password))
		// Register the admin password with the logging scrubber even though the
		// admin package never logs request bodies or credentials.
		logging.AddSecret(cfg.Password)
	}
	if base := strings.TrimSpace(cfg.PublicBase); base != "" {
		if u, err := url.Parse(base); err == nil {
			if origin, ok := canonicalOrigin(u.Scheme, u.Host); ok {
				h.publicOrigin = origin
				h.publicScheme = strings.ToLower(u.Scheme)
			}
		}
	}
	for _, raw := range cfg.AllowedOrigins {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		if origin, ok := canonicalOrigin(u.Scheme, u.Host); ok {
			h.allowed[origin] = struct{}{}
		}
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	op := "adm-" + trace.NewID()
	r = r.WithContext(logging.WithOperationID(r.Context(), op))
	w.Header().Set("X-Admin-Operation-ID", op)
	aw := &adminResponseWriter{ResponseWriter: w}
	w = aw
	action := adminAction(r.URL.Path, r.Method)
	logging.Emit(r.Context(), slog.LevelInfo, "admin operation", logging.Event{Name: "admin_operation", Stage: "start", Outcome: "started"}, slog.String("action", action))
	defer func() {
		status := aw.status
		if status == 0 {
			status = http.StatusOK
		}
		outcome := "ok"
		level := slog.LevelInfo
		if status >= 400 {
			outcome, level = "failed", slog.LevelWarn
		}
		logging.Emit(r.Context(), level, "admin operation", logging.Event{Name: "admin_operation", Stage: "finish", Outcome: outcome, ErrorCode: aw.code, Duration: time.Since(started)}, slog.String("action", action), slog.Int("http_status", status))
	}()
	h.setSecurityHeaders(w)
	if !h.passwordSet {
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "not_found", started)
		return
	}
	switch r.URL.Path {
	case "/admin/api/session":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, started, "GET")
			return
		}
		h.handleSession(w, r, started)
	case "/admin/api/login":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, started, "POST")
			return
		}
		h.handleLogin(w, r, started)
	case "/admin/api/logout":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, started, "POST")
			return
		}
		h.handleLogout(w, r, started)
	case "/admin/api/providers":
		switch r.Method {
		case http.MethodGet:
			h.handleProvidersGet(w, r, started)
		case http.MethodPut:
			h.handleProvidersPut(w, r, started)
		default:
			writeMethodNotAllowed(w, started, "GET, PUT")
		}
	case "/admin/api/chain/test":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, started, "POST")
			return
		}
		h.handleChainTest(w, r, started)
	default:
		if id, action, ok := providerActionID(r.URL.Path); ok {
			if r.Method != http.MethodPost {
				writeMethodNotAllowed(w, started, "POST")
				return
			}
			switch action {
			case "test":
				h.handleProviderTest(w, r, started, id)
			case "models":
				h.handleProviderModels(w, r, started, id)
			}
			return
		}
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "not_found", started)
	}
}

func adminAction(path, method string) string {
	switch path {
	case "/admin/api/session":
		return "session"
	case "/admin/api/login":
		return "login"
	case "/admin/api/logout":
		return "logout"
	case "/admin/api/providers":
		if method == http.MethodGet {
			return "providers_read"
		}
		if method == http.MethodPut {
			return "providers_save"
		}
		return "providers_method"
	case "/admin/api/chain/test":
		return "chain_test"
	}
	if _, action, ok := providerActionID(path); ok {
		return "provider_" + action
	}
	return "unknown"
}

func providerActionID(path string) (string, string, bool) {
	const prefix = "/admin/api/providers/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(path, prefix), "/")
	if len(parts) != 2 || parts[0] == "" || (parts[1] != "test" && parts[1] != "models") {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (h *Handler) setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeAPIError(w http.ResponseWriter, status int, code, category string, started time.Time, problems ...string) {
	if audit, ok := w.(*adminResponseWriter); ok {
		audit.code = code
	}
	duration := time.Since(started).Milliseconds()
	if duration < 0 {
		duration = 0
	}
	writeJSON(w, status, errorEnvelope{Error: apiError{
		Code: code, Category: category, DurationMS: duration, Problems: problems,
	}})
}

func writeMethodNotAllowed(w http.ResponseWriter, started time.Time, allow string) {
	w.Header().Set("Allow", allow)
	writeAPIError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "request", started)
}

func (h *Handler) writeRateLimited(w http.ResponseWriter, wait time.Duration, started time.Time) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
	writeAPIError(w, http.StatusTooManyRequests, "RATE_LIMITED", "rate_limit", started)
}

func (h *Handler) requireJSON(w http.ResponseWriter, r *http.Request, started time.Time) bool {
	raw := strings.TrimSpace(r.Header.Get("Content-Type"))
	if raw == "" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "request", started)
		return false
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		writeAPIError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "request", started)
		return false
	}
	return true
}

func (h *Handler) decodeBody(w http.ResponseWriter, r *http.Request, out any, allowEmpty bool, started time.Time) bool {
	if r.Body == nil {
		if allowEmpty {
			return true
		}
		writeAPIError(w, http.StatusBadRequest, "INVALID_JSON", "request", started)
		return false
	}
	reader := http.MaxBytesReader(w, r.Body, int64(MaxRequestBodyBytes))
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(out)
	if err != nil {
		if errors.Is(err, io.EOF) && allowEmpty {
			return true
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request", started)
			return false
		}
		writeAPIError(w, http.StatusBadRequest, "INVALID_JSON", "request", started)
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request", started)
			return false
		}
		writeAPIError(w, http.StatusBadRequest, "INVALID_JSON", "request", started)
		return false
	}
	return true
}

func (h *Handler) requireOrigin(w http.ResponseWriter, r *http.Request, started time.Time) bool {
	if !h.originAllowedRequest(r) {
		writeAPIError(w, http.StatusForbidden, "ORIGIN_FORBIDDEN", "origin", started)
		return false
	}
	return true
}

func (h *Handler) originAllowedRequest(r *http.Request) bool {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		return h.originAllowed(origin, r)
	}
	referer := strings.TrimSpace(r.Header.Get("Referer"))
	if referer == "" {
		return false
	}
	u, err := url.Parse(referer)
	if err != nil || u.User != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	return h.originAllowed(u.Scheme+"://"+u.Host, r)
}

func (h *Handler) originAllowed(origin string, r *http.Request) bool {
	if origin == "" || strings.EqualFold(origin, "null") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	canonical, ok := canonicalOrigin(u.Scheme, u.Host)
	if !ok {
		return false
	}
	if h.publicOrigin != "" && canonical == h.publicOrigin {
		return true
	}
	if requestOrigin, ok := canonicalOrigin(h.requestScheme(r), r.Host); ok && canonical == requestOrigin {
		return true
	}
	_, ok = h.allowed[canonical]
	return ok
}

func (h *Handler) requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if !clientip.TrustedPeer(r, h.cfg.TrustedProxies) {
		return "http"
	}
	values := r.Header.Values("X-Forwarded-Proto")
	if len(values) > 0 {
		value := values[len(values)-1]
		if index := strings.LastIndexByte(value, ','); index >= 0 {
			value = value[index+1:]
		}
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "http" || value == "https" {
			return value
		}
	}
	return "http"
}

func canonicalOrigin(scheme, host string) (string, bool) {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", false
	}
	u, err := url.Parse("//" + host)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" {
		return "", false
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return "", false
	}
	port := u.Port()
	if port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return "", false
		}
		if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
			port = ""
		}
	}
	if strings.Contains(hostname, ":") {
		hostname = "[" + hostname + "]"
	}
	if port != "" {
		hostname += ":" + port
	}
	return scheme + "://" + hostname, true
}

func randomToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func secretEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	left := sha256.Sum256([]byte(a))
	right := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(left[:], right[:]) == 1
}

func validTokenFormat(value string) bool {
	if len(value) < 32 || len(value) > 128 {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func (h *Handler) passwordMatches(candidate string) bool {
	if !h.passwordSet {
		return false
	}
	sum := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(sum[:], h.passwordHash[:]) == 1
}

func (h *Handler) lookupSession(raw string, now time.Time) *session {
	if raw == "" {
		return nil
	}
	key := tokenKey(raw)
	h.mu.Lock()
	defer h.mu.Unlock()
	found := h.sessions[key]
	if found == nil {
		return nil
	}
	if !now.Before(found.expiresAt) {
		delete(h.sessions, key)
		return nil
	}
	copy := *found
	return &copy
}

func (h *Handler) sessionFromRequest(r *http.Request) *session {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil
	}
	return h.lookupSession(cookie.Value, h.now().UTC())
}

func (h *Handler) deleteSession(raw string) {
	if raw == "" {
		return
	}
	h.mu.Lock()
	delete(h.sessions, tokenKey(raw))
	h.mu.Unlock()
}

func (h *Handler) createSession(now time.Time) (string, string, error) {
	raw, err := randomToken()
	if err != nil {
		return "", "", err
	}
	csrf, err := randomToken()
	if err != nil {
		return "", "", err
	}
	now = now.UTC()
	entry := &session{csrf: csrf, createdAt: now, expiresAt: now.Add(SessionTTL)}
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, existing := range h.sessions {
		if !now.Before(existing.expiresAt) {
			delete(h.sessions, key)
		}
	}
	if len(h.sessions) >= MaxSessions {
		var oldestKey string
		var oldest time.Time
		for key, existing := range h.sessions {
			if oldestKey == "" || existing.createdAt.Before(oldest) {
				oldestKey = key
				oldest = existing.createdAt
			}
		}
		if oldestKey != "" {
			delete(h.sessions, oldestKey)
		}
	}
	h.sessions[tokenKey(raw)] = entry
	return raw, csrf, nil
}

func (h *Handler) secureCookie(r *http.Request) bool {
	return h.publicScheme == "https" || h.requestScheme(r) == "https"
}

func (h *Handler) setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/admin",
		HttpOnly: true,
		Secure:   h.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	})
}

func (h *Handler) requireSession(w http.ResponseWriter, r *http.Request, started time.Time) (*session, bool) {
	session := h.sessionFromRequest(r)
	if session == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "auth", started)
		return nil, false
	}
	return session, true
}

func (h *Handler) requireCSRF(w http.ResponseWriter, r *http.Request, started time.Time, expected string) bool {
	token := strings.TrimSpace(r.Header.Get(CSRFHeaderName))
	if !secretEqual(token, expected) {
		writeAPIError(w, http.StatusForbidden, "CSRF_FAILED", "csrf", started)
		return false
	}
	return true
}

func (h *Handler) handleSession(w http.ResponseWriter, r *http.Request, started time.Time) {
	if session := h.sessionFromRequest(r); session != nil {
		writeJSON(w, http.StatusOK, SessionResponse{
			Authenticated: true,
			CSRF:          session.csrf,
			Persistence:   h.persistence(),
			ExpiresAt:     session.expiresAt.UTC().Format(time.RFC3339),
		})
		return
	}
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		h.setCookie(w, r, SessionCookieName, "", -1)
	}
	csrf := ""
	if cookie, err := r.Cookie(CSRFCookieName); err == nil && validTokenFormat(cookie.Value) {
		csrf = cookie.Value
	}
	if csrf == "" {
		token, err := randomToken()
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "TOKEN_FAILED", "internal", started)
			return
		}
		csrf = token
		h.setCookie(w, r, CSRFCookieName, csrf, SessionMaxAgeSeconds)
	}
	writeJSON(w, http.StatusOK, SessionResponse{
		Authenticated: false,
		CSRF:          csrf,
		Persistence:   h.persistence(),
	})
}

type loginRequest struct {
	Password string `json:"password"`
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request, started time.Time) {
	if !h.requireJSON(w, r, started) || !h.requireOrigin(w, r, started) {
		return
	}
	// A password is never accepted through the query string.
	if strings.TrimSpace(r.URL.RawQuery) != "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_REQUEST", "request", started)
		return
	}
	expectedCSRF := ""
	if session := h.sessionFromRequest(r); session != nil {
		expectedCSRF = session.csrf
	} else if cookie, err := r.Cookie(CSRFCookieName); err == nil {
		expectedCSRF = cookie.Value
	}
	if !h.requireCSRF(w, r, started, expectedCSRF) {
		return
	}
	var request loginRequest
	if !h.decodeBody(w, r, &request, false, started) {
		return
	}
	now := h.now().UTC()
	if allowed, wait := h.loginLimiter.allow(h.clientIP(r), now); !allowed {
		h.writeRateLimited(w, wait, started)
		return
	}
	if !h.passwordMatches(request.Password) {
		writeAPIError(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "auth", started)
		return
	}
	if old, err := r.Cookie(SessionCookieName); err == nil && old.Value != "" {
		h.deleteSession(old.Value)
	}
	raw, csrf, err := h.createSession(now)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "TOKEN_FAILED", "internal", started)
		return
	}
	h.setCookie(w, r, SessionCookieName, raw, SessionMaxAgeSeconds)
	writeJSON(w, http.StatusOK, SessionResponse{
		Authenticated: true,
		CSRF:          csrf,
		Persistence:   h.persistence(),
		ExpiresAt:     now.Add(SessionTTL).Format(time.RFC3339),
	})
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request, started time.Time) {
	if !h.requireJSON(w, r, started) || !h.requireOrigin(w, r, started) {
		return
	}
	session, ok := h.requireSession(w, r, started)
	if !ok || !h.requireCSRF(w, r, started, session.csrf) {
		return
	}
	if cookie, err := r.Cookie(SessionCookieName); err == nil {
		h.deleteSession(cookie.Value)
	}
	h.setCookie(w, r, SessionCookieName, "", -1)
	h.setCookie(w, r, CSRFCookieName, "", -1)
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
}

func storeErrorCode(err error) string {
	switch {
	case errors.Is(err, provider.ErrKeyMissing):
		return "STORE_KEY_MISSING"
	case errors.Is(err, provider.ErrCorrupt):
		return "STORE_CORRUPT"
	default:
		var validation *provider.ValidationError
		if errors.As(err, &validation) {
			return "STORE_INVALID"
		}
		return "STORE_UNAVAILABLE"
	}
}

func (h *Handler) persistence() PersistenceStatus {
	if h.cfg.StoreErr != nil {
		return PersistenceStatus{Ready: false, Code: storeErrorCode(h.cfg.StoreErr), Category: "persistence"}
	}
	if h.cfg.Store == nil {
		return PersistenceStatus{Ready: false, Code: "STORE_UNAVAILABLE", Category: "persistence"}
	}
	snapshot := h.cfg.Store.Snapshot()
	if snapshot == nil {
		return PersistenceStatus{Ready: false, Code: "STORE_UNAVAILABLE", Category: "persistence"}
	}
	return PersistenceStatus{
		Ready:    true,
		Source:   string(snapshot.Source()),
		Revision: snapshot.Revision(),
		Code:     "OK",
		Category: "ok",
	}
}

func (h *Handler) snapshotOrError(w http.ResponseWriter, started time.Time) (*provider.Snapshot, bool) {
	if h.cfg.StoreErr != nil {
		writeAPIError(w, http.StatusServiceUnavailable, storeErrorCode(h.cfg.StoreErr), "persistence", started)
		return nil, false
	}
	if h.cfg.Store == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "persistence", started)
		return nil, false
	}
	snapshot := h.cfg.Store.Snapshot()
	if snapshot == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "persistence", started)
		return nil, false
	}
	return snapshot, true
}
