package xlink_test

import (
	"encoding/json"
	"os"
	"testing"

	"xpost/internal/xlink"
)

func TestParseTargetFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/targets.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Input string
		xlink.Target
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			if got, ok := xlink.Parse(tc.Input); ok != (tc.Kind != "") || got != tc.Target {
				t.Fatalf("Parse(%q) = %#v, %v; want %#v", tc.Input, got, ok, tc.Target)
			}
			wantURL := xlink.Target{}
			if tc.URL != "" {
				wantURL = tc.Target
			}
			if got, ok := xlink.ParseURL(tc.Input); ok != (tc.URL != "") || got != wantURL {
				t.Fatalf("ParseURL(%q) = %#v, %v; want %#v", tc.Input, got, ok, wantURL)
			}
		})
	}
}
