package logging

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	redacted        = "[REDACTED]"
	maxSecrets      = 64
	maxSecretBytes  = 4096
	minSubstringKey = 6
)

var (
	botTokenPattern = regexp.MustCompile(`/bot[^/\s"']+`)
	bearerPattern   = regexp.MustCompile(`(?i)\bbearer\s+[^\s"',;]+`)
	secrets         secretSet
)

// AddSecret is a bounded backstop for legacy free-text diagnostics. Callers
// must not log raw secrets. Provider jobs already sanitize their own pinned
// configuration snapshot (including short keys), even after rotation.
func AddSecret(value string) {
	value = strings.TrimSpace(value)
	if len(value) != 0 && len(value) <= maxSecretBytes {
		secrets.add(value)
	}
}

// This cache retains at most maxSecrets recently registered values. Rotation
// refreshes entries that remain current; displaced historical keys need no
// tombstones. Readers see one immutable, longest-first view per record.
type secretSet struct {
	mu        sync.Mutex
	revision  uint64
	published atomic.Pointer[[]registeredSecret]
}

type registeredSecret struct {
	value string
	used  uint64
}

func (s *secretSet) list() []registeredSecret {
	if p := s.published.Load(); p != nil {
		return *p
	}
	return nil
}

func (s *secretSet) add(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.list()
	oldest, found := 0, -1
	for i, item := range current {
		if item.value == value {
			found = i
			break
		}
		if item.used < current[oldest].used {
			oldest = i
		}
	}
	if found >= 0 && current[found].used == s.revision {
		return
	}
	s.revision++
	switch {
	case found < 0 && len(current) < maxSecrets:
		next := make([]registeredSecret, len(current)+1)
		copy(next, current)
		next[len(current)] = registeredSecret{strings.Clone(value), s.revision}
		publishSecrets(&s.published, next)
	default:
		next := slices.Clone(current)
		if found >= 0 {
			next[found].used = s.revision
		} else {
			next[oldest] = registeredSecret{strings.Clone(value), s.revision}
		}
		publishSecrets(&s.published, next)
	}
}

func publishSecrets(dst *atomic.Pointer[[]registeredSecret], values []registeredSecret) {
	slices.SortStableFunc(values, func(a, b registeredSecret) int { return len(b.value) - len(a.value) })
	dst.Store(&values)
}

func scrub(text string, keys []registeredSecret, errorText bool) string {
	if text == "" {
		return text
	}
	for _, key := range keys {
		if len(key.value) >= minSubstringKey {
			text = strings.ReplaceAll(text, key.value, redacted)
		} else if text == key.value {
			return redacted
		} else if errorText {
			text = redactToken(text, key.value)
		}
	}
	if strings.Contains(text, "/bot") {
		text = botTokenPattern.ReplaceAllString(text, "/bot"+redacted)
	}
	if strings.ContainsAny(text, " \t") && strings.Contains(strings.ToLower(text), "bearer") {
		text = bearerPattern.ReplaceAllString(text, "Bearer "+redacted)
	}
	return text
}

// Short credentials cannot be substring-replaced in every message without
// corrupting ordinary words. Mask them at boundaries in legacy errors and
// unconditionally in named credential fields; correlated errors omit text.
func redactToken(text, token string) string {
	var result strings.Builder
	start := 0
	for offset := 0; offset < len(text); {
		i := strings.Index(text[offset:], token)
		if i < 0 {
			break
		}
		i += offset
		end := i + len(token)
		if (i == 0 || !tokenByte(text[i-1])) && (end == len(text) || !tokenByte(text[end])) {
			result.WriteString(text[start:i])
			result.WriteString(redacted)
			start = end
		}
		offset = end
	}
	if start == 0 {
		return text
	}
	result.WriteString(text[start:])
	return result.String()
}

func tokenByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

type redactor struct {
	keys       []registeredSecret
	correlated bool
}

func (s redactor) attr(a slog.Attr) slog.Attr {
	if a.Equal(slog.Attr{}) {
		return a
	}
	// Correlation is server-owned, not an arbitrary attr from a caller.
	key := strings.ToLower(a.Key)
	switch key {
	case "trace_id", "request_id", "operation_id", "parent_trace_id":
		return slog.Attr{}
	}
	value := a.Value.Resolve()
	if value.Kind() == slog.KindAny && value.Any() == nil {
		return slog.Attr{}
	}
	switch key {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "password", "credentials", "secret", "token", "key", "api_key", "apikey", "x-api-key",
		"x-trace-continuation", "x-media-trace-link", "x-telegram-bot-api-secret-token", "url", "query", "raw_query", "body", "request_body", "response_body", "payload", "headers",
		"text", "comment", "source_text", "translated_text":
		return slog.String(a.Key, redacted)
	case "err", "error":
		if s.correlated {
			return slog.String(a.Key, errorClass(value.Any()))
		}
		if value.Kind() == slog.KindString {
			return slog.String(a.Key, scrub(value.String(), s.keys, true))
		}
	}
	switch value.Kind() {
	case slog.KindString:
		value = slog.StringValue(scrub(value.String(), s.keys, false))
	case slog.KindAny:
		if err, ok := value.Any().(error); ok {
			if s.correlated {
				value = slog.StringValue(errorClass(err))
			} else {
				value = slog.StringValue(scrub(err.Error(), s.keys, true))
			}
		} else {
			// Don't implicitly serialize arbitrary structs or maps (for
			// example requests, provider config or decoded upstream bodies).
			value = slog.StringValue(redacted)
		}
	case slog.KindGroup:
		attrs := value.Group()
		var cleaned []slog.Attr
		for i, attr := range attrs {
			next := s.attr(attr)
			if cleaned == nil && !next.Equal(attr) {
				cleaned = make([]slog.Attr, i, len(attrs))
				copy(cleaned, attrs[:i])
			}
			if cleaned != nil && !next.Equal(slog.Attr{}) {
				cleaned = append(cleaned, next)
			}
		}
		if cleaned != nil {
			value = slog.GroupValue(cleaned...)
		}
	}
	return slog.Attr{Key: a.Key, Value: value}
}

func errorClass(value any) string {
	err, _ := value.(error)
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "failed"
	}
}
