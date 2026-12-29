package app

import (
	"net/http"
	"strings"
)

// notModified implements If-None-Match for existing GET/HEAD representations.
// The application generates strong ETags, but safe methods compare weakly.
func notModified(r *http.Request, etag string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	values := r.Header.Values("If-None-Match")
	if len(values) == 1 && strings.TrimSpace(values[0]) == "*" {
		return true
	}
	match := false
	for _, value := range values {
		for {
			value = strings.TrimLeft(value, " \t,")
			if value == "" {
				break
			}
			value = strings.TrimPrefix(value, "W/")
			if !strings.HasPrefix(value, `"`) {
				return false
			}
			end := 1
			for end < len(value) && value[end] != '"' {
				if c := value[end]; c < '!' || c == 0x7f {
					return false
				}
				end++
			}
			if end == len(value) {
				return false
			}
			match = match || value[:end+1] == etag
			value = strings.TrimLeft(value[end+1:], " \t")
			if value == "" {
				break
			}
			if value[0] != ',' {
				return false
			}
			value = value[1:]
		}
	}
	return match
}
