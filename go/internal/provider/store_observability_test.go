package provider

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"xpost/internal/logging"
)

func TestStoreEmitsFixedLifecycleFields(t *testing.T) {
	var logs bytes.Buffer
	previous := logging.Default()
	logging.SetDefault(logging.New(&logs))
	t.Cleanup(func() { logging.SetDefault(previous) })
	store := openTempStore(t, StoreOptions{})
	if _, err := store.Save(context.Background(), baseInput("store-observe-key"), 0); err != nil {
		t.Fatal(err)
	}
	text := logs.String()
	for _, want := range []string{`"event":"provider_store"`, `"stage":"bootstrap"`, `"stage":"activate"`, `"action":"save"`, `"provider_revision":1`} {
		if !strings.Contains(text, want) {
			t.Fatalf("store event missing %q: %s", want, text)
		}
	}
	for _, forbidden := range []string{"store-observe-key", store.Path()} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("store event leaked %q: %s", forbidden, text)
		}
	}
}
