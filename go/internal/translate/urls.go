package translate

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"xpost/internal/textutil"
)

// urlPlaceholderPattern matches the stable URL placeholders sent to the model.
// Whitespace inside the brackets is tolerated because models occasionally pad
// the token (for example "[[ XPOST_URL_0 ]]") without translating it.
var urlPlaceholderPattern = regexp.MustCompile(`\[\[\s*XPOST_URL_(\d+)\s*\]\]`)
var protectedTextPattern = regexp.MustCompile("(?s)```.*?```|`[^`\\r\\n]+`")
var protectedTextPlaceholderPattern = regexp.MustCompile(`\[\[\s*XPOST_PROTECTED_(\d+)\s*\]\]`)

func maskProtectedText(value string) (string, []string) {
	matches := protectedTextPattern.FindAllStringIndex(value, -1)
	if len(matches) == 0 {
		return value, nil
	}
	var out strings.Builder
	protected := make([]string, 0, len(matches))
	last := 0
	for index, match := range matches {
		out.WriteString(value[last:match[0]])
		out.WriteString("[[XPOST_PROTECTED_")
		out.WriteString(strconv.Itoa(index))
		out.WriteString("]]")
		protected = append(protected, value[match[0]:match[1]])
		last = match[1]
	}
	out.WriteString(value[last:])
	return out.String(), protected
}

func restoreProtectedText(value string, protected []string) (string, error) {
	matches := protectedTextPlaceholderPattern.FindAllStringSubmatchIndex(value, -1)
	if len(matches) != len(protected) {
		if len(protected) == 0 && len(matches) == 0 {
			return value, nil
		}
		return "", &outputValidationError{reason: "protected text changed", code: "protected_text"}
	}
	var out strings.Builder
	last := 0
	for index, match := range matches {
		if value[match[2]:match[3]] != strconv.Itoa(index) {
			return "", &outputValidationError{reason: "protected text changed", code: "protected_text"}
		}
		out.WriteString(value[last:match[0]])
		out.WriteString(protected[index])
		last = match[1]
	}
	out.WriteString(value[last:])
	return out.String(), nil
}

func urlPlaceholder(index int) string {
	return "[[XPOST_URL_" + strconv.Itoa(index) + "]]"
}

type byteSpan struct {
	start int
	end   int
}

// urlSpansIn returns the byte ranges of URLs using the same boundary rules the
// rich/card renderers use (CJK punctuation, quotes, brackets and trailing
// sentence punctuation stay outside the URL).
func urlSpansIn(text string) []byteSpan {
	var spans []byteSpan
	offset := 0
	for _, segment := range textutil.SplitURLs(text) {
		length := len(segment.Text)
		if segment.URL {
			spans = append(spans, byteSpan{start: offset, end: offset + length})
		}
		offset += length
	}
	return spans
}

// stripURLs removes URL segments while keeping the surrounding prose intact.
func stripURLs(text string) string {
	segments := textutil.SplitURLs(text)
	hasURL := false
	for _, segment := range segments {
		if segment.URL {
			hasURL = true
			break
		}
	}
	if !hasURL {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	for _, segment := range segments {
		if segment.URL {
			out.WriteByte(' ')
		} else {
			out.WriteString(segment.Text)
		}
	}
	return out.String()
}

// maskURLs replaces every URL token in text with a stable placeholder in order
// of appearance. The returned slice holds the exact original token for each
// placeholder index so restoration is byte-for-byte identical.
func maskURLs(text string) (string, []string) {
	segments := textutil.SplitURLs(text)
	hasURL := false
	for _, segment := range segments {
		if segment.URL {
			hasURL = true
			break
		}
	}
	if !hasURL {
		return text, nil
	}
	var out strings.Builder
	out.Grow(len(text))
	urls := make([]string, 0, len(segments)/2)
	for _, segment := range segments {
		if segment.URL {
			urls = append(urls, segment.Text)
			out.WriteString(urlPlaceholder(len(urls) - 1))
			continue
		}
		out.WriteString(segment.Text)
	}
	return out.String(), urls
}

// restoreURLs puts the original URL tokens back into a model output. Every
// masked URL must appear exactly once: missing, duplicated, extra or
// out-of-range placeholders are retryable validation failures so a link is
// never silently lost, duplicated or turned into translated label text.
func restoreURLs(output string, urls []string) (string, error) {
	matches := urlPlaceholderPattern.FindAllStringSubmatchIndex(output, -1)
	if len(urls) == 0 {
		if len(matches) > 0 {
			return "", &outputValidationError{reason: "unexpected url placeholder", code: validationCodeUnexpectedURL}
		}
		return output, nil
	}
	if len(matches) == 0 || len(matches) != len(urls) {
		return "", &outputValidationError{reason: "missing url placeholder", code: validationCodeMissingURL}
	}
	seen := make([]bool, len(urls))
	indices := make([]int, len(matches))
	for i, match := range matches {
		index, err := strconv.Atoi(output[match[2]:match[3]])
		if err != nil || index < 0 || index >= len(urls) {
			return "", &outputValidationError{reason: "missing url placeholder", code: validationCodeMissingURL}
		}
		if seen[index] {
			return "", &outputValidationError{reason: "invalid url placeholder", code: validationCodeDuplicateURL}
		}
		seen[index] = true
		indices[i] = index
	}
	for _, present := range seen {
		if !present {
			return "", &outputValidationError{reason: "missing url placeholder", code: validationCodeMissingURL}
		}
	}
	var out strings.Builder
	out.Grow(len(output))
	last := 0
	for i, match := range matches {
		out.WriteString(output[last:match[0]])
		url := urls[indices[i]]
		if previous, ok := lastRune(output[:match[0]]); ok {
			if first, _ := utf8.DecodeRuneInString(url); textutil.NeedsCJKSpacing(previous, first) {
				out.WriteByte(' ')
			}
		}
		out.WriteString(url)
		if next, ok := firstRune(output[match[1]:]); ok {
			if final, _ := utf8.DecodeLastRuneInString(url); textutil.NeedsCJKSpacing(final, next) {
				out.WriteByte(' ')
			}
		}
		last = match[1]
	}
	out.WriteString(output[last:])
	return out.String(), nil
}

func lastRune(value string) (rune, bool) {
	if value == "" {
		return 0, false
	}
	r, _ := utf8.DecodeLastRuneInString(value)
	return r, true
}

func firstRune(value string) (rune, bool) {
	if value == "" {
		return 0, false
	}
	r, _ := utf8.DecodeRuneInString(value)
	return r, true
}
