// Package admin implements the authenticated /admin API for Xpost.
//
// Authentication is a single administrator password from ADMIN_PASSWORD,
// stored in memory sessions, protected by CSRF tokens and strict Origin
// checks. Provider configuration is persisted only through provider.ProviderStore
// and API keys are never returned by admin endpoints.
package admin

import (
	"context"
	"net"
	"os"
	"strings"
	"time"

	"xpost/internal/provider"
)

const (
	// PasswordEnv is the only source of the administrator password. When it is
	// empty or whitespace the whole /admin surface answers 404.
	PasswordEnv = "ADMIN_PASSWORD"

	SessionCookieName = "admin_session"
	CSRFCookieName    = "admin_csrf"
	CSRFHeaderName    = "X-CSRF-Token"

	SessionTTL           = 12 * time.Hour
	SessionMaxAgeSeconds = 43200
	MaxSessions          = 32
	MaxRequestBodyBytes  = provider.MaxDocumentBytes

	LoginPerIPLimit  = 5
	LoginGlobalLimit = 20
	LoginRateWindow  = 5 * time.Minute

	ProviderTestPerIPLimit         = 10
	ProviderTestGlobalLimit        = 30
	ProviderTestRateWindow         = time.Minute
	DefaultProviderTestTimeout     = 8 * time.Second
	DefaultProviderModelsTimeout   = 8 * time.Second
	DefaultChainTestTimeout        = 15 * time.Second
	DefaultProviderTestText        = "Hello"
	MaxProviderTestRunes           = 200
	MaxProviderModelsResponseBytes = 1 << 20
	MaxChainTextRunes              = 500
	MaxChainOutputRunes            = 4000
)

// PasswordFromEnv reads the explicit administrator password. Whitespace-only
// values count as unset; there is no built-in default.
func PasswordFromEnv() string {
	value := os.Getenv(PasswordEnv)
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return value
}

// Config configures the admin handler.
type Config struct {
	// Password is the administrator password. Empty/whitespace disables the
	// whole /admin surface with 404.
	Password string
	// PublicBase is the externally visible origin, e.g. https://xpost.example.
	PublicBase string
	// AllowedOrigins optionally adds exact origins (scheme://host[:port]) to
	// the Origin/Referer allowlist.
	AllowedOrigins []string
	// Store is the provider configuration backend. StoreErr records a startup
	// failure; it is reported safely as persistence status instead of crashing
	// the public service.
	Store    provider.ProviderStore
	StoreErr error
	// ChainTester is injected by the fallback engine (#25). When nil,
	// /admin/api/chain/test returns CHAIN_TESTER_UNAVAILABLE.
	ChainTester ChainTester
	// Now is injectable for tests; defaults to time.Now.
	Now func() time.Time
	// Test/model timeouts are injectable for tests; providers are additionally
	// capped by their configured timeout_ms.
	ProviderTestTimeout   time.Duration
	ProviderModelsTimeout time.Duration
	ChainTestTimeout      time.Duration
	// TrustedProxies are the reverse proxy peer ranges whose X-Forwarded-For
	// header is honored. Nil/empty means loopback only.
	TrustedProxies []*net.IPNet
}

// PersistenceStatus is the key-free health summary of the provider store.
type PersistenceStatus struct {
	Ready    bool   `json:"ready"`
	Source   string `json:"source,omitempty"`
	Revision uint64 `json:"revision,omitempty"`
	Code     string `json:"code,omitempty"`
	Category string `json:"category,omitempty"`
}

// SessionResponse is returned by GET /admin/api/session and login/logout.
type SessionResponse struct {
	Authenticated bool              `json:"authenticated"`
	CSRF          string            `json:"csrf"`
	Persistence   PersistenceStatus `json:"persistence"`
	ExpiresAt     string            `json:"expiresAt,omitempty"`
}

// ChainStep is one enabled provider in the effective fallback order.
type ChainStep struct {
	GroupID      string `json:"groupId"`
	GroupName    string `json:"groupName"`
	ProviderID   string `json:"providerId"`
	ProviderName string `json:"providerName"`
	Model        string `json:"model"`
}

// ProvidersResponse is the key-free view returned by provider GET/PUT.
type ProvidersResponse struct {
	SchemaVersion  int                     `json:"schemaVersion"`
	Revision       uint64                  `json:"revision"`
	Source         provider.Source         `json:"source"`
	Providers      []provider.ProviderView `json:"providers"`
	Groups         []provider.Group        `json:"groups"`
	EffectiveChain []ChainStep             `json:"effectiveChain"`
}

// ProviderTestResponse is the classified result of a saved-provider check.
// It never contains raw upstream response bodies, URLs or credentials.
type ProviderTestResponse struct {
	OK         bool   `json:"ok"`
	ProviderID string `json:"providerId"`
	Model      string `json:"model,omitempty"`
	LatencyMS  int64  `json:"latencyMs"`
	Code       string `json:"code"`
	Category   string `json:"category"`
}

// ProviderModelsResponse is the key-free result of a saved-provider model list
// fetch. Models are normalized, deduplicated and kept in upstream order.
type ProviderModelsResponse struct {
	ProviderID string   `json:"providerId"`
	Models     []string `json:"models"`
	Count      int      `json:"count"`
	LatencyMS  int64    `json:"latencyMs"`
}

// ChainAttempt is one provider attempt inside a chain test.
type ChainAttempt struct {
	GroupID    string `json:"groupId,omitempty"`
	ProviderID string `json:"providerId,omitempty"`
	OK         bool   `json:"ok"`
	LatencyMS  int64  `json:"latencyMs"`
	Category   string `json:"category"`
	ErrorClass string `json:"errorClass,omitempty"`
}

// ChainTestResult is returned by an injected ChainTester.
type ChainTestResult struct {
	OK         bool           `json:"ok"`
	ProviderID string         `json:"providerId,omitempty"`
	GroupID    string         `json:"groupId,omitempty"`
	Output     string         `json:"output,omitempty"`
	LatencyMS  int64          `json:"latencyMs"`
	Category   string         `json:"category"`
	ErrorClass string         `json:"errorClass,omitempty"`
	Code       string         `json:"code,omitempty"`
	Attempts   []ChainAttempt `json:"attempts,omitempty"`
}

// ChainTester is implemented by the #25 fallback engine. The admin handler
// passes the current immutable snapshot and a short test text; the engine must
// not return raw provider responses or credentials in Output/Category.
type ChainTester interface {
	TestChain(ctx context.Context, snapshot *provider.Snapshot, text string) (ChainTestResult, error)
}

// ChainTesterFunc adapts a function to ChainTester.
type ChainTesterFunc func(ctx context.Context, snapshot *provider.Snapshot, text string) (ChainTestResult, error)

func (f ChainTesterFunc) TestChain(ctx context.Context, snapshot *provider.Snapshot, text string) (ChainTestResult, error) {
	return f(ctx, snapshot, text)
}
