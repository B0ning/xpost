// Package xlink validates X post and article targets without performing lookups.
package xlink

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

const (
	Status  = "status"
	Article = "article"
)

// Target identifies a post or article. Path is the canonical local result path.
// URL preserves the source scheme, authority and status route, with the query,
// fragment and media suffix removed. URL is empty for local paths and bare IDs.
type Target struct {
	Kind string
	ID   string
	Path string
	URL  string
}

var (
	bareID      = regexp.MustCompile(`^[0-9]{5,20}$`)
	statusPath  = regexp.MustCompile(`(?i)^/(?:(i/web|[a-z0-9_-]{1,20})/)?status/([0-9]{1,20})(?:/(?:photo|video)/[1-9][0-9]*)?/?$`)
	articlePath = regexp.MustCompile(`(?i)^/i/article/([0-9]{5,20})/?$`)
)

// Parse accepts one X URL, a root-relative result path, or a bare status ID.
func Parse(raw string) (Target, bool) {
	return parse(raw, true)
}

// ParseURL accepts one X URL with an explicit HTTP(S) scheme or a bare host.
func ParseURL(raw string) (Target, bool) {
	return parse(raw, false)
}

func parse(raw string, allowLocal bool) (Target, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsFunc(raw, invalidURLChar) {
		return Target{}, false
	}
	if allowLocal && bareID.MatchString(raw) {
		return Target{Kind: Status, ID: strings.Clone(raw), Path: "/status/" + raw}, true
	}
	if strings.HasPrefix(raw, "/") {
		if !allowLocal || strings.HasPrefix(raw, "//") {
			return Target{}, false
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			return Target{}, false
		}
		return parsePath(parsed.EscapedPath(), "")
	}

	candidate := raw
	if scheme, _, found := strings.Cut(raw, "://"); !found || strings.ContainsAny(scheme, "/?#") {
		candidate = "https://" + raw
	}
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return Target{}, false
	}
	if !validHost(parsed) {
		return Target{}, false
	}
	return parsePath(parsed.EscapedPath(), parsed.Scheme+"://"+parsed.Host)
}

func invalidURLChar(ch rune) bool {
	return unicode.IsSpace(ch) || unicode.IsControl(ch) || ch == '\\'
}

func validHost(parsed *url.URL) bool {
	if strings.ContainsFunc(parsed.Host, func(ch rune) bool { return ch > unicode.MaxASCII }) {
		return false
	}
	host := parsed.Hostname()
	switch strings.ToLower(host) {
	case "x.com", "www.x.com", "mobile.x.com", "twitter.com", "www.twitter.com", "mobile.twitter.com":
	default:
		return false
	}
	switch parsed.Host {
	case host, host + ":443":
		return true
	case host + ":80":
		return parsed.Scheme == "http"
	default:
		return false
	}
}

func parsePath(path, origin string) (Target, bool) {
	// EscapedPath encodes non-ASCII and spaces. Route syntax is literal ASCII.
	if strings.ContainsRune(path, '%') {
		return Target{}, false
	}
	if match := articlePath.FindStringSubmatch(path); match != nil {
		id := strings.Clone(match[1])
		target := Target{Kind: Article, ID: id, Path: "/i/article/" + id}
		if origin != "" {
			target.URL = origin + target.Path
		}
		return target, true
	}
	if match := statusPath.FindStringSubmatch(path); match != nil {
		route, id := match[1], strings.Clone(match[2])
		suffix := "/status/" + id
		target := Target{Kind: Status, ID: id, Path: suffix}
		if origin != "" {
			target.URL = origin + suffix
			if route != "" {
				target.URL = origin + "/" + route + suffix
			}
		}
		if route != "" && !strings.EqualFold(route, "i") && !strings.EqualFold(route, "i/web") {
			target.Path = "/" + route + suffix
		}
		return target, true
	}
	return Target{}, false
}
