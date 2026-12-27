package provider

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func openTempStore(t *testing.T, opts StoreOptions) *FileStore {
	t.Helper()
	if opts.Path == "" {
		opts.Path = filepath.Join(t.TempDir(), "providers.json")
	}
	if opts.Key == "" {
		opts.Key = testEncodedKey()
	}
	if opts.Now == nil {
		now := testNow()
		opts.Now = func() time.Time { return now }
	}
	store, err := NewFileStore(opts)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	return store
}

func TestNewFileStoreRejectsInvalidKeys(t *testing.T) {
	shortKey := base64.StdEncoding.EncodeToString(make([]byte, 31))
	longKey := base64.StdEncoding.EncodeToString(make([]byte, 33))
	cases := []struct {
		name string
		key  string
	}{
		{"missing", ""},
		{"blank", "   "},
		{"not base64", "not-base64-SECRET"},
		{"too short", shortKey},
		{"too long", longKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewFileStore(StoreOptions{
				Path: filepath.Join(t.TempDir(), "providers.json"),
				Key:  tc.key,
			})
			if err == nil || !errors.Is(err, ErrKeyMissing) {
				t.Fatalf("error = %v, want ErrKeyMissing", err)
			}
			if tc.key != "" && !strings.HasPrefix(tc.key, "   ") && strings.Contains(err.Error(), tc.key) {
				t.Fatalf("error leaked key: %v", err)
			}
		})
	}
}

func TestFileStoreEncryptedRoundtripAndView(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "providers.json")
	now := testNow()
	store := openTempStore(t, StoreOptions{
		Path: path,
		Key:  testEncodedKey(),
		Now:  func() time.Time { return now },
	})
	initial := store.Snapshot()
	if initial.Revision() != 0 || initial.Source() != SourceEmpty || len(initial.View().Providers) != 0 {
		t.Fatalf("unexpected initial snapshot: %+v", initial.View())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store file should not exist before first save: %v", err)
	}

	secret := "{{API_KEY_roundtrip_123}}"
	snap, err := store.Save(context.Background(), baseInput(secret), 0)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if snap.Revision() != 1 || snap.Source() != SourceFile {
		t.Fatalf("unexpected snapshot metadata: rev=%d source=%s", snap.Revision(), snap.Source())
	}
	provider, ok := snap.Provider("p1")
	if !ok || provider.APIKey != secret {
		t.Fatalf("provider key not retained: %+v ok=%v", provider, ok)
	}
	view := snap.View()
	if len(view.Providers) != 1 || !view.Providers[0].HasAPIKey || view.Groups[0].ProviderIDs[0] != "p1" {
		t.Fatalf("unexpected view: %+v", view)
	}
	viewJSON, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	if strings.Contains(string(viewJSON), secret) || strings.Contains(string(viewJSON), "api_key") {
		t.Fatalf("view leaked key: %s", viewJSON)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store file: %v", err)
	}
	if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("model-1")) || bytes.Contains(raw, []byte(`"api_key"`)) {
		t.Fatalf("store file contains plaintext provider data: %s", raw)
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("store file is not JSON envelope: %v", err)
	}
	if envelope["format"] != storeFormat || envelope["version"] != float64(storeEnvelopeVersion) {
		t.Fatalf("unexpected envelope metadata: %s", raw)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat store file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("store file mode = %o, want 600", perm)
		}
		dirInfo, err := os.Stat(filepath.Dir(path))
		if err != nil {
			t.Fatalf("stat store dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("store dir mode = %o, want 700", perm)
		}
	}
	if _, err := os.Stat(store.BackupPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup should not exist after first save: %v", err)
	}
	assertNoTempFiles(t, filepath.Dir(path))

	reopened, err := NewFileStore(StoreOptions{
		Path: path,
		Key:  testEncodedKey(),
		Now:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reopenedSnap := reopened.Snapshot()
	if reopenedSnap.Revision() != 1 || reopenedSnap.Source() != SourceFile {
		t.Fatalf("reopened metadata wrong: rev=%d source=%s", reopenedSnap.Revision(), reopenedSnap.Source())
	}
	reopenedProvider, ok := reopenedSnap.Provider("p1")
	if !ok || reopenedProvider.APIKey != secret || reopenedProvider.Model != "model-1" ||
		reopenedProvider.CreatedAt != now || reopenedProvider.UpdatedAt != now {
		t.Fatalf("reopened provider wrong: %+v ok=%v", reopenedProvider, ok)
	}
	reopenedJSON, _ := json.Marshal(reopenedSnap)
	if strings.Contains(string(reopenedJSON), secret) {
		t.Fatalf("reopened snapshot JSON leaked key: %s", reopenedJSON)
	}
}

func TestFileStoreReopenPreservesProviderOrderAndKeyPresence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.json")
	key := testEncodedKey()
	store := openTempStore(t, StoreOptions{Path: path, Key: key})
	firstSecret := "{{API_KEY_reload_first}}"
	secondSecret := "{{API_KEY_reload_second}}"
	input := baseInput(firstSecret)
	second := input.Providers[0]
	second.ID = "p2"
	second.Name = "Second provider"
	second.APIKey = &secondSecret
	input.Providers = append(input.Providers, second)
	input.Groups[0].ProviderIDs = []string{"p1", "p2"}
	if _, err := store.Save(context.Background(), input, 0); err != nil {
		t.Fatalf("save providers: %v", err)
	}

	reopened, err := NewFileStore(StoreOptions{Path: path, Key: key})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	snapshot := reopened.Snapshot()
	view := snapshot.View()
	if snapshot.Revision() != 1 || snapshot.Source() != SourceFile || len(view.Providers) != 2 ||
		view.Providers[0].ID != "p1" || view.Providers[1].ID != "p2" ||
		!view.Providers[0].HasAPIKey || !view.Providers[1].HasAPIKey ||
		len(view.Groups) != 1 || len(view.Groups[0].ProviderIDs) != 2 ||
		view.Groups[0].ProviderIDs[0] != "p1" || view.Groups[0].ProviderIDs[1] != "p2" {
		t.Fatalf("reopened provider metadata/order mismatch: %+v", view)
	}
	first, firstOK := snapshot.Provider("p1")
	secondProvider, secondOK := snapshot.Provider("p2")
	if !firstOK || !secondOK || first.APIKey != firstSecret || secondProvider.APIKey != secondSecret {
		t.Fatal("reopened provider keys were not retained")
	}
}

func TestFileStoreWrongKeyTamperAndBadSchemaFailClosed(t *testing.T) {
	store := openTempStore(t, StoreOptions{})
	secret := "{{API_KEY_tamper_456}}"
	if _, err := store.Save(context.Background(), baseInput(secret), 0); err != nil {
		t.Fatalf("Save: %v", err)
	}
	path := store.Path()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}

	_, err = NewFileStore(StoreOptions{Path: path, Key: otherEncodedKey()})
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("wrong key error = %v, want ErrCorrupt", err)
	}
	if err.Error() != ErrCorrupt.Error() {
		t.Fatalf("wrong key error leaked detail: %v", err)
	}

	_, err = NewFileStore(StoreOptions{Path: path, Key: ""})
	if !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("missing key on existing file error = %v, want ErrKeyMissing", err)
	}

	tamper := func(t *testing.T, mutate func(*storeEnvelope)) []byte {
		t.Helper()
		var envelope storeEnvelope
		if err := json.Unmarshal(original, &envelope); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		mutate(&envelope)
		data, err := json.Marshal(envelope)
		if err != nil {
			t.Fatalf("marshal envelope: %v", err)
		}
		return data
	}

	cases := []struct {
		name string
		data []byte
	}{
		{"ciphertext", tamper(t, func(e *storeEnvelope) {
			raw, _ := base64.StdEncoding.DecodeString(e.Ciphertext)
			raw[0] ^= 0xff
			e.Ciphertext = base64.StdEncoding.EncodeToString(raw)
		})},
		{"nonce", tamper(t, func(e *storeEnvelope) {
			raw, _ := base64.StdEncoding.DecodeString(e.Nonce)
			raw[0] ^= 0xff
			e.Nonce = base64.StdEncoding.EncodeToString(raw)
		})},
		{"version", tamper(t, func(e *storeEnvelope) { e.Version = 2 })},
		{"format", tamper(t, func(e *storeEnvelope) { e.Format = "something-else" })},
		{"malformed", []byte("{not-json")},
		{"oversized", bytes.Repeat([]byte("x"), maxStoreFileBytes+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatalf("write tamper: %v", err)
			}
			_, err := NewFileStore(StoreOptions{Path: path, Key: testEncodedKey()})
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("error = %v, want ErrCorrupt", err)
			}
			if err.Error() != ErrCorrupt.Error() {
				t.Fatalf("error leaked key/nonce detail: %v", err)
			}
		})
	}

	// A correctly encrypted document whose schema version is unsupported must
	// still fail closed.
	badSchema := sealTestDocument(t, testEncodedKey(), []byte(`{"schemaVersion":2,"revision":1,"providers":[],"groups":[]}`))
	if err := os.WriteFile(path, badSchema, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(StoreOptions{Path: path, Key: testEncodedKey()}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad schema error = %v, want ErrCorrupt", err)
	}
	badRevision := sealTestDocument(t, testEncodedKey(), []byte(`{"schemaVersion":1,"revision":0,"providers":[],"groups":[]}`))
	if err := os.WriteFile(path, badRevision, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(StoreOptions{Path: path, Key: testEncodedKey()}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad revision error = %v, want ErrCorrupt", err)
	}

	// Schema-loaded configs must still pass current URL policy.
	privateConfig := Config{SchemaVersion: 1, Providers: []Provider{baseProvider()}, Groups: []Group{baseGroup()}}
	privateConfig.Providers[0].BaseURL = "http://127.0.0.1:11434/v1"
	privateConfig.Providers[0].APIKey = secret
	wireJSON, err := encodeWire(privateConfig, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, sealTestDocument(t, testEncodedKey(), wireJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = NewFileStore(StoreOptions{Path: path, Key: testEncodedKey()})
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("private URL load error = %v, want ValidationError", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("validation error leaked sensitive data: %v", err)
	}
}

func sealTestDocument(t *testing.T, encodedKey string, plaintext []byte) []byte {
	t.Helper()
	key, err := decodeKey(encodedKey)
	if err != nil {
		t.Fatalf("decodeKey: %v", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	data, err := (&FileStore{aead: aead}).seal(plaintext)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return data
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, providerStoreTempGlob))
	if err != nil {
		t.Fatalf("glob temp files: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary files left behind: %v", matches)
	}
}

func TestFileStoreAtomicBackupRevisionAndConflict(t *testing.T) {
	now := testNow()
	store := openTempStore(t, StoreOptions{Now: func() time.Time { return now }})
	ctx := context.Background()

	_, err := store.Save(ctx, baseInput("key-one"), 0)
	if err != nil {
		t.Fatalf("save rev1: %v", err)
	}
	file1, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(store.BackupPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup should not exist after first save: %v", err)
	}

	now = now.Add(time.Minute)
	input2 := baseInput("")
	input2.Providers[0].Model = "model-2"
	snap2, err := store.Save(ctx, input2, 1)
	if err != nil {
		t.Fatalf("save rev2: %v", err)
	}
	if snap2.Revision() != 2 {
		t.Fatalf("revision = %d, want 2", snap2.Revision())
	}
	file2, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(file1, file2) {
		t.Fatal("store ciphertext did not change between revisions")
	}
	if _, err := os.Stat(store.BackupPath()); err != nil {
		t.Fatalf("backup missing after second save: %v", err)
	}
	assertNoTempFiles(t, filepath.Dir(store.Path()))

	backupStore, err := NewFileStore(StoreOptions{Path: store.BackupPath(), Key: testEncodedKey()})
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	backupSnap := backupStore.Snapshot()
	if backupSnap.Revision() != 1 {
		t.Fatalf("backup revision = %d, want 1", backupSnap.Revision())
	}
	backupProvider, ok := backupSnap.Provider("p1")
	if !ok || backupProvider.Model != "model-1" || backupProvider.APIKey != "key-one" {
		t.Fatalf("backup content wrong: %+v ok=%v", backupProvider, ok)
	}

	now = now.Add(time.Minute)
	input3 := baseInput("")
	input3.Providers[0].Model = "model-3"
	snap3, err := store.Save(ctx, input3, 2)
	if err != nil {
		t.Fatalf("save rev3: %v", err)
	}
	if snap3.Revision() != 3 {
		t.Fatalf("revision = %d, want 3", snap3.Revision())
	}
	file3, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	backup2, err := NewFileStore(StoreOptions{Path: store.BackupPath(), Key: testEncodedKey()})
	if err != nil {
		t.Fatalf("open second backup: %v", err)
	}
	if backup2.Snapshot().Revision() != 2 {
		t.Fatalf("backup revision = %d, want 2", backup2.Snapshot().Revision())
	}

	// Stale revision, invalid input and canceled contexts must not change the
	// file, backup or in-memory snapshot.
	_, err = store.Save(ctx, input3, 2)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale save error = %v, want ErrRevisionConflict", err)
	}
	invalid := baseInput("")
	invalid.Providers[0].Name = ""
	_, err = store.Save(ctx, invalid, 3)
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("invalid save error = %v, want ValidationError", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Save(canceled, input3, 3); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled save error = %v, want context.Canceled", err)
	}

	after, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(file3, after) {
		t.Fatal("failed saves modified the store file")
	}
	if store.Snapshot().Revision() != 3 {
		t.Fatalf("revision changed after failed saves: %d", store.Snapshot().Revision())
	}
	assertNoTempFiles(t, filepath.Dir(store.Path()))
}

func TestFileStoreKeyWriteOnlySemantics(t *testing.T) {
	store := openTempStore(t, StoreOptions{})
	ctx := context.Background()
	key1 := "{{API_KEY_first_123456}}"
	key2 := "{{API_KEY_second_78901}}"
	key3 := "{{API_KEY_third_abcdef}}"

	if _, err := store.Save(ctx, baseInput(key1), 0); err != nil {
		t.Fatalf("save key1: %v", err)
	}
	// nil APIKey preserves the existing key.
	snap, err := store.Save(ctx, baseInput(""), 1)
	if err != nil {
		t.Fatalf("save preserve: %v", err)
	}
	p, _ := snap.Provider("p1")
	if p.APIKey != key1 || snap.Revision() != 2 {
		t.Fatalf("nil APIKey did not preserve key: %+v rev=%d", p, snap.Revision())
	}
	// Non-empty pointer replaces it.
	snap, err = store.Save(ctx, baseInput(key2), 2)
	if err != nil {
		t.Fatalf("save replace: %v", err)
	}
	p, _ = snap.Provider("p1")
	if p.APIKey != key2 || snap.Revision() != 3 {
		t.Fatalf("APIKey not replaced: %+v rev=%d", p, snap.Revision())
	}
	// Empty pointer clears it.
	clearInput := baseInput("")
	empty := ""
	clearInput.Providers[0].APIKey = &empty
	snap, err = store.Save(ctx, clearInput, 3)
	if err != nil {
		t.Fatalf("save clear: %v", err)
	}
	p, _ = snap.Provider("p1")
	if p.APIKey != "" || snap.View().Providers[0].HasAPIKey || snap.Revision() != 4 {
		t.Fatalf("empty APIKey did not clear key: %+v rev=%d", p, snap.Revision())
	}
	// Explicit write-only key methods.
	snap, err = store.SetAPIKey(ctx, "p1", key3, 4)
	if err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	p, _ = snap.Provider("p1")
	if p.APIKey != key3 || snap.Revision() != 5 || !snap.View().Providers[0].HasAPIKey {
		t.Fatalf("SetAPIKey wrong: %+v rev=%d", p, snap.Revision())
	}
	raw, _ := json.Marshal(snap)
	if strings.Contains(string(raw), key3) || strings.Contains(string(raw), key2) || strings.Contains(string(raw), key1) {
		t.Fatalf("snapshot JSON leaked key: %s", raw)
	}
	if _, err := store.SetAPIKey(ctx, "missing", key3, 5); !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("SetAPIKey missing error = %v", err)
	}
	badKey := "sk-invalid\nSUPER_SECRET_KEY"
	_, err = store.SetAPIKey(ctx, "p1", badKey, 5)
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || strings.Contains(err.Error(), "SUPER_SECRET_KEY") {
		t.Fatalf("SetAPIKey invalid key error = %v", err)
	}
	if _, err := store.SetAPIKey(ctx, "p1", "", 5); !errors.As(err, &validationErr) {
		t.Fatalf("SetAPIKey empty error = %v", err)
	}
	if store.Snapshot().Revision() != 5 {
		t.Fatalf("revision changed after rejected key update: %d", store.Snapshot().Revision())
	}

	snap, err = store.ClearAPIKey(ctx, "p1", 5)
	if err != nil {
		t.Fatalf("ClearAPIKey: %v", err)
	}
	p, _ = snap.Provider("p1")
	if p.APIKey != "" || snap.View().Providers[0].HasAPIKey || snap.Revision() != 6 {
		t.Fatalf("ClearAPIKey wrong: %+v rev=%d", p, snap.Revision())
	}
	if _, err := store.ClearAPIKey(ctx, "missing", 6); !errors.Is(err, ErrProviderNotFound) {
		t.Fatalf("ClearAPIKey missing error = %v", err)
	}
	if _, err := store.ClearAPIKey(ctx, "p1", 5); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("ClearAPIKey stale error = %v", err)
	}
	if store.Snapshot().Revision() != 6 {
		t.Fatalf("revision changed after rejected clears: %d", store.Snapshot().Revision())
	}
}
