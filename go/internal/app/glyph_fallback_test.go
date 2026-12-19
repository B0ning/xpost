package app

import (
	"path/filepath"
	"strings"
	"testing"
)

func assertFallbackNames(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("fallback count = %d, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if filepath.Base(got[i]) != want[i] {
			t.Fatalf("fallback[%d] = %s, want %s", i, filepath.Base(got[i]), want[i])
		}
	}
}

func TestFallbackFontsPrefersNotoSansSC(t *testing.T) {
	t.Setenv("FONT_FILE_FALLBACKS", "")
	assertFallbackNames(t, fallbackFonts(), []string{
		"NotoSansSC-Medium.ttf",
		"NotoSansKR-Regular.ttf",
		"NotoSansArabic-Regular.ttf",
		"NotoSansThai-Regular.ttf",
		"NotoSansDevanagari-Regular.ttf",
		"NotoSansKannada-Regular.ttf",
		"NotoEmoji-Regular.ttf",
	})
	if !strings.HasSuffix(fallbackFonts()[0], filepath.Join("assets", "fonts", "NotoSansSC-Medium.ttf")) {
		t.Fatalf("NotoSansSC path = %s", fallbackFonts()[0])
	}
}

func TestFallbackFontsEnvOverride(t *testing.T) {
	t.Setenv("FONT_FILE_FALLBACKS", " /opt/a.ttf , , /opt/b.ttf ")
	got := fallbackFonts()
	want := []string{"/opt/a.ttf", "/opt/b.ttf"}
	if len(got) != len(want) {
		t.Fatalf("override = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("override[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
