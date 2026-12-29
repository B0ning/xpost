package telegram

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"xpost/internal/xlink"
)

var rawURLTokenPattern = regexp.MustCompile("[^\\s<>\"'`，。；：！？（）【】「」『』《》“”‘’、]+")

type supportedXLink struct {
	kind string
	id   string
	link string // normalized source URL
}

func parseSupportedXLink(raw string) (supportedXLink, bool) {
	target, ok := xlink.ParseURL(raw)
	return supportedXLink{kind: target.Kind, id: target.ID, link: target.URL}, ok
}

func trimURLToken(token string) string {
	return strings.TrimRight(token, ".,;:!?)]}>，。；：！？）】」』”’…〉］｝〕〗\"'")
}

func rawURLTokens(text string) []string {
	var tokens []string
	for _, word := range rawURLTokenPattern.FindAllString(text, -1) {
		token := strings.TrimLeft(trimURLToken(word), "([{")
		if strings.ContainsRune(token, '/') {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// extractSupportedXLinks collects URLs from text and Telegram entities
// (`url` slices use UTF-16 offsets; `text_link` carries the target URL), then
// deduplicates them by kind and ID. Unsupported domains/paths are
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
		if !ok {
			continue
		}
		key := link.kind + ":" + link.id
		if seen[key] {
			continue
		}
		seen[key] = true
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
