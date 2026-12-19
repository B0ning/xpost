package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAllowPrivateFromEnv(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_AI_BASE", "")
	if AllowPrivateFromEnv() {
		t.Fatal("empty ALLOW_PRIVATE_AI_BASE should be false")
	}
	for _, value := range []string{"1", "true", " TRUE "} {
		t.Setenv("ALLOW_PRIVATE_AI_BASE", value)
		if !AllowPrivateFromEnv() {
			t.Fatalf("ALLOW_PRIVATE_AI_BASE=%q should be true", value)
		}
	}
	for _, value := range []string{"0", "false", "yes"} {
		t.Setenv("ALLOW_PRIVATE_AI_BASE", value)
		if AllowPrivateFromEnv() {
			t.Fatalf("ALLOW_PRIVATE_AI_BASE=%q should be false", value)
		}
	}
}

func TestLegacyConfigFromEnv(t *testing.T) {
	secret := "{{API_KEY_legacy_123}}"
	t.Setenv("TRANSLATE_BASE", "https://legacy.example.com/v1")
	t.Setenv("TRANSLATE_KEY", secret)
	t.Setenv("TRANSLATE_MODEL", "legacy-model")
	t.Setenv("TRANSLATE_TIMEOUT", "12000")

	cfg, err := LegacyConfigFromEnv(false)
	if err != nil {
		t.Fatalf("LegacyConfigFromEnv: %v", err)
	}
	if cfg.SchemaVersion != SchemaVersion || len(cfg.Providers) != 1 || len(cfg.Groups) != 1 {
		t.Fatalf("legacy config shape wrong: %+v", cfg)
	}
	p := cfg.Providers[0]
	if p.ID != legacyProviderID || p.Name != "Legacy Translate" || !p.Enabled ||
		p.BaseURL != "https://legacy.example.com/v1" || p.Model != "legacy-model" ||
		p.APIKey != secret || p.TimeoutMS != 12_000 || p.MaxAttempts != DefaultMaxAttempts ||
		p.Temperature != DefaultTemperature || p.CreatedAt.IsZero() || p.UpdatedAt.IsZero() {
		t.Fatalf("legacy provider wrong: %+v", p)
	}
	g := cfg.Groups[0]
	if g.ID != legacyGroupID || !g.Enabled || len(g.ProviderIDs) != 1 || g.ProviderIDs[0] != p.ID {
		t.Fatalf("legacy group wrong: %+v", g)
	}
	view := newSnapshot(0, SourceLegacyEnv, cfg, false).View()
	if len(view.Providers) != 1 || !view.Providers[0].HasAPIKey {
		t.Fatalf("legacy view wrong: %+v", view)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("legacy view JSON leaked key: %s", raw)
	}

	t.Setenv("TRANSLATE_TIMEOUT", "1500ms")
	cfg, err = LegacyConfigFromEnv(false)
	if err != nil {
		t.Fatalf("LegacyConfigFromEnv duration: %v", err)
	}
	if cfg.Providers[0].TimeoutMS != 1_500 {
		t.Fatalf("legacy duration timeout = %d", cfg.Providers[0].TimeoutMS)
	}

	// Explicit env base_url still obeys HTTPS/private policy.
	t.Setenv("TRANSLATE_BASE", "http://legacy.example.com/v1")
	_, err = LegacyConfigFromEnv(false)
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("invalid legacy base error = %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("legacy validation error leaked key: %v", err)
	}

	t.Setenv("TRANSLATE_BASE", "http://127.0.0.1:11434/v1")
	if _, err := LegacyConfigFromEnv(false); err == nil {
		t.Fatal("private legacy base accepted without ALLOW_PRIVATE_AI_BASE")
	}
	if _, err := LegacyConfigFromEnv(true); err != nil {
		t.Fatalf("private legacy base rejected with ALLOW_PRIVATE_AI_BASE: %v", err)
	}

	// Zero timeout falls back to the legacy 45s default.
	cfg, err = LegacyConfig(LegacyTranslateConfig{
		Base: "https://example.com/v1", Key: secret, Model: "m",
	}, false, testNow())
	if err != nil {
		t.Fatalf("LegacyConfig zero timeout: %v", err)
	}
	if cfg.Providers[0].TimeoutMS != int(legacyDefaultTimeout/time.Millisecond) {
		t.Fatalf("zero timeout default = %d", cfg.Providers[0].TimeoutMS)
	}
}

func TestOpenFromEnvLegacyBootstrapAndStoredPriority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.json")
	key := testEncodedKey()
	legacySecret := "{{API_KEY_legacy_boot}}"
	t.Setenv("PROVIDER_STORE_PATH", path)
	t.Setenv("PROVIDER_CONFIG_KEY", key)
	t.Setenv("ALLOW_PRIVATE_AI_BASE", "")
	t.Setenv("TRANSLATE_BASE", "https://legacy.example.com/v1")
	t.Setenv("TRANSLATE_KEY", legacySecret)
	t.Setenv("TRANSLATE_MODEL", "legacy-boot-model")
	t.Setenv("TRANSLATE_TIMEOUT", "30000")

	store, err := OpenFromEnv()
	if err != nil {
		t.Fatalf("OpenFromEnv bootstrap: %v", err)
	}
	snap := store.Snapshot()
	if snap.Revision() != 0 || snap.Source() != SourceLegacyEnv {
		t.Fatalf("legacy bootstrap metadata wrong: rev=%d source=%s", snap.Revision(), snap.Source())
	}
	p, ok := snap.Provider(legacyProviderID)
	if !ok || p.APIKey != legacySecret || p.BaseURL != "https://legacy.example.com/v1" ||
		p.Model != "legacy-boot-model" || p.TimeoutMS != 30_000 {
		t.Fatalf("legacy bootstrap provider wrong: %+v ok=%v", p, ok)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bootstrap must not write a file before Save: %v", err)
	}
	raw, _ := json.Marshal(snap)
	if strings.Contains(string(raw), legacySecret) {
		t.Fatalf("legacy bootstrap JSON leaked key: %s", raw)
	}

	storedSecret := "{{API_KEY_stored_one}}"
	storedInput := baseInput(storedSecret)
	saved, err := store.Save(context.Background(), storedInput, 0)
	if err != nil {
		t.Fatalf("Save stored config: %v", err)
	}
	if saved.Revision() != 1 || saved.Source() != SourceFile {
		t.Fatalf("saved metadata wrong: rev=%d source=%s", saved.Revision(), saved.Source())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("Save did not create file: %v", err)
	}

	// Legacy env changes must not override an existing stored file.
	t.Setenv("TRANSLATE_BASE", "https://changed.example.com/v1")
	t.Setenv("TRANSLATE_KEY", "{{API_KEY_legacy_changed}}")
	t.Setenv("TRANSLATE_MODEL", "legacy-changed-model")
	reopened, err := OpenFromEnv()
	if err != nil {
		t.Fatalf("OpenFromEnv stored: %v", err)
	}
	reopenedSnap := reopened.Snapshot()
	if reopenedSnap.Source() != SourceFile || reopenedSnap.Revision() != 1 {
		t.Fatalf("reopened metadata wrong: rev=%d source=%s", reopenedSnap.Revision(), reopenedSnap.Source())
	}
	p, ok = reopenedSnap.Provider("p1")
	if !ok || p.APIKey != storedSecret || p.Model != "model-1" || p.BaseURL != "https://api.example.com/v1" {
		t.Fatalf("stored config did not win over legacy env: %+v ok=%v", p, ok)
	}
	if _, ok := reopenedSnap.Provider(legacyProviderID); ok {
		t.Fatal("legacy provider leaked into stored config")
	}

	// Passing Legacy directly must also be ignored when the file exists.
	legacyCfg, err := LegacyConfigFromEnv(false)
	if err != nil {
		t.Fatal(err)
	}
	direct, err := NewFileStore(StoreOptions{
		Path: path, Key: key, Legacy: &legacyCfg, Now: func() time.Time { return testNow() },
	})
	if err != nil {
		t.Fatalf("NewFileStore with ignored legacy: %v", err)
	}
	if direct.Snapshot().Source() != SourceFile || direct.Snapshot().Revision() != 1 {
		t.Fatalf("direct NewFileStore ignored stored file: rev=%d source=%s",
			direct.Snapshot().Revision(), direct.Snapshot().Source())
	}
	if _, ok := direct.Snapshot().Provider("p1"); !ok {
		t.Fatal("direct NewFileStore did not load stored provider")
	}

	// A stored empty config is still a stored config and wins over legacy env.
	empty, err := reopened.Save(context.Background(), ConfigInput{Providers: []ProviderInput{}, Groups: []Group{}}, 1)
	if err != nil {
		t.Fatalf("Save empty stored config: %v", err)
	}
	if empty.Revision() != 2 || len(empty.Providers()) != 0 || len(empty.Groups()) != 0 {
		t.Fatalf("empty stored snapshot wrong: rev=%d providers=%d groups=%d",
			empty.Revision(), len(empty.Providers()), len(empty.Groups()))
	}
	reopenedEmpty, err := OpenFromEnv()
	if err != nil {
		t.Fatalf("OpenFromEnv empty stored: %v", err)
	}
	if reopenedEmpty.Snapshot().Source() != SourceFile || reopenedEmpty.Snapshot().Revision() != 2 ||
		len(reopenedEmpty.Snapshot().Providers()) != 0 {
		t.Fatalf("stored empty config did not win: %+v", reopenedEmpty.Snapshot().View())
	}
}

func TestOpenFromEnvMissingKeyFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.json")
	t.Setenv("PROVIDER_STORE_PATH", path)
	t.Setenv("PROVIDER_CONFIG_KEY", "")
	if _, err := OpenFromEnv(); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("missing key error = %v, want ErrKeyMissing", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed OpenFromEnv must not create a file: %v", err)
	}

	// Existing encrypted file + missing key must also fail closed.
	store := openTempStore(t, StoreOptions{Path: path})
	if _, err := store.Save(context.Background(), baseInput("{{API_KEY_env_123456}}"), 0); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := OpenFromEnv(); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("existing file missing key error = %v, want ErrKeyMissing", err)
	}
}
