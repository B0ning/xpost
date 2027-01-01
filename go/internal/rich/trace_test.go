package rich

import (
	"regexp"
	"strings"
	"testing"

	"xpost/internal/model"
)

// traceRef matches the id the user quotes: an 8-character Crockford base32 code.
var traceRef = regexp.MustCompile(`<br/>#([0-9A-Z]{8})</footer>`)

// The id must stay on its own line under the source link: it is the only token a
// user can quote when a message looks wrong.
func TestTraceIDUnderSourceLink(t *testing.T) {
	tweet := &model.Tweet{ID: "123", Text: "hi", Author: model.Author{Name: "A", ScreenName: "a"}}

	html := BuildWith(tweet, Options{TraceID: "ABCD1234"})
	if !strings.Contains(html, "<footer><a href=") {
		t.Fatalf("source link missing: %s", html)
	}
	match := traceRef.FindStringSubmatch(html)
	if match == nil || match[1] != "ABCD1234" {
		t.Fatalf("trace id not printed under via: %s", html)
	}

	plain := BuildWith(tweet, Options{})
	if strings.Contains(plain, "<br/>#") {
		t.Fatalf("trace id printed without one: %s", plain)
	}
}
