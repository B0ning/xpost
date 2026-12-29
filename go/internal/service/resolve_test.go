package service

import (
	"errors"
	"testing"
)

func TestResolveValidatesTarget(t *testing.T) {
	// No upstream is configured. Status resolutions and invalid article
	// targets must return without entering the article lookup path.
	svc := New(Config{})
	for _, tc := range []struct{ input, id string }{
		{" 12345 ", "12345"},
		{"/status/1", "1"},
		{"/alice/STATUS/12345/photo/1?s=20", "12345"},
		{"twitter.com/i/web/status/12345/video/1", "12345"},
		{"https://example.test/alice/status/12345", ""},
		{"https://x.com/redirect?next=https://x.com/alice/status/12345", ""},
		{"https://x.com/alice/status/12345abc", ""},
		{"https://x.com/i/article/12345abc", ""},
		{"https://x.com/i/article/123456789012345678901", ""},
		{"https://example.test/i/article/12345", ""},
		{"shared https://x.com/alice/status/12345", ""},
	} {
		id, err := svc.Resolve(t.Context(), tc.input)
		var wantErr error
		if tc.id == "" {
			wantErr = ErrInvalidURL
		}
		if id != tc.id || !errors.Is(err, wantErr) {
			t.Errorf("Resolve(%q) = %q, %v; want %q, %v", tc.input, id, err, tc.id, wantErr)
		}
	}
}
