package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"xpost/internal/logging"
)

func testNow() time.Time {
	return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
}

func testEncodedKey() string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return base64.StdEncoding.EncodeToString(key)
}

func otherEncodedKey() string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 101)
	}
	return base64.StdEncoding.EncodeToString(key)
}

func baseProvider() Provider {
	now := testNow()
	return Provider{
		ID:          "p1",
		Name:        "Provider One",
		Enabled:     true,
		BaseURL:     "https://api.example.com/v1",
		Model:       "model-1",
		APIKey:      "sk-base-SECRET-123456",
		TimeoutMS:   15_000,
		MaxAttempts: 2,
		Temperature: 0.4,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

func baseGroup() Group {
	return Group{ID: "g1", Name: "Default", Enabled: true, ProviderIDs: []string{"p1"}}
}

func baseConfig() Config {
	return Config{
		SchemaVersion: SchemaVersion,
		Providers:     []Provider{baseProvider()},
		Groups:        []Group{baseGroup()},
	}
}

func baseInput(secret string) ConfigInput {
	p := baseProvider()
	input := ProviderInput{
		ID: p.ID, Name: p.Name, Enabled: p.Enabled,
		BaseURL: p.BaseURL, Model: p.Model,
		TimeoutMS: p.TimeoutMS, MaxAttempts: p.MaxAttempts, Temperature: p.Temperature,
	}
	if secret != "" {
		input.APIKey = &secret
	}
	return ConfigInput{
		Providers: []ProviderInput{input},
		Groups:    []Group{baseGroup()},
	}
}

func TestNewIDRandomAndValid(t *testing.T) {
	seen := make(map[string]bool)
	for range 64 {
		id, err := NewID()
		if err != nil {
			t.Fatalf("NewID: %v", err)
		}
		if !validID(id) || len(id) < 20 {
			t.Fatalf("NewID returned invalid id %q", id)
		}
		if seen[id] {
			t.Fatalf("NewID duplicated %q", id)
		}
		seen[id] = true
	}
}

func TestNormalizeConfigDefaultsAndSlices(t *testing.T) {
	empty := Config{}
	NormalizeConfig(&empty, testNow())
	if empty.SchemaVersion != SchemaVersion || empty.Providers == nil || empty.Groups == nil {
		t.Fatalf("empty config not normalized: %+v", empty)
	}

	cfg := Config{
		Providers: []Provider{{
			ID: " p1 ", Name: " One ", BaseURL: " https://api.example.com/v1 ",
			Model: " model ", APIKey: " sk-trim ", Temperature: 0.2,
		}},
		Groups: []Group{{ID: " g1 ", Name: " Group ", ProviderIDs: []string{" p1 "}}},
	}
	now := testNow()
	NormalizeConfig(&cfg, now)
	p := cfg.Providers[0]
	if cfg.SchemaVersion != SchemaVersion || p.ID != "p1" || p.Name != "One" ||
		p.BaseURL != "https://api.example.com/v1" || p.Model != "model" || p.APIKey != "sk-trim" ||
		p.TimeoutMS != DefaultTimeoutMS || p.MaxAttempts != DefaultMaxAttempts {
		t.Fatalf("provider not normalized: %+v", p)
	}
	if !p.CreatedAt.Equal(now) || !p.UpdatedAt.Equal(now) {
		t.Fatalf("timestamps not filled: %+v", p)
	}
	if p.Temperature != 0.2 {
		t.Fatalf("explicit temperature changed: %v", p.Temperature)
	}
	g := cfg.Groups[0]
	if g.ID != "g1" || g.Name != "Group" || len(g.ProviderIDs) != 1 || g.ProviderIDs[0] != "p1" {
		t.Fatalf("group not normalized: %+v", g)
	}
}

func TestValidateConfigValidAndRules(t *testing.T) {
	cfg := baseConfig()
	NormalizeConfig(&cfg, testNow())
	if err := ValidateConfig(cfg, ValidateOptions{}); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"schema version", func(c *Config) { c.SchemaVersion = 2 }, "schemaVersion"},
		{"too many providers", func(c *Config) {
			for i := range MaxProviders {
				p := baseProvider()
				p.ID = fmt.Sprintf("extra-%d", i)
				p.Name = fmt.Sprintf("Extra %d", i)
				c.Providers = append(c.Providers, p)
			}
		}, "at most 20"},
		{"too many groups", func(c *Config) {
			for i := range MaxGroups {
				g := baseGroup()
				g.ID = fmt.Sprintf("extra-g-%d", i)
				g.Name = fmt.Sprintf("Extra Group %d", i)
				c.Groups = append(c.Groups, g)
			}
		}, "at most 10"},
		{"duplicate provider id", func(c *Config) {
			p := baseProvider()
			p.Name = "Provider Two"
			c.Providers = append(c.Providers, p)
		}, "duplicates another provider id"},
		{"duplicate provider name case insensitive", func(c *Config) {
			p := baseProvider()
			p.ID = "p2"
			p.Name = "provider one"
			c.Providers = append(c.Providers, p)
		}, "duplicates another provider name"},
		{"invalid provider id", func(c *Config) { c.Providers[0].ID = "bad id" }, ".id"},
		{"empty provider name", func(c *Config) { c.Providers[0].Name = " " }, ".name"},
		{"empty model", func(c *Config) { c.Providers[0].Model = "" }, ".model"},
		{"model control character", func(c *Config) { c.Providers[0].Model = "bad\nmodel" }, ".model"},
		{"timeout too small", func(c *Config) { c.Providers[0].TimeoutMS = MinTimeoutMS - 1 }, "timeout_ms"},
		{"timeout too large", func(c *Config) { c.Providers[0].TimeoutMS = MaxTimeoutMS + 1 }, "timeout_ms"},
		{"attempts zero", func(c *Config) { c.Providers[0].MaxAttempts = 0 }, "max_attempts"},
		{"attempts too large", func(c *Config) { c.Providers[0].MaxAttempts = MaxAttempts + 1 }, "max_attempts"},
		{"temperature negative", func(c *Config) { c.Providers[0].Temperature = -0.1 }, "temperature"},
		{"temperature too large", func(c *Config) { c.Providers[0].Temperature = 2.1 }, "temperature"},
		{"temperature NaN", func(c *Config) { c.Providers[0].Temperature = math.NaN() }, "temperature"},
		{"updated before created", func(c *Config) {
			c.Providers[0].UpdatedAt = c.Providers[0].CreatedAt.Add(-time.Second)
		}, "updated_at"},
		{"duplicate group id", func(c *Config) {
			g := baseGroup()
			g.Name = "Other"
			c.Groups = append(c.Groups, g)
		}, "duplicates another group id"},
		{"duplicate group name", func(c *Config) {
			g := baseGroup()
			g.ID = "g2"
			g.Name = "default"
			c.Groups = append(c.Groups, g)
		}, "duplicates another group name"},
		{"unknown group provider", func(c *Config) {
			c.Groups[0].ProviderIDs = []string{"missing"}
		}, "unknown provider"},
		{"duplicate provider in group", func(c *Config) {
			c.Groups[0].ProviderIDs = []string{"p1", "p1"}
		}, "duplicates a provider in this group"},
		{"base url private", func(c *Config) {
			c.Providers[0].BaseURL = "https://127.0.0.1/v1"
		}, "base_url"},
		{"base url credentials", func(c *Config) {
			c.Providers[0].BaseURL = "https://user:topsecret@example.com/v1"
		}, "base_url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := baseConfig()
			NormalizeConfig(&c, testNow())
			tc.mutate(&c)
			err := ValidateConfig(c, ValidateOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateConfig error = %v, want substring %q", err, tc.want)
			}
			var validationErr *ValidationError
			if !errors.As(err, &validationErr) || len(validationErr.Problems) == 0 {
				t.Fatalf("expected *ValidationError with problems, got %T", err)
			}
			if strings.Contains(err.Error(), "topsecret") {
				t.Fatalf("error leaked URL credentials: %v", err)
			}
		})
	}
}

func TestValidateConfigKeyAndSizeErrorsRedactSecrets(t *testing.T) {
	secret := "sk-invalid\nSUPER_SECRET_KEY_VALUE"
	cfg := baseConfig()
	NormalizeConfig(&cfg, testNow())
	cfg.Providers[0].APIKey = secret
	err := ValidateConfig(cfg, ValidateOptions{})
	if err == nil || !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("control char key error = %v", err)
	}
	if strings.Contains(err.Error(), "SUPER_SECRET_KEY_VALUE") || strings.Contains(err.Error(), "sk-invalid") {
		t.Fatalf("error leaked API key: %v", err)
	}

	longSecret := "sk-too-long-" + strings.Repeat("x", MaxAPIKeyBytes)
	cfg.Providers[0].APIKey = longSecret
	err = ValidateConfig(cfg, ValidateOptions{})
	if err == nil || !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("too long key error = %v", err)
	}
	if strings.Contains(err.Error(), longSecret) || strings.Contains(err.Error(), "sk-too-long-") {
		t.Fatalf("error leaked long API key: %v", err)
	}

	// 20 providers * 4096-byte keys exceed the 64 KiB document cap while all
	// individual fields remain valid.
	big := Config{SchemaVersion: SchemaVersion, Providers: []Provider{}, Groups: []Group{}}
	for i := range MaxProviders {
		p := baseProvider()
		p.ID = fmt.Sprintf("big-%02d", i)
		p.Name = fmt.Sprintf("Big %02d", i)
		p.APIKey = fmt.Sprintf("%02d", i) + strings.Repeat("k", MaxAPIKeyBytes-2)
		big.Providers = append(big.Providers, p)
	}
	NormalizeConfig(&big, testNow())
	err = ValidateConfig(big, ValidateOptions{})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceeds %d bytes", MaxDocumentBytes)) {
		t.Fatalf("oversized document error = %v", err)
	}
	if strings.Contains(err.Error(), "kkkkkkkkkkkkkkkk") {
		t.Fatalf("size error leaked key material: %v", err)
	}
}

func TestValidateBaseURL(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		allowPrivate bool
		valid        bool
	}{
		{"public https", "https://api.openai.com/v1", false, true},
		{"public https port", "https://api.openai.com:8443/v1", false, true},
		{"public ipv6", "https://[2001:db8::1]/v1", false, true},
		{"http public rejected", "http://api.openai.com/v1", false, false},
		{"http public rejected even with private flag", "http://api.openai.com/v1", true, false},
		{"loopback https rejected", "https://127.0.0.1/v1", false, false},
		{"loopback http rejected", "http://127.0.0.1:11434/v1", false, false},
		{"localhost rejected", "http://localhost:11434/v1", false, false},
		{"localhost name rejected", "https://localhost/v1", false, false},
		{"private 10 rejected", "https://10.0.0.1/v1", false, false},
		{"private 172 rejected", "https://172.16.0.1/v1", false, false},
		{"private 192 rejected", "https://192.168.1.2/v1", false, false},
		{"ipv6 loopback rejected", "https://[::1]/v1", false, false},
		{"ipv6 ula rejected", "https://[fc00::1]/v1", false, false},
		{"cgnat rejected", "https://100.64.0.1/v1", false, false},
		{"loopback allowed when flag on", "http://127.0.0.1:11434/v1", true, true},
		{"localhost allowed when flag on", "http://localhost:11434/v1", true, true},
		{"private http allowed when flag on", "http://192.168.1.2/v1", true, true},
		{"ipv6 loopback allowed when flag on", "http://[::1]:11434/v1", true, true},
		{"link local metadata always rejected", "https://169.254.169.254/latest/meta-data", false, false},
		{"link local metadata rejected with flag", "https://169.254.169.254/latest/meta-data", true, false},
		{"ipv6 link local rejected with flag", "https://[fe80::1]/v1", true, false},
		{"unspecified rejected", "https://0.0.0.0/v1", true, false},
		{"multicast rejected", "https://224.0.0.1/v1", true, false},
		{"credentials rejected", "https://user:topsecret@example.com/v1", true, false},
		{"query rejected", "https://example.com/v1?key=topsecret", true, false},
		{"fragment rejected", "https://example.com/v1#frag", true, false},
		{"scheme ftp rejected", "ftp://example.com/v1", true, false},
		{"relative rejected", "/v1", true, false},
		{"empty rejected", " ", false, false},
		{"control rejected", "https://example.com/\nv1", true, false},
		{"too long rejected", "https://example.com/" + strings.Repeat("a", MaxURLBytes), true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateBaseURL(tc.raw, tc.allowPrivate)
			if (err == nil) != tc.valid {
				t.Fatalf("ValidateBaseURL(%q, %v) error = %v, valid=%v", tc.raw, tc.allowPrivate, err, tc.valid)
			}
			if err != nil && (strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "key=topsecret")) {
				t.Fatalf("error leaked sensitive URL: %v", err)
			}
		})
	}
}

func mustRequestURL(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatalf("http.NewRequest(%q): %v", raw, err)
	}
	return req
}

func TestRedirectPolicy(t *testing.T) {
	origin := mustRequestURL(t, "https://api.example.com/v1/chat")
	policy := CheckRedirect(false)

	allowed := mustRequestURL(t, "https://api.example.com/v2/chat?x=1")
	if err := policy(allowed, []*http.Request{origin}); err != nil {
		t.Fatalf("same-host redirect rejected: %v", err)
	}
	if err := policy(mustRequestURL(t, "https://evil.example.com/v2"), []*http.Request{origin}); err == nil ||
		!strings.Contains(err.Error(), "host") {
		t.Fatalf("cross-host redirect not rejected: %v", err)
	}
	if err := policy(mustRequestURL(t, "https://api.example.com:8443/v2"), []*http.Request{origin}); err == nil {
		t.Fatal("cross-port redirect not rejected")
	}
	if err := policy(mustRequestURL(t, "http://api.example.com/v2"), []*http.Request{origin}); err == nil {
		t.Fatal("HTTPS downgrade redirect not rejected")
	}
	if err := policy(mustRequestURL(t, "https://user:pass@api.example.com/v2"), []*http.Request{origin}); err == nil {
		t.Fatal("credential-bearing redirect not rejected")
	}
	tooMany := make([]*http.Request, MaxRedirects+1)
	for i := range tooMany {
		tooMany[i] = origin
	}
	if err := policy(allowed, tooMany); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("redirect limit not enforced: %v", err)
	}
	privateTarget := mustRequestURL(t, "https://127.0.0.1:11434/v2")
	if err := CheckRedirect(false)(privateTarget, []*http.Request{mustRequestURL(t, "https://127.0.0.1:11434/v1")}); err == nil {
		t.Fatal("private redirect target allowed when private bases are disabled")
	}
	justEnough := make([]*http.Request, MaxRedirects)
	for i := range justEnough {
		justEnough[i] = origin
	}
	if err := policy(allowed, justEnough); err != nil {
		t.Fatalf("redirect at limit rejected: %v", err)
	}

	privateOrigin := mustRequestURL(t, "http://127.0.0.1:11434/v1")
	privatePolicy := CheckRedirect(true)
	if err := privatePolicy(mustRequestURL(t, "http://127.0.0.1:11434/v2?x=1"), []*http.Request{privateOrigin}); err != nil {
		t.Fatalf("same-host local http redirect rejected: %v", err)
	}
	if err := privatePolicy(mustRequestURL(t, "http://127.0.0.1:11435/v2"), []*http.Request{privateOrigin}); err == nil {
		t.Fatal("local port change redirect not rejected")
	}
	if err := privatePolicy(mustRequestURL(t, "http://localhost:11434/v2"), []*http.Request{privateOrigin}); err == nil {
		t.Fatal("hostname-change redirect not rejected")
	}
}

func TestModelsURL(t *testing.T) {
	for _, tc := range []struct {
		base string
		want string
	}{
		{"https://api.example.com/v1", "https://api.example.com/v1/models"},
		{"https://api.example.com/v1/", "https://api.example.com/v1/models"},
		{" https://api.example.com/v1/// ", "https://api.example.com/v1/models"},
		{"https://api.example.com", "https://api.example.com/models"},
	} {
		if got := ModelsURL(tc.base); got != tc.want {
			t.Fatalf("ModelsURL(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
}

func TestNewHTTPClient(t *testing.T) {
	client := NewHTTPClient(true, 0)
	if client == nil || client.Timeout <= 0 || client.CheckRedirect == nil {
		t.Fatalf("unexpected client: %+v", client)
	}
	client = NewHTTPClient(false, 3*time.Second)
	if client.Timeout != 3*time.Second || client.CheckRedirect == nil {
		t.Fatalf("explicit timeout not used: %+v", client)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.MaxIdleConns != 16 || transport.MaxIdleConnsPerHost != 3 || transport.IdleConnTimeout != 30*time.Second {
		t.Fatalf("idle transport bounds = %#v", transport)
	}
	origin, _ := url.Parse("https://api.example.com/v1")
	target, _ := url.Parse("https://other.example.com/v1")
	if err := client.CheckRedirect(&http.Request{URL: target}, []*http.Request{{URL: origin}}); err == nil {
		t.Fatal("client redirect policy did not reject cross-host")
	}
}

func TestSnapshotViewMarshalCopiesAndSanitize(t *testing.T) {
	secret := "sk-snapshot-SECRET-987654321"
	cfg := baseConfig()
	cfg.Providers[0].APIKey = secret
	snap := newSnapshot(7, SourceFile, cfg, true)

	if snap.Revision() != 7 || snap.Source() != SourceFile || !snap.AllowPrivateBase() {
		t.Fatalf("snapshot metadata wrong")
	}
	view := snap.View()
	if view.SchemaVersion != SchemaVersion || view.Revision != 7 || view.Source != SourceFile ||
		len(view.Providers) != 1 || !view.Providers[0].HasAPIKey || view.Providers[0].UpdatedAt.IsZero() {
		t.Fatalf("view wrong: %+v", view)
	}
	for name, value := range map[string]any{"view": view, "snapshot": snap, "config": cfg} {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("Marshal(%s): %v", name, err)
		}
		if strings.Contains(string(raw), secret) || strings.Contains(string(raw), `"api_key"`) {
			t.Fatalf("%s JSON leaked API key: %s", name, raw)
		}
	}
	rawSnap, _ := json.Marshal(snap)
	if !strings.Contains(string(rawSnap), `"hasApiKey":true`) || !strings.Contains(string(rawSnap), `"revision":7`) ||
		!strings.Contains(string(rawSnap), `"updated_at"`) || strings.Contains(string(rawSnap), `"updatedAt"`) {
		t.Fatalf("snapshot JSON missing/mismatched public fields: %s", rawSnap)
	}

	// Accessors must return deep copies.
	providers := snap.Providers()
	providers[0].APIKey = "mutated"
	providers[0].Name = "Mutated"
	groups := snap.Groups()
	groups[0].ProviderIDs[0] = "mutated"
	full := snap.Config()
	full.Providers[0].APIKey = "mutated-config"
	view.Groups[0].ProviderIDs[0] = "mutated-view"
	p, ok := snap.Provider("p1")
	if !ok || p.APIKey != secret || p.Name != "Provider One" {
		t.Fatalf("snapshot provider mutated through copy: %+v ok=%v", p, ok)
	}
	if got := snap.Groups()[0].ProviderIDs[0]; got != "p1" {
		t.Fatalf("snapshot group mutated: %q", got)
	}
	if got := snap.Providers()[0].APIKey; got != secret {
		t.Fatalf("snapshot config mutated: %q", got)
	}
	if _, ok := snap.Provider("missing"); ok {
		t.Fatal("missing provider returned ok")
	}
	if p.Timeout() != time.Duration(p.TimeoutMS)*time.Millisecond {
		t.Fatalf("Timeout() wrong: %v", p.Timeout())
	}

	cfg2 := baseConfig()
	cfg2.Providers = append(cfg2.Providers, Provider{
		ID: "p2", Name: "Provider Two", BaseURL: "https://api.example.com/v1",
		Model: "m2", APIKey: "abcdef", TimeoutMS: 15_000, MaxAttempts: 2,
		CreatedAt: testNow(), UpdatedAt: testNow(),
	})
	cfg2.Providers[0].APIKey = "abcdefghij"
	snap2 := newSnapshot(1, SourceEmpty, cfg2, false)
	sanitized := snap2.Sanitize("first abcdefghij second abcdef")
	want := "first [REDACTED] second [REDACTED]"
	if sanitized != want {
		t.Fatalf("Sanitize = %q, want %q", sanitized, want)
	}
	if snap2.Sanitize("") != "" || (*Snapshot)(nil).Sanitize("abc") != "abc" {
		t.Fatal("empty/nil Sanitize altered input")
	}

	var logged bytes.Buffer
	previous := logging.Default()
	logging.SetDefault(logging.New(&logged))
	defer logging.SetDefault(previous)
	registerSecrets(snap.Config())
	logging.Error(context.Background(), "upstream failed", "err", errors.New("rejected "+secret))
	if strings.Contains(logged.String(), secret) {
		t.Fatalf("logging.AddSecret did not scrub provider key: %s", logged.String())
	}
}

func TestSafeNameHint(t *testing.T) {
	cases := map[string]string{
		"":                      "",
		"   ":                   "",
		"Private":               "Private",
		"Bad\nName\t\x00Ok":     "BadNameOk",
		strings.Repeat("长", 50): strings.Repeat("长", 40),
	}
	for input, want := range cases {
		if got := SafeNameHint(input); got != want {
			t.Fatalf("SafeNameHint(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestValidateConfigProblemsIncludeSafeNameHints(t *testing.T) {
	cfg := baseConfig()
	NormalizeConfig(&cfg, testNow())
	cfg.Providers[0].Model = ""
	cfg.Providers[0].Name = "Bad\nProvider"
	err := ValidateConfig(cfg, ValidateOptions{})
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("expected *ValidationError, got %v", err)
	}
	joined := strings.Join(validationErr.Problems, "\n")
	if !strings.Contains(joined, "providers[0] (BadProvider).model is required") {
		t.Fatalf("name hint missing: %s", joined)
	}
	if strings.Contains(joined, "Bad\nProvider") {
		t.Fatalf("control characters leaked into problems: %q", joined)
	}
}
