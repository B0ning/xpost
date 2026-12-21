package telegram

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Supported X/Twitter hosts are exact, case-insensitive hostnames. Mirror
// domains (fxtwitter/vxtwitter) are intentionally not accepted here.
var supportedXHosts = map[string]bool{
	"x.com":              true,
	"www.x.com":          true,
	"mobile.x.com":       true,
	"twitter.com":        true,
	"www.twitter.com":    true,
	"mobile.twitter.com": true,
}

var (
	userSegmentPattern  = regexp.MustCompile(`(?i)^[a-z0-9_]{1,20}$`)
	rawSchemeURLPattern = regexp.MustCompile("(?i)https?://[^\\s<>\"'`()\\[\\]{}，。；：！？（）【】「」]+")
	rawBareURLPattern   = regexp.MustCompile("(?i)(?:www\\.|mobile\\.)?(?:x\\.com|twitter\\.com)/[^\\s<>\"'`()\\[\\]{}，。；：！？（）【】「」]+")
)

type supportedXLink struct {
	kind      string // "status" or "article"
	id        string
	link      string // normalized link without tracking query/fragment
	canonical string // case-folded host+path used to deduplicate repeated links
}

func allDigits(value string, minLen, maxLen int) bool {
	if len(value) < minLen || len(value) > maxLen {
		return false
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// parseSupportedXLink validates host, path, and numeric id. Only paths the
// existing Service.Resolve understands are accepted:
//   - /<user>/status/<digits>
//   - /status/<digits>
//   - /i/status/<digits>
//   - /i/article/<digits>
func parseSupportedXLink(raw string) (supportedXLink, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return supportedXLink{}, false
	}
	candidate := raw
	if !strings.Contains(raw, "://") {
		if strings.HasPrefix(raw, "//") {
			return supportedXLink{}, false
		}
		candidate = "https://" + raw
	}
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Opaque != "" || parsed.User != nil {
		return supportedXLink{}, false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return supportedXLink{}, false
	}
	host := strings.ToLower(parsed.Hostname())
	if !supportedXHosts[host] {
		return supportedXLink{}, false
	}
	hostPort := strings.ToLower(parsed.Host)
	if hostPort != host && hostPort != host+":443" {
		return supportedXLink{}, false
	}
	if strings.Contains(parsed.EscapedPath(), "%") {
		return supportedXLink{}, false
	}
	rawPath := strings.TrimPrefix(parsed.Path, "/")
	rawPath = strings.TrimSuffix(rawPath, "/")
	if rawPath == "" {
		return supportedXLink{}, false
	}
	parts := strings.Split(rawPath, "/")
	for _, part := range parts {
		if part == "" {
			return supportedXLink{}, false
		}
	}

	var kind, id string
	var normalizedParts []string
	switch {
	case len(parts) == 3 && strings.EqualFold(parts[0], "i") &&
		strings.EqualFold(parts[1], "article") && allDigits(parts[2], 5, 20):
		kind, id = "article", parts[2]
		normalizedParts = []string{"i", "article", id}
	case len(parts) == 3 && strings.EqualFold(parts[1], "status") &&
		userSegmentPattern.MatchString(parts[0]) && allDigits(parts[2], 1, 20):
		kind, id = "status", parts[2]
		normalizedParts = []string{parts[0], "status", id}
	case len(parts) == 2 && strings.EqualFold(parts[0], "status") &&
		allDigits(parts[1], 1, 20):
		kind, id = "status", parts[1]
		normalizedParts = []string{"status", id}
	default:
		return supportedXLink{}, false
	}

	normalizedPath := "/" + strings.Join(normalizedParts, "/")
	return supportedXLink{
		kind:      kind,
		id:        id,
		link:      scheme + "://" + parsed.Host + normalizedPath,
		canonical: kind + ":" + id,
	}, true
}

func trimURLToken(token string) string {
	return strings.TrimRight(token, ".,;:!?)]}>，。；：！？）】」』”’…〉］｝〕〗\"'")
}

func rawURLTokens(text string) []string {
	schemeSpans := rawSchemeURLPattern.FindAllStringIndex(text, -1)
	var tokens []string
	for _, span := range schemeSpans {
		token := trimURLToken(text[span[0]:span[1]])
		if token != "" {
			tokens = append(tokens, token)
		}
	}
	for _, span := range rawBareURLPattern.FindAllStringIndex(text, -1) {
		insideScheme := false
		for _, outer := range schemeSpans {
			if span[0] >= outer[0] && span[0] < outer[1] {
				insideScheme = true
				break
			}
		}
		if insideScheme {
			continue
		}
		if span[0] > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:span[0]])
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) ||
				strings.ContainsRune("_@.-/", prev) {
				continue
			}
		}
		token := trimURLToken(text[span[0]:span[1]])
		if token != "" {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// extractSupportedXLinks collects URLs from text and Telegram entities
// (`url` slices use UTF-16 offsets; `text_link` carries the target URL), then
// deduplicates them by normalized host+path. Unsupported domains/paths are
// ignored so callers can distinguish zero supported links from one valid link.
func extractSupportedXLinks(textValue string, entities any) []supportedXLink {
	var candidates []string
	for _, entity := range entityMaps(entities) {
		switch strings.ToLower(text(entity["type"])) {
		case "url":
			if value, ok := utf16EntityText(textValue, entity); ok {
				candidates = append(candidates, value)
			}
		case "text_link":
			if value := strings.TrimSpace(text(entity["url"])); value != "" {
				candidates = append(candidates, value)
			}
		}
	}
	candidates = append(candidates, rawURLTokens(textValue)...)

	seen := map[string]bool{}
	var links []supportedXLink
	for _, candidate := range candidates {
		link, ok := parseSupportedXLink(candidate)
		if !ok || seen[link.canonical] {
			continue
		}
		seen[link.canonical] = true
		links = append(links, link)
	}
	return links
}

func entityMaps(value any) []map[string]any {
	switch entities := value.(type) {
	case []any:
		result := make([]map[string]any, 0, len(entities))
		for _, item := range entities {
			if entity, ok := item.(map[string]any); ok {
				result = append(result, entity)
			}
		}
		return result
	case []map[string]any:
		return entities
	default:
		return nil
	}
}

func intField(value any) (int, bool) {
	number, err := strconv.Atoi(botID(value))
	if err != nil {
		return 0, false
	}
	return number, true
}

// utf16EntityText slices raw at Telegram's UTF-16 offset/length units.
func utf16EntityText(raw string, entity map[string]any) (string, bool) {
	offset, ok := intField(entity["offset"])
	if !ok {
		return "", false
	}
	length, ok := intField(entity["length"])
	if !ok || offset < 0 || length < 0 {
		return "", false
	}
	units := utf16.Encode([]rune(raw))
	end := offset + length
	if end < offset || end > len(units) {
		return "", false
	}
	return string(utf16.Decode(units[offset:end])), true
}
