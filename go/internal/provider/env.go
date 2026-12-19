package provider

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	legacyProviderID   = "legacy-translate"
	legacyGroupID      = "legacy"
	legacyDefaultBase  = "https://index-translate.bilibili.com/v1"
	legacyDefaultKey   = "sk-index"
	legacyDefaultModel = "Index-Translate-35B-A3B"
)

var legacyDefaultTimeout = 45 * time.Second

// LegacyTranslateConfig holds the existing TRANSLATE_* deployment settings.
type LegacyTranslateConfig struct {
	Base    string
	Key     string
	Model   string
	Timeout time.Duration
}

// LegacyConfigFromEnv mirrors translate.ConfigFromEnv without importing the
// translate package (which will depend on provider in #25).
func LegacyConfigFromEnv(allowPrivate bool) (Config, error) {
	return LegacyConfig(LegacyTranslateConfig{
		Base:    env("TRANSLATE_BASE", legacyDefaultBase),
		Key:     env("TRANSLATE_KEY", legacyDefaultKey),
		Model:   env("TRANSLATE_MODEL", legacyDefaultModel),
		Timeout: durationEnv("TRANSLATE_TIMEOUT", legacyDefaultTimeout),
	}, allowPrivate, time.Now())
}

// LegacyConfig wraps legacy translate settings as the default single-provider
// group. The key remains write-only outside this package.
func LegacyConfig(input LegacyTranslateConfig, allowPrivate bool, now time.Time) (Config, error) {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if input.Timeout <= 0 {
		input.Timeout = legacyDefaultTimeout
	}
	timeoutMS := int(input.Timeout / time.Millisecond)
	p := Provider{
		ID:          legacyProviderID,
		Name:        "Legacy Translate",
		Enabled:     true,
		BaseURL:     strings.TrimSpace(input.Base),
		Model:       strings.TrimSpace(input.Model),
		APIKey:      strings.TrimSpace(input.Key),
		TimeoutMS:   timeoutMS,
		MaxAttempts: DefaultMaxAttempts,
		Temperature: DefaultTemperature,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	cfg := Config{
		SchemaVersion: SchemaVersion,
		Providers:     []Provider{p},
		Groups: []Group{{
			ID:          legacyGroupID,
			Name:        "Default",
			Enabled:     true,
			ProviderIDs: []string{p.ID},
		}},
	}
	NormalizeConfig(&cfg, now)
	if err := ValidateConfig(cfg, ValidateOptions{AllowPrivateBase: allowPrivate}); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// OpenFromEnv builds the production store from PROVIDER_STORE_PATH,
// PROVIDER_CONFIG_KEY and ALLOW_PRIVATE_AI_BASE. When the store file does not
// exist, existing TRANSLATE_* env settings bootstrap a default provider/group;
// once a stored file exists it always wins over legacy env.
func OpenFromEnv() (*FileStore, error) {
	allowPrivate := AllowPrivateFromEnv()
	opts := StoreOptions{
		Path:             env("PROVIDER_STORE_PATH", DefaultStorePath),
		Key:              strings.TrimSpace(os.Getenv("PROVIDER_CONFIG_KEY")),
		AllowPrivateBase: allowPrivate,
		Now:              time.Now,
	}
	_, err := os.Stat(opts.Path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		legacy, legacyErr := LegacyConfigFromEnv(allowPrivate)
		if legacyErr != nil {
			return nil, legacyErr
		}
		opts.Legacy = &legacy
	case err != nil:
		return nil, fmt.Errorf("stat provider store: %w", err)
	}
	return NewFileStore(opts)
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if ms, err := strconv.Atoi(raw); err == nil {
		if ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
		return fallback
	}
	if value, err := time.ParseDuration(raw); err == nil && value > 0 {
		return value
	}
	return fallback
}
