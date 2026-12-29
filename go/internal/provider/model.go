// Package provider stores the AI provider configuration used by Xpost's
// translation fallback chain. The full configuration (including API keys) is
// only kept inside this package and encrypted at rest; Snapshot.View and JSON
// marshaling of Snapshot/Provider never expose API keys.
package provider

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"xpost/internal/logging"
)

const (
	SchemaVersion      = 1
	MaxProviders       = 20
	MaxGroups          = 10
	MaxDocumentBytes   = 64 << 10
	DefaultTimeoutMS   = 15_000
	DefaultMaxAttempts = 2
	DefaultTemperature = 0.4
)

// Source records where the current snapshot came from.
type Source string

const (
	SourceFile      Source = "file"
	SourceLegacyEnv Source = "legacy_env"
	SourceEmpty     Source = "empty"
)

// Config is the full persisted provider document. Provider.APIKey is tagged
// json:"-" so accidentally marshaling this type cannot leak keys; persistence
// uses the internal wire format in store.go.
type Config struct {
	SchemaVersion int        `json:"schemaVersion"`
	Providers     []Provider `json:"providers"`
	Groups        []Group    `json:"groups"`
}

// Provider describes one OpenAI-compatible /chat/completions endpoint.
type Provider struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Enabled     bool      `json:"enabled"`
	BaseURL     string    `json:"base_url"`
	Model       string    `json:"model"`
	APIKey      string    `json:"-"`
	TimeoutMS   int       `json:"timeout_ms"`
	MaxAttempts int       `json:"max_attempts"`
	Temperature float64   `json:"temperature"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Timeout returns the configured per-attempt timeout as a duration.
func (p Provider) Timeout() time.Duration {
	return time.Duration(p.TimeoutMS) * time.Millisecond
}

// Group is an ordered fallback group. Groups themselves are ordered by their
// position in Config.Groups.
type Group struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Enabled     bool     `json:"enabled"`
	ProviderIDs []string `json:"provider_ids"`
}

// ProviderView is the write-only-key-safe API view of a provider.
type ProviderView struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Enabled     bool      `json:"enabled"`
	BaseURL     string    `json:"base_url"`
	Model       string    `json:"model"`
	HasAPIKey   bool      `json:"hasApiKey"`
	TimeoutMS   int       `json:"timeout_ms"`
	MaxAttempts int       `json:"max_attempts"`
	Temperature float64   `json:"temperature"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// View is the public, serializable form of a snapshot. It never contains keys.
type View struct {
	SchemaVersion int            `json:"schemaVersion"`
	Revision      uint64         `json:"revision"`
	Source        Source         `json:"source"`
	Providers     []ProviderView `json:"providers"`
	Groups        []Group        `json:"groups"`
}

// ProviderInput is the write DTO for saving a provider. APIKey is a pointer so
// callers can distinguish three write-only-key operations:
//   - nil: keep the existing key (or no key for a new provider)
//   - pointer to "": clear the key
//   - pointer to non-empty text: replace the key
type ProviderInput struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Enabled     bool    `json:"enabled"`
	BaseURL     string  `json:"base_url"`
	Model       string  `json:"model"`
	APIKey      *string `json:"api_key,omitempty"`
	TimeoutMS   int     `json:"timeout_ms"`
	MaxAttempts int     `json:"max_attempts"`
	Temperature float64 `json:"temperature"`
}

// ResolveAPIKey applies the write-only credential rule consistently to saves
// and draft probes. A key is scoped to scheme, host and effective port; paths
// may change without forcing re-entry. Origin changes require explicit input,
// including an explicit empty string to clear the old key.
func ResolveAPIKey(previous Provider, baseURL string, input *string) (string, error) {
	if input != nil {
		return strings.TrimSpace(*input), nil
	}
	if previous.APIKey == "" || previous.BaseURL == "" || sameProviderOrigin(previous.BaseURL, baseURL) {
		return previous.APIKey, nil
	}
	return "", errors.New("origin changed; set a new api key or explicitly clear it")
}

func sameProviderOrigin(previous, next string) bool {
	oldURL, oldErr := url.Parse(strings.TrimSpace(previous))
	newURL, newErr := url.Parse(strings.TrimSpace(next))
	if oldErr != nil || newErr != nil || oldURL == nil || newURL == nil {
		return false
	}
	if !strings.EqualFold(oldURL.Scheme, newURL.Scheme) || !strings.EqualFold(oldURL.Hostname(), newURL.Hostname()) {
		return false
	}
	port := func(value *url.URL) string {
		if explicit := value.Port(); explicit != "" {
			return explicit
		}
		if strings.EqualFold(value.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return port(oldURL) == port(newURL)
}

// ConfigInput is the write DTO accepted by Store.Save.
type ConfigInput struct {
	Providers []ProviderInput `json:"providers"`
	Groups    []Group         `json:"groups"`
}

// Snapshot is an immutable, concurrency-safe view of one committed revision.
type Snapshot struct {
	revision     uint64
	source       Source
	cfg          Config
	allowPrivate bool
}

func newSnapshot(revision uint64, source Source, cfg Config, allowPrivate bool) *Snapshot {
	return &Snapshot{
		revision:     revision,
		source:       source,
		cfg:          cloneConfig(cfg),
		allowPrivate: allowPrivate,
	}
}

func (s *Snapshot) Revision() uint64 {
	if s == nil {
		return 0
	}
	return s.revision
}

func (s *Snapshot) Source() Source {
	if s == nil {
		return SourceEmpty
	}
	return s.source
}

// AllowPrivateBase reports whether local/private provider endpoints were
// allowed when this snapshot was validated.
func (s *Snapshot) AllowPrivateBase() bool {
	return s != nil && s.allowPrivate
}

// View returns a deep copy of the public, key-free configuration.
func (s *Snapshot) View() View {
	if s == nil {
		return View{SchemaVersion: SchemaVersion, Providers: []ProviderView{}, Groups: []Group{}}
	}
	providers := make([]ProviderView, len(s.cfg.Providers))
	for i, p := range s.cfg.Providers {
		providers[i] = ProviderView{
			ID: p.ID, Name: p.Name, Enabled: p.Enabled,
			BaseURL: p.BaseURL, Model: p.Model, HasAPIKey: p.APIKey != "",
			TimeoutMS: p.TimeoutMS, MaxAttempts: p.MaxAttempts,
			Temperature: p.Temperature, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
		}
	}
	return View{
		SchemaVersion: s.cfg.SchemaVersion,
		Revision:      s.revision,
		Source:        s.source,
		Providers:     providers,
		Groups:        cloneGroups(s.cfg.Groups),
	}
}

// Config returns a deep copy of the full internal configuration, including
// provider keys. Callers must not serialize or log it.
func (s *Snapshot) Config() Config {
	if s == nil {
		return Config{SchemaVersion: SchemaVersion, Providers: []Provider{}, Groups: []Group{}}
	}
	return cloneConfig(s.cfg)
}

// Providers returns deep copies of all providers, including keys, for the
// runtime fallback engine.
func (s *Snapshot) Providers() []Provider {
	if s == nil {
		return []Provider{}
	}
	return cloneProviders(s.cfg.Providers)
}

// Groups returns deep copies of the ordered groups.
func (s *Snapshot) Groups() []Group {
	if s == nil {
		return []Group{}
	}
	return cloneGroups(s.cfg.Groups)
}

// Provider returns a deep copy of one provider by id.
func (s *Snapshot) Provider(id string) (Provider, bool) {
	if s == nil {
		return Provider{}, false
	}
	for _, p := range s.cfg.Providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// Sanitize replaces every configured provider API key in value with
// [REDACTED]. Use it on upstream errors or other text returned to users.
func (s *Snapshot) Sanitize(value string) string {
	if s == nil || value == "" {
		return value
	}
	for _, key := range secretKeys(s.cfg) {
		value = strings.ReplaceAll(value, key, "[REDACTED]")
	}
	return value
}

// MarshalJSON makes a Snapshot safe to serialize: it always emits View, never
// provider keys.
func (s *Snapshot) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	return json.Marshal(s.View())
}

// NewID returns a random, URL-safe identifier for providers and groups.
func NewID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate provider id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// NormalizeConfig trims identifiers and fills defaults for new/edited
// documents. Validation remains a separate step so callers get predictable
// errors for explicitly invalid ranges.
func NormalizeConfig(cfg *Config, now time.Time) {
	if cfg == nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if cfg.SchemaVersion == 0 {
		cfg.SchemaVersion = SchemaVersion
	}
	if cfg.Providers == nil {
		cfg.Providers = []Provider{}
	}
	if cfg.Groups == nil {
		cfg.Groups = []Group{}
	}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		p.ID = strings.TrimSpace(p.ID)
		p.Name = strings.TrimSpace(p.Name)
		p.BaseURL = strings.TrimSpace(p.BaseURL)
		p.Model = strings.TrimSpace(p.Model)
		p.APIKey = strings.TrimSpace(p.APIKey)
		if p.TimeoutMS == 0 {
			p.TimeoutMS = DefaultTimeoutMS
		}
		if p.MaxAttempts == 0 {
			p.MaxAttempts = DefaultMaxAttempts
		}
		if p.CreatedAt.IsZero() {
			p.CreatedAt = now
		} else {
			p.CreatedAt = p.CreatedAt.UTC()
		}
		if p.UpdatedAt.IsZero() {
			p.UpdatedAt = p.CreatedAt
		} else {
			p.UpdatedAt = p.UpdatedAt.UTC()
		}
	}
	for i := range cfg.Groups {
		g := &cfg.Groups[i]
		g.ID = strings.TrimSpace(g.ID)
		g.Name = strings.TrimSpace(g.Name)
		if g.ProviderIDs == nil {
			g.ProviderIDs = []string{}
		}
		for j := range g.ProviderIDs {
			g.ProviderIDs[j] = strings.TrimSpace(g.ProviderIDs[j])
		}
	}
}

func cloneProviders(items []Provider) []Provider {
	if items == nil {
		return []Provider{}
	}
	out := make([]Provider, len(items))
	copy(out, items)
	return out
}

func cloneGroups(items []Group) []Group {
	if items == nil {
		return []Group{}
	}
	out := make([]Group, len(items))
	for i, g := range items {
		out[i] = g
		if g.ProviderIDs == nil {
			out[i].ProviderIDs = []string{}
		} else {
			out[i].ProviderIDs = append([]string(nil), g.ProviderIDs...)
		}
	}
	return out
}

func cloneConfig(cfg Config) Config {
	return Config{
		SchemaVersion: cfg.SchemaVersion,
		Providers:     cloneProviders(cfg.Providers),
		Groups:        cloneGroups(cfg.Groups),
	}
}

func secretKeys(cfg Config) []string {
	seen := make(map[string]bool)
	var keys []string
	for _, p := range cfg.Providers {
		key := strings.TrimSpace(p.APIKey)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	// Replace longer keys first so a short key cannot partially rewrite a
	// longer one before it is redacted.
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	return keys
}

func registerSecrets(cfg Config) {
	for _, key := range secretKeys(cfg) {
		logging.AddSecret(key)
	}
}
