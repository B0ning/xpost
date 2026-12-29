package provider

import "testing"

func TestResolveAPIKeyScopesRetentionToOrigin(t *testing.T) {
	previous := Provider{BaseURL: "https://api.example.com/v1", APIKey: "key-old"}
	if got, err := ResolveAPIKey(previous, "https://api.example.com/v2", nil); err != nil || got != "key-old" {
		t.Fatalf("same-origin path edit = %q, %v", got, err)
	}
	if _, err := ResolveAPIKey(previous, "https://other.example.com/v1", nil); err == nil {
		t.Fatal("cross-origin edit retained key without explicit input")
	}
	cleared := ""
	if got, err := ResolveAPIKey(previous, "https://other.example.com/v1", &cleared); err != nil || got != "" {
		t.Fatalf("explicit clear = %q, %v", got, err)
	}
	replacement := "key-new"
	if got, err := ResolveAPIKey(previous, "https://other.example.com/v1", &replacement); err != nil || got != replacement {
		t.Fatalf("explicit replacement = %q, %v", got, err)
	}
}
