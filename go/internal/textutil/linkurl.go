package textutil

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// LinkKey ignores only known tracking parameters. Keep the original escaped
// path, the order and spelling of identity parameters, and the fragment (which
// can be a client-side route). Mirror this policy in public/post-text.js.
func LinkKey(raw string) string {
	value := strings.TrimSpace(raw)
	_, rest, absolute := strings.Cut(value, "://")
	if !absolute || strings.ContainsRune(value, '\\') || strings.IndexFunc(value, func(r rune) bool { return r <= ' ' || r == '\x7f' }) >= 0 {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return ""
	}
	host := strings.ToLower(parsed.Host)
	hostname := strings.ToLower(parsed.Hostname())
	var suffix string
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		suffix = rest[end:]
	}
	beforeFragment, fragment, hasFragment := strings.Cut(suffix, "#")
	path, query, hasQuery := strings.Cut(beforeFragment, "?")
	path = strings.TrimRight(path, "/")
	if hasQuery && query != "" {
		query, hasQuery = stripTrackingQuery(query, hostname, path)
	}
	key := parsed.Scheme + "://" + host + path
	if hasQuery {
		key += "?" + query
	}
	if hasFragment {
		key += "#" + fragment
	}
	return key
}

// CleanURL removes tracking parameters from an HTTP(S) URL. X post/article
// URLs drop the whole query and fragment because the path is the destination;
// other links keep functional parameters and fragments and lose only the
// tracking names shared with LinkKey. Invalid input is returned unchanged.
func CleanURL(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return value
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return value
	}
	if isXStatusOrArticle(parsed) {
		if cut := firstQueryOrFragment(value); cut >= 0 {
			return value[:cut]
		}
		return value
	}
	if parsed.RawQuery == "" {
		return value
	}
	query, hasQuery := stripTrackingQuery(parsed.RawQuery, strings.ToLower(parsed.Hostname()), parsed.Path)
	if hasQuery && query == parsed.RawQuery {
		return value
	}
	question := strings.IndexByte(value, '?')
	if question < 0 {
		return value
	}
	end := question + 1 + len(parsed.RawQuery)
	if end > len(value) {
		return value
	}
	if !hasQuery {
		return value[:question] + value[end:]
	}
	return value[:question+1] + query + value[end:]
}

// CanonicalXURL returns the canonical x.com form of an X post/article URL with
// its query and fragment removed. It returns "" for any other host or a URL
// without a path, so callers can safely fall back to their own canonical link.
func CanonicalXURL(raw string) string {
	value := strings.TrimSpace(raw)
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "x.com", "www.x.com", "mobile.x.com", "twitter.com", "www.twitter.com", "mobile.twitter.com":
	default:
		return ""
	}
	path := parsed.EscapedPath()
	if path == "" {
		return ""
	}
	return "https://x.com" + path
}

func isXStatusOrArticle(parsed *url.URL) bool {
	switch strings.ToLower(parsed.Hostname()) {
	case "x.com", "www.x.com", "mobile.x.com", "twitter.com", "www.twitter.com", "mobile.twitter.com":
	default:
		return false
	}
	path := parsed.Path
	return strings.Contains(path, "/status/") || strings.HasPrefix(path, "/i/article/")
}

func firstQueryOrFragment(value string) int {
	sep := strings.Index(value, "://")
	if sep < 0 {
		return -1
	}
	if cut := strings.IndexAny(value[sep+3:], "?#"); cut >= 0 {
		return sep + 3 + cut
	}
	return -1
}

func stripTrackingQuery(query, host, path string) (string, bool) {
	var kept strings.Builder
	found, hasQuery := false, false
	offset := 0
	for part := range strings.SplitSeq(query, "&") {
		name, value, _ := strings.Cut(part, "=")
		if linkTrackingParam(host, path, name, value) {
			if !found && offset > 0 {
				kept.WriteString(query[:offset-1])
				hasQuery = true
			}
			found = true
		} else if found {
			if hasQuery {
				kept.WriteByte('&')
			}
			kept.WriteString(part)
			hasQuery = true
		}
		offset += len(part) + 1
	}
	if !found {
		return query, true
	}
	return kept.String(), hasQuery
}

func linkTrackingParam(host, path, name, value string) bool {
	switch name {
	case "utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "utm_id", "fbclid", "gclid", "msclkid":
		return true
	case "sub_rt":
		return value == "share_pw" && (host == "note.com" || host == "www.note.com")
	case "s", "t":
		switch host {
		case "x.com", "www.x.com", "mobile.x.com", "twitter.com", "www.twitter.com", "mobile.twitter.com":
			return strings.Contains(path, "/status/") || strings.HasPrefix(path, "/i/article/")
		}
	}
	return false
}

// ReplaceLinkCardURL replaces the first URL in text that points at cardURL with
// domain, so the body does not repeat the link the card below already shows.
// The returned text never keeps a partial URL: the whole token is swapped, and
// known share/tracking parameters do not change the destination (see LinkKey).
func ReplaceLinkCardURL(text, cardURL, domain string) (string, bool) {
	key := LinkKey(cardURL)
	name := strings.TrimSpace(domain)
	if key == "" || name == "" {
		return text, false
	}
	var out strings.Builder
	last := 0
	replaced := false
	for _, span := range findURLs(text) {
		if replaced || LinkKey(text[span.start:span.end]) != key {
			continue
		}
		out.WriteString(text[last:span.start])
		out.WriteString(name)
		last = span.end
		replaced = true
	}
	if !replaced {
		return text, false
	}
	out.WriteString(text[last:])
	return out.String(), true
}

// StripURL deletes the first URL in text whose LinkKey equals target's and
// reports whether it removed one. The whole token goes: recognized tracking
// parameters or a trailing slash do not change the destination. A line
// that held only the URL, or only punctuation after its removal, is dropped so
// no empty paragraph is left behind.
func StripURL(text, target string) (string, bool) {
	key := LinkKey(target)
	if key == "" {
		return text, false
	}
	value := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(value, "\n")
	for index, line := range lines {
		for _, span := range findURLs(line) {
			if LinkKey(line[span.start:span.end]) != key {
				continue
			}
			remaining := trimURLGap(line[:span.start] + line[span.end:])
			if remaining == "" || punctuationOnly(remaining) {
				lines = append(lines[:index], lines[index+1:]...)
			} else {
				lines[index] = remaining
			}
			return strings.Join(lines, "\n"), true
		}
	}
	return text, false
}

// trimURLGap collapses the whitespace a deleted URL leaves behind: a link in
// the middle of a sentence must not leave a double space or a trailing space.
func trimURLGap(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

// punctuationOnly reports whether a line is empty after a URL removal in the
// sense that only sentence punctuation remains ("。" after a trailing link).
func punctuationOnly(value string) bool {
	found := false
	for _, r := range value {
		if unicode.IsSpace(r) {
			continue
		}
		found = true
		if !unicode.IsPunct(r) {
			return false
		}
	}
	return found
}

// urlSpan is the byte range of one URL inside a text value.
type urlSpan struct {
	start int
	end   int
}

func hasPrefixFold(value, prefix string) bool {
	return len(value) >= len(prefix) && strings.EqualFold(value[:len(prefix)], prefix)
}

// findURLs lists the http(s) URLs in value, trailing punctuation excluded so
// "see https://x.com/a." does not swallow the full stop. Japanese posts often
// put a CJK stop right after the URL with no space, so the scan is rune-based.
// Closing brackets are matched against openers inside the URL: balanced
// parentheses or IPv6 brackets stay part of the link, while ")" right after a
// bare URL ends it even when prose follows with no space.
func findURLs(value string) []urlSpan {
	var spans []urlSpan
	for index := 0; index < len(value); index++ {
		if value[index] != 'h' && value[index] != 'H' {
			continue
		}
		rest := value[index:]
		if !hasPrefixFold(rest, "https://") && !hasPrefixFold(rest, "http://") {
			continue
		}
		end := index
		var parens, brackets, braces int
	scan:
		for end < len(value) {
			r, size := utf8.DecodeRuneInString(value[end:])
			if isURLStop(r) {
				break
			}
			switch r {
			case '(':
				parens++
			case ')':
				if parens == 0 {
					break scan
				}
				parens--
			case '[':
				brackets++
			case ']':
				if brackets == 0 {
					break scan
				}
				brackets--
			case '{':
				braces++
			case '}':
				if braces == 0 {
					break scan
				}
				braces--
			}
			end += size
		}
		for end > index {
			r, size := utf8.DecodeLastRuneInString(value[index:end])
			if !isURLPunctuation(r) {
				break
			}
			end -= size
		}
		if end <= index {
			continue
		}
		spans = append(spans, urlSpan{start: index, end: end})
		index = end - 1
	}
	return spans
}

// isURLStop ends a URL token at whitespace, quote delimiters and CJK sentence
// punctuation that Japanese and Chinese posts put directly after a link.
func isURLStop(r rune) bool {
	switch r {
	case '<', '>', '"', '\'', '`', '。', '，', '、', '；', '：', '！', '？', '）', '】', '》', '」', '』', '”', '’', '］', '｝', '〉', '〕', '〗', '〙', '〛', '…':
		return true
	}
	return unicode.IsSpace(r)
}

// isURLPunctuation reports trailing characters that belong to the sentence, not
// the URL. Closing brackets are handled while scanning so balanced pairs inside
// a URL (for example Wikipedia titles or IPv6 hosts) are kept.
func isURLPunctuation(r rune) bool {
	switch r {
	case '.', ',', ';', ':', '!', '?', '。', '，', '、', '；', '：', '！', '？', '…':
		return true
	}
	return false
}
