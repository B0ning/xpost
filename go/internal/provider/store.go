package provider

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultStorePath is the production persistent-volume path.
	DefaultStorePath = "/data/providers.json"

	storeFormat           = "xpost-provider-store"
	storeEnvelopeVersion  = 1
	maxStoreFileBytes     = (MaxDocumentBytes * 2) + (64 << 10)
	providerStoreTempGlob = ".providers-*.tmp"
)

var (
	// ErrKeyMissing means PROVIDER_CONFIG_KEY is absent, not base64, or not 32 bytes.
	ErrKeyMissing = errors.New("provider config key must be 32 bytes, base64-encoded")
	// ErrCorrupt covers wrong keys, tampered ciphertext and malformed envelopes.
	// It deliberately reveals no key/nonce details.
	ErrCorrupt          = errors.New("provider store is corrupt or encrypted with a different key")
	ErrRevisionConflict = errors.New("provider config revision conflict")
	ErrProviderNotFound = errors.New("provider not found")
	storeAAD            = []byte("xpost-provider-store\x00v1\x00schema=1")
)

// ProviderStore is the hot-reload-friendly provider configuration interface
// used by the admin API (#26), admin auth (#26) and translation fallback engine (#25).
type ProviderStore interface {
	Snapshot() *Snapshot
	Save(ctx context.Context, input ConfigInput, expectedRevision uint64) (*Snapshot, error)
	SetAPIKey(ctx context.Context, providerID, key string, expectedRevision uint64) (*Snapshot, error)
	ClearAPIKey(ctx context.Context, providerID string, expectedRevision uint64) (*Snapshot, error)
}

// StoreOptions configures the encrypted file-backed store.
type StoreOptions struct {
	// Path is the encrypted store path. Empty uses DefaultStorePath.
	Path string
	// Key is the base64-encoded 32-byte AES-256-GCM key. Required.
	Key string
	// AllowPrivateBase permits local/private endpoints (ALLOW_PRIVATE_AI_BASE=1).
	AllowPrivateBase bool
	// Legacy is used only when Path does not exist yet (legacy env migration).
	Legacy *Config
	// Now is injectable for tests; defaults to time.Now.
	Now func() time.Time
}

// FileStore is an AES-256-GCM encrypted, atomically written provider store.
// The current Snapshot is immutable and can be read concurrently while saves
// are serialized. Every successful save increments the revision.
type FileStore struct {
	mu           sync.RWMutex
	path         string
	aead         cipher.AEAD
	allowPrivate bool
	now          func() time.Time
	current      *Snapshot
}

var _ ProviderStore = (*FileStore)(nil)

type storeEnvelope struct {
	Format     string `json:"format"`
	Version    int    `json:"version"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

type wireDocument struct {
	SchemaVersion int            `json:"schemaVersion"`
	Revision      uint64         `json:"revision"`
	Providers     []wireProvider `json:"providers"`
	Groups        []Group        `json:"groups"`
}

type wireProvider struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Enabled     bool      `json:"enabled"`
	BaseURL     string    `json:"base_url"`
	Model       string    `json:"model"`
	APIKey      string    `json:"api_key,omitempty"`
	TimeoutMS   int       `json:"timeout_ms"`
	MaxAttempts int       `json:"max_attempts"`
	Temperature float64   `json:"temperature"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func toWire(cfg Config, revision uint64) wireDocument {
	providers := make([]wireProvider, len(cfg.Providers))
	for i, p := range cfg.Providers {
		providers[i] = wireProvider{
			ID: p.ID, Name: p.Name, Enabled: p.Enabled,
			BaseURL: p.BaseURL, Model: p.Model, APIKey: p.APIKey,
			TimeoutMS: p.TimeoutMS, MaxAttempts: p.MaxAttempts,
			Temperature: p.Temperature, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
		}
	}
	return wireDocument{
		SchemaVersion: cfg.SchemaVersion,
		Revision:      revision,
		Providers:     providers,
		Groups:        cloneGroups(cfg.Groups),
	}
}

func (w wireDocument) config() Config {
	providers := make([]Provider, len(w.Providers))
	for i, p := range w.Providers {
		providers[i] = Provider{
			ID: p.ID, Name: p.Name, Enabled: p.Enabled,
			BaseURL: p.BaseURL, Model: p.Model, APIKey: p.APIKey,
			TimeoutMS: p.TimeoutMS, MaxAttempts: p.MaxAttempts,
			Temperature: p.Temperature, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
		}
	}
	return Config{
		SchemaVersion: w.SchemaVersion,
		Providers:     providers,
		Groups:        cloneGroups(w.Groups),
	}
}

func encodeWire(cfg Config, revision uint64) ([]byte, error) {
	return json.Marshal(toWire(cfg, revision))
}

func decodeKey(encoded string) ([]byte, error) {
	value := strings.TrimSpace(encoded)
	if value == "" {
		return nil, ErrKeyMissing
	}
	key, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(value)
	}
	if err != nil || len(key) != 32 {
		return nil, ErrKeyMissing
	}
	return key, nil
}

// NewFileStore validates the key, loads and validates the encrypted store (or
// bootstraps from opts.Legacy/empty when the file does not exist). A missing
// or invalid key, wrong key, tampered file or invalid schema fails closed.
func NewFileStore(opts StoreOptions) (*FileStore, error) {
	started := time.Now()
	key, err := decodeKey(opts.Key)
	if err != nil {
		return nil, err
	}
	if err := checkStoreWritable(pathForStore(opts.Path)); err != nil {
		clear(key)
		return nil, err
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, ErrKeyMissing
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("provider store cipher initialization failed")
	}
	path := strings.TrimSpace(opts.Path)
	if path == "" {
		path = DefaultStorePath
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	store := &FileStore{
		path:         path,
		aead:         aead,
		allowPrivate: opts.AllowPrivateBase,
		now:          now,
	}
	validateOpts := ValidateOptions{AllowPrivateBase: opts.AllowPrivateBase}

	data, err := readFileLimited(path, maxStoreFileBytes)
	if err == nil {
		cfg, revision, decodeErr := store.decode(data)
		if decodeErr != nil {
			return nil, decodeErr
		}
		if err := ValidateConfig(cfg, validateOpts); err != nil {
			return nil, err
		}
		store.current = newSnapshot(revision, SourceFile, cfg, opts.AllowPrivateBase)
		registerSecrets(cfg)
		storeEvent(context.Background(), "load", "activate", "ok", "", SourceFile, revision, started)
		return store, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		if errors.Is(err, ErrCorrupt) {
			return nil, ErrCorrupt
		}
		return nil, fmt.Errorf("read provider store: %w", err)
	}

	cfg := Config{SchemaVersion: SchemaVersion, Providers: []Provider{}, Groups: []Group{}}
	source := SourceEmpty
	if opts.Legacy != nil {
		cfg = cloneConfig(*opts.Legacy)
		source = SourceLegacyEnv
	}
	NormalizeConfig(&cfg, now().UTC())
	if err := ValidateConfig(cfg, validateOpts); err != nil {
		return nil, err
	}
	store.current = newSnapshot(0, source, cfg, opts.AllowPrivateBase)
	registerSecrets(cfg)
	storeEvent(context.Background(), "load", "bootstrap", "ok", "", source, 0, started)
	return store, nil
}

func pathForStore(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return DefaultStorePath
	}
	return path
}

// checkStoreWritable verifies at startup that the configured store directory
// exists and accepts a temporary file. In a container this turns a read-only
// named volume into an explicit ProviderStoreErr instead of a late save error.
func checkStoreWritable(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("provider store directory is not writable: %w", err)
	}
	file, err := os.CreateTemp(dir, ".xpost-write-check-*")
	if err != nil {
		return fmt.Errorf("provider store directory is not writable: %w", err)
	}
	name := file.Name()
	_ = file.Close()
	_ = os.Remove(name)
	return nil
}

func readFileLimited(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrCorrupt
	}
	return data, nil
}

func (s *FileStore) decode(data []byte) (Config, uint64, error) {
	var envelope storeEnvelope
	if err := decodeStrictJSON(data, &envelope); err != nil {
		return Config{}, 0, ErrCorrupt
	}
	if envelope.Format != storeFormat || envelope.Version != storeEnvelopeVersion {
		return Config{}, 0, ErrCorrupt
	}
	nonce, err := base64.StdEncoding.DecodeString(envelope.Nonce)
	if err != nil || len(nonce) != s.aead.NonceSize() {
		return Config{}, 0, ErrCorrupt
	}
	ciphertext, err := base64.StdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil || len(ciphertext) == 0 {
		return Config{}, 0, ErrCorrupt
	}
	plaintext, err := s.aead.Open(nil, nonce, ciphertext, storeAAD)
	if err != nil {
		return Config{}, 0, ErrCorrupt
	}
	if len(plaintext) > MaxDocumentBytes {
		clear(plaintext)
		return Config{}, 0, ErrCorrupt
	}
	var wire wireDocument
	decodeErr := decodeStrictJSON(plaintext, &wire)
	clear(plaintext)
	if decodeErr != nil {
		return Config{}, 0, ErrCorrupt
	}
	if wire.SchemaVersion != SchemaVersion || wire.Revision == 0 {
		return Config{}, 0, ErrCorrupt
	}
	return wire.config(), wire.Revision, nil
}

func decodeStrictJSON(data []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

func (s *FileStore) seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, errors.New("provider store encryption failed")
	}
	ciphertext := s.aead.Seal(nil, nonce, plaintext, storeAAD)
	envelope := storeEnvelope{
		Format:     storeFormat,
		Version:    storeEnvelopeVersion,
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	}
	data, err := json.Marshal(envelope)
	if err != nil {
		return nil, errors.New("provider store encoding failed")
	}
	return data, nil
}

// Snapshot returns the current immutable snapshot. The pointer stays valid and
// unchanged after later saves, supporting lock-free hot-reload reads.
func (s *FileStore) Snapshot() *Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

func (s *FileStore) Path() string       { return s.path }
func (s *FileStore) BackupPath() string { return s.path + ".bak" }

// Save validates and atomically writes a new revision. Existing keys are kept
// when ProviderInput.APIKey is nil; a pointer to "" clears; non-empty replaces.
// expectedRevision must equal the current snapshot revision.
func (s *FileStore) Save(ctx context.Context, input ConfigInput, expectedRevision uint64) (*Snapshot, error) {
	started := time.Now()
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	current := s.current
	if expectedRevision != current.revision {
		return nil, fmt.Errorf("%w: current revision is %d", ErrRevisionConflict, current.revision)
	}
	now := s.now().UTC()
	cfg, err := mergeInput(current.cfg, input, now)
	if err != nil {
		return nil, err
	}
	NormalizeConfig(&cfg, now)
	validateOpts := ValidateOptions{AllowPrivateBase: s.allowPrivate}
	if err := ValidateConfig(cfg, validateOpts); err != nil {
		return nil, err
	}
	nextRevision := current.revision + 1
	plaintext, err := encodeWire(cfg, nextRevision)
	if err != nil {
		return nil, errors.New("provider store encoding failed")
	}
	if len(plaintext) > MaxDocumentBytes {
		return nil, &ValidationError{Problems: []string{fmt.Sprintf("config document exceeds %d bytes", MaxDocumentBytes)}}
	}
	data, err := s.seal(plaintext)
	clear(plaintext)
	if err != nil {
		return nil, err
	}
	if err := s.writeWithBackup(data); err != nil {
		return nil, err
	}
	snapshot := newSnapshot(nextRevision, SourceFile, cfg, s.allowPrivate)
	s.current = snapshot
	registerSecrets(cfg)
	storeEvent(ctx, "save", "activate", "ok", "", SourceFile, nextRevision, started)
	return snapshot, nil
}

func mergeInput(current Config, input ConfigInput, now time.Time) (Config, error) {
	existing := make(map[string]Provider, len(current.Providers))
	for _, p := range current.Providers {
		existing[p.ID] = p
	}
	providers := make([]Provider, 0, len(input.Providers))
	var problems []string
	for index, in := range input.Providers {
		id := strings.TrimSpace(in.ID)
		p := Provider{
			ID:          id,
			Name:        strings.TrimSpace(in.Name),
			Enabled:     in.Enabled,
			BaseURL:     strings.TrimSpace(in.BaseURL),
			Model:       strings.TrimSpace(in.Model),
			TimeoutMS:   in.TimeoutMS,
			MaxAttempts: in.MaxAttempts,
			Temperature: in.Temperature,
		}
		if old, ok := existing[id]; ok {
			p.CreatedAt = old.CreatedAt
			key, err := ResolveAPIKey(old, p.BaseURL, in.APIKey)
			if err != nil {
				problems = append(problems, fmt.Sprintf("providers[%d].api_key: %s", index, err))
			} else {
				p.APIKey = key
			}
		} else {
			p.CreatedAt = now
			if in.APIKey != nil {
				p.APIKey = strings.TrimSpace(*in.APIKey)
			}
		}
		p.UpdatedAt = now
		providers = append(providers, p)
	}
	groups := make([]Group, len(input.Groups))
	for i, g := range input.Groups {
		ids := make([]string, len(g.ProviderIDs))
		copy(ids, g.ProviderIDs)
		groups[i] = Group{
			ID:          strings.TrimSpace(g.ID),
			Name:        strings.TrimSpace(g.Name),
			Enabled:     g.Enabled,
			ProviderIDs: ids,
		}
	}
	if len(problems) > 0 {
		return Config{}, &ValidationError{Problems: problems}
	}
	return Config{SchemaVersion: SchemaVersion, Providers: providers, Groups: groups}, nil
}

func configToInput(cfg Config) ConfigInput {
	providers := make([]ProviderInput, len(cfg.Providers))
	for i, p := range cfg.Providers {
		providers[i] = ProviderInput{
			ID: p.ID, Name: p.Name, Enabled: p.Enabled,
			BaseURL: p.BaseURL, Model: p.Model,
			TimeoutMS: p.TimeoutMS, MaxAttempts: p.MaxAttempts, Temperature: p.Temperature,
		}
	}
	return ConfigInput{Providers: providers, Groups: cloneGroups(cfg.Groups)}
}

// SetAPIKey updates one provider's key without exposing or rewriting the
// other providers' keys. Use ClearAPIKey for removal.
func (s *FileStore) SetAPIKey(ctx context.Context, providerID, key string, expectedRevision uint64) (*Snapshot, error) {
	if strings.TrimSpace(key) == "" {
		return nil, &ValidationError{Problems: []string{"providers.api_key must not be empty; use ClearAPIKey"}}
	}
	return s.updateKey(ctx, providerID, &key, expectedRevision)
}

// ClearAPIKey removes one provider's stored key (write-only clear operation).
func (s *FileStore) ClearAPIKey(ctx context.Context, providerID string, expectedRevision uint64) (*Snapshot, error) {
	empty := ""
	return s.updateKey(ctx, providerID, &empty, expectedRevision)
}

func (s *FileStore) updateKey(ctx context.Context, providerID string, key *string, expectedRevision uint64) (*Snapshot, error) {
	s.mu.RLock()
	currentRevision := s.current.revision
	if currentRevision != expectedRevision {
		s.mu.RUnlock()
		return nil, fmt.Errorf("%w: current revision is %d", ErrRevisionConflict, currentRevision)
	}
	input := configToInput(s.current.cfg)
	s.mu.RUnlock()

	found := false
	for i := range input.Providers {
		if input.Providers[i].ID == providerID {
			input.Providers[i].APIKey = key
			found = true
			break
		}
	}
	if !found {
		return nil, ErrProviderNotFound
	}
	return s.Save(ctx, input, expectedRevision)
}

func (s *FileStore) writeWithBackup(data []byte) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create provider store directory: %w", err)
	}
	existing, err := readFileLimited(s.path, maxStoreFileBytes)
	switch {
	case err == nil:
		if err := writeAtomic(s.BackupPath(), existing); err != nil {
			return fmt.Errorf("backup provider store: %w", err)
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		if errors.Is(err, ErrCorrupt) {
			return ErrCorrupt
		}
		return fmt.Errorf("read provider store for backup: %w", err)
	}
	if err := writeAtomic(s.path, data); err != nil {
		return fmt.Errorf("write provider store: %w", err)
	}
	return nil
}

func writeAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, providerStoreTempGlob)
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(name)
		}
	}()
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, target); err != nil {
		return err
	}
	cleanup = false
	syncDir(dir)
	return nil
}

func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}
