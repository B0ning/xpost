package translate

import (
	"regexp"
	"strconv"
	"strings"
)

// urlPlaceholderPattern matches the stable URL placeholders sent to the model.
// Whitespace inside the brackets is tolerated because models occasionally pad
// the token (for example "[[ XPOST_URL_0 ]]") without translating it.
var urlPlaceholderPattern = regexp.MustCompile(`\[\[\s*XPOST_URL_(\d+)\s*\]\]`)

func urlPlaceholder(index int) string {
	return "[[XPOST_URL_" + strconv.Itoa(index) + "]]"
}

// maskURLs replaces every URL token in text with a stable placeholder in order
// of appearance. The returned slice holds the exact original token for each
// placeholder index so restoration is byte-for-byte identical.
func maskURLs(text string) (string, []string) {
	matches := linkPattern.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text, nil
	}
	var out strings.Builder
	out.Grow(len(text))
	urls := make([]string, 0, len(matches))
	last := 0
	for _, span := range matches {
		out.WriteString(text[last:span[0]])
		urls = append(urls, text[span[0]:span[1]])
		out.WriteString(urlPlaceholder(len(urls) - 1))
		last = span[1]
	}
	out.WriteString(text[last:])
	return out.String(), urls
}

// restoreURLs puts the original URL tokens back into a model output. Every
// masked URL must survive the translation: a dropped placeholder or an index
// outside the masked range is rejected as a retryable validation failure so a
// link is never silently lost or turned into translated label text.
func restoreURLs(output string, urls []string) (string, error) {
	if len(urls) == 0 {
		return output, nil
	}
	matches := urlPlaceholderPattern.FindAllStringSubmatchIndex(output, -1)
	if len(matches) == 0 {
		return "", &outputValidationError{reason: "missing url placeholder"}
	}
	seen := make([]bool, len(urls))
	indices := make([]int, len(matches))
	for i, match := range matches {
		index, err := strconv.Atoi(output[match[2]:match[3]])
		if err != nil || index < 0 || index >= len(urls) {
			return "", &outputValidationError{reason: "missing url placeholder"}
		}
		seen[index] = true
		indices[i] = index
	}
	for _, present := range seen {
		if !present {
			return "", &outputValidationError{reason: "missing url placeholder"}
		}
	}
	var out strings.Builder
	out.Grow(len(output))
	last := 0
	for i, match := range matches {
		out.WriteString(output[last:match[0]])
		out.WriteString(urls[indices[i]])
		last = match[1]
	}
	out.WriteString(output[last:])
	return out.String(), nil
}
