package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// lookupIPAddr is swapped in tests to simulate DNS answers without network I/O.
var lookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

const (
	providerMaxIdleConns        = 16
	providerMaxIdleConnsPerHost = 3
	providerIdleConnTimeout     = 30 * time.Second
	MinTimeoutMS                = 1_000
	MaxTimeoutMS                = 120_000
	MinAttempts                 = 1
	MaxAttempts                 = 5
	MaxIDLength                 = 64
	MaxNameLength               = 100
	MaxModelLength              = 200
	MaxURLBytes                 = 2048
	MaxAPIKeyBytes              = 4096
	MaxRedirects                = 4
)

// ValidateOptions controls validation behavior that depends on deployment.
type ValidateOptions struct {
	// AllowPrivateBase allows loopback/private provider endpoints (for local
	// Ollama or development). Link-local and multicast addresses stay blocked.
	AllowPrivateBase bool
}

// ValidationError is a readable, key-redacted schema/field error.
type ValidationError struct {
	Problems []string
}

func (e *ValidationError) Error() string {
	return "invalid provider config: " + strings.Join(e.Problems, "; ")
}

// AllowPrivateFromEnv reports whether ALLOW_PRIVATE_AI_BASE explicitly enables
// local/private provider endpoints.
func AllowPrivateFromEnv() bool {
	return truthyEnv("ALLOW_PRIVATE_AI_BASE")
}

// ValidateConfig checks limits, uniqueness, URL/SSRF policy and field ranges.
// Error messages never include API keys or raw base URLs.
func ValidateConfig(cfg Config, opts ValidateOptions) error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	if cfg.SchemaVersion != SchemaVersion {
		add("schemaVersion must be %d", SchemaVersion)
	}
	if len(cfg.Providers) > MaxProviders {
		add("providers must contain at most %d entries", MaxProviders)
	}
	if len(cfg.Groups) > MaxGroups {
		add("groups must contain at most %d entries", MaxGroups)
	}

	providerIDs := make(map[string]bool, len(cfg.Providers))
	providerNames := make(map[string]bool, len(cfg.Providers))
	for i, p := range cfg.Providers {
		where := problemLocation("providers", i, p.Name)
		if !validID(p.ID) {
			add("%s.id is required (1-%d chars: letters, digits, _ or -)", where, MaxIDLength)
		} else if providerIDs[p.ID] {
			add("%s.id duplicates another provider id", where)
		} else {
			providerIDs[p.ID] = true
		}

		name := strings.TrimSpace(p.Name)
		switch {
		case name == "" || len([]rune(name)) > MaxNameLength || hasControl(name):
			add("%s.name is required (1-%d chars, no control characters)", where, MaxNameLength)
		case providerNames[strings.ToLower(name)]:
			add("%s.name duplicates another provider name", where)
		default:
			providerNames[strings.ToLower(name)] = true
		}

		if err := ValidateBaseURL(p.BaseURL, opts.AllowPrivateBase); err != nil {
			add("%s.base_url: %s", where, err)
		}
		model := strings.TrimSpace(p.Model)
		if model == "" || len([]rune(model)) > MaxModelLength || hasControl(model) {
			add("%s.model is required (1-%d chars, no control characters)", where, MaxModelLength)
		}
		if err := validateAPIKey(p.APIKey); err != nil {
			add("%s.api_key: %s", where, err)
		}
		if p.TimeoutMS < MinTimeoutMS || p.TimeoutMS > MaxTimeoutMS {
			add("%s.timeout_ms must be between %d and %d", where, MinTimeoutMS, MaxTimeoutMS)
		}
		if p.MaxAttempts < MinAttempts || p.MaxAttempts > MaxAttempts {
			add("%s.max_attempts must be between %d and %d", where, MinAttempts, MaxAttempts)
		}
		if math.IsNaN(p.Temperature) || math.IsInf(p.Temperature, 0) || p.Temperature < 0 || p.Temperature > 2 {
			add("%s.temperature must be between 0 and 2", where)
		}
		if !p.CreatedAt.IsZero() && !p.UpdatedAt.IsZero() && p.UpdatedAt.Before(p.CreatedAt) {
			add("%s.updated_at must not precede created_at", where)
		}
	}

	groupIDs := make(map[string]bool, len(cfg.Groups))
	groupNames := make(map[string]bool, len(cfg.Groups))
	for i, g := range cfg.Groups {
		where := problemLocation("groups", i, g.Name)
		if !validID(g.ID) {
			add("%s.id is required (1-%d chars: letters, digits, _ or -)", where, MaxIDLength)
		} else if groupIDs[g.ID] {
			add("%s.id duplicates another group id", where)
		} else {
			groupIDs[g.ID] = true
		}
		name := strings.TrimSpace(g.Name)
		switch {
		case name == "" || len([]rune(name)) > MaxNameLength || hasControl(name):
			add("%s.name is required (1-%d chars, no control characters)", where, MaxNameLength)
		case groupNames[strings.ToLower(name)]:
			add("%s.name duplicates another group name", where)
		default:
			groupNames[strings.ToLower(name)] = true
		}
		seen := make(map[string]bool, len(g.ProviderIDs))
		for j, id := range g.ProviderIDs {
			id = strings.TrimSpace(id)
			switch {
			case !validID(id):
				add("%s.provider_ids[%d] is not a valid provider id", where, j)
			case !providerIDs[id]:
				add("%s.provider_ids[%d] references an unknown provider", where, j)
			case seen[id]:
				add("%s.provider_ids[%d] duplicates a provider in this group", where, j)
			default:
				seen[id] = true
			}
		}
	}

	if len(problems) == 0 {
		document, err := encodeWire(cfg, 0)
		if err != nil {
			add("config document cannot be encoded")
		} else if len(document) > MaxDocumentBytes {
			add("config document exceeds %d bytes", MaxDocumentBytes)
		}
	}
	if len(problems) > 0 {
		return &ValidationError{Problems: problems}
	}
	return nil
}

func validateAPIKey(key string) error {
	if len(key) > MaxAPIKeyBytes {
		return errors.New("must be at most 4096 bytes")
	}
	if hasControl(key) {
		return errors.New("must not contain control characters")
	}
	return nil
}

func hasControl(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// SafeNameHint returns a bounded, control-free label suitable for validation
// problem messages. It returns "" when no usable characters remain.
func SafeNameHint(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	var builder strings.Builder
	count := 0
	for _, r := range name {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		if count >= 40 {
			break
		}
		builder.WriteRune(r)
		count++
	}
	return strings.TrimSpace(builder.String())
}

func problemLocation(kind string, index int, name string) string {
	if label := SafeNameHint(name); label != "" {
		return fmt.Sprintf("%s[%d] (%s)", kind, index, label)
	}
	return fmt.Sprintf("%s[%d]", kind, index)
}

func validID(id string) bool {
	if id == "" || len(id) > MaxIDLength {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// ValidateBaseURL validates a configured provider base URL. Public endpoints
// must use HTTPS; local/private endpoints are rejected unless allowPrivate is
// true. Link-local, unspecified and multicast hosts are always rejected.
func ValidateBaseURL(raw string, allowPrivate bool) error {
	value := strings.TrimSpace(raw)
	if value == "" {
		return errors.New("must not be empty")
	}
	if len(value) > MaxURLBytes {
		return errors.New("is too long")
	}
	if hasControl(value) {
		return errors.New("must not contain control characters")
	}
	u, err := url.Parse(value)
	if err != nil || !u.IsAbs() || u.Host == "" || u.Opaque != "" {
		return errors.New("must be an absolute URL")
	}
	return validateParsedURL(u, allowPrivate, false)
}

func validateParsedURL(u *url.URL, allowPrivate, allowQuery bool) error {
	if u == nil {
		return errors.New("must be an absolute URL")
	}
	if u.User != nil {
		return errors.New("must not include credentials")
	}
	if !allowQuery && (u.RawQuery != "" || u.ForceQuery) {
		return errors.New("must not include a query string")
	}
	if u.Fragment != "" {
		return errors.New("must not include a fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return errors.New("must use https")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || strings.Contains(host, "%") {
		return errors.New("host is invalid")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("port is invalid")
		}
	}
	class := classifyHost(host)
	if class == hostLinkLocal {
		return errors.New("link-local or multicast hosts are not allowed")
	}
	if class == hostPrivate && !allowPrivate {
		return errors.New("local/private hosts require ALLOW_PRIVATE_AI_BASE=1")
	}
	if scheme == "http" && !(allowPrivate && class == hostPrivate) {
		return errors.New("must use https")
	}
	return nil
}

type hostClass int

const (
	hostPublic hostClass = iota
	hostPrivate
	hostLinkLocal
)

func classifyHost(host string) hostClass {
	if ip := net.ParseIP(host); ip != nil {
		if strings.Contains(host, ":") && (isIPv4Mapped(ip) || isIPv4Compatible(ip)) {
			return hostLinkLocal
		}
		if ipv4 := ip.To4(); ipv4 != nil {
			ip = ipv4
		}
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return hostLinkLocal
		}
		if ip.IsLoopback() || ip.IsPrivate() || isCGNAT(ip) {
			return hostPrivate
		}
		return hostPublic
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return hostPrivate
	}
	return hostPublic
}

func isCGNAT(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64
}

// CheckRedirect returns an http.Client CheckRedirect policy that rejects
// cross-host redirects, URL policy violations and redirect chains longer than
// MaxRedirects. It is exported so #25 can wire it into any client it builds.
func CheckRedirect(allowPrivate bool) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > MaxRedirects {
			return errors.New("provider redirect limit exceeded")
		}
		if req == nil || req.URL == nil {
			return errors.New("provider redirect target is invalid")
		}
		if len(via) > 0 && !sameOriginHost(via[0].URL, req.URL) {
			return errors.New("provider redirect changed host")
		}
		return validateParsedURL(req.URL, allowPrivate, true)
	}
}

func sameOriginHost(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSuffix(a.Hostname(), "."), strings.TrimSuffix(b.Hostname(), ".")) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

// ModelsURL returns the OpenAI-compatible /models endpoint for a provider base
// URL. BaseURL validation happens when the provider is saved.
func ModelsURL(baseURL string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/models"
}

// NewHTTPClient returns a client with the provider redirect policy, a
// resolved-IP dialer guard (DNS rebinding SSRF protection) and an explicit
// timeout.
func NewHTTPClient(allowPrivate bool, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = time.Duration(DefaultTimeoutMS) * time.Millisecond
	}
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: CheckRedirect(allowPrivate),
		Transport:     NewTransport(allowPrivate),
	}
}

// NewTransport returns a cloned default transport whose dialer enforces the
// provider SSRF policy after DNS resolution.
func NewTransport(allowPrivate bool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Never let process-wide HTTP(S)_PROXY settings move the connection to a
	// proxy before the resolved provider address is checked by DialContext.
	transport.Proxy = nil
	transport.DialContext = safeDialContext(allowPrivate, lookupIPAddr)
	transport.MaxIdleConns = providerMaxIdleConns
	transport.MaxIdleConnsPerHost = providerMaxIdleConnsPerHost
	transport.IdleConnTimeout = providerIdleConnTimeout
	return transport
}

// safeDialContext resolves the target host itself and dials only an allowed
// IP. The HTTP stack would otherwise resolve again, letting a DNS-rebinding
// hostname pass literal validation and then connect to loopback or a private
// address.
func safeDialContext(allowPrivate bool, lookup func(context.Context, string) ([]net.IPAddr, error)) func(context.Context, string, string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host == "" || port == "" {
			return nil, errors.New("provider dial target is invalid")
		}
		var addresses []net.IPAddr
		if literal := net.ParseIP(strings.Trim(host, "[]")); literal != nil {
			if strings.Contains(host, ":") && (isIPv4Mapped(literal) || isIPv4Compatible(literal)) {
				return nil, errors.New("provider dial address is not allowed")
			}
			if !strings.Contains(host, ":") && literal.To4() != nil {
				literal = literal.To4()
			}
			addresses = []net.IPAddr{{IP: literal}}
		} else {
			addresses, err = lookup(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("provider host lookup failed: %w", err)
			}
		}
		if len(addresses) == 0 {
			return nil, errors.New("provider host has no addresses")
		}
		// Reject the whole answer if any record is forbidden: a mixed public/
		// private answer is a rebinding attempt, not a normal resolver result.
		for _, address := range addresses {
			if blockedProviderIP(address.IP, allowPrivate) {
				return nil, errors.New("provider dial address is not allowed")
			}
		}
		var lastErr error
		for _, address := range addresses {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(address.IP.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, errors.New("provider dial failed")
	}
}

func blockedProviderIP(ip net.IP, allowPrivate bool) bool {
	if ip == nil {
		return true
	}
	if mapped := ip.To4(); mapped != nil {
		// Resolvers may return IPv4 answers in 16-byte mapped form; classify
		// them as the IPv4 address they are instead of rejecting every mapped
		// answer. Dial literals are rejected before reaching this function.
		ip = mapped
	} else if isIPv4Compatible(ip) {
		// Deprecated ::a.b.c.d has stack-dependent meaning; never dial it.
		return true
	}
	if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	if allowPrivate {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || isCGNAT(ip)
}

func isIPv4Mapped(ip net.IP) bool {
	if len(ip) != net.IPv6len || ip[10] != 0xff || ip[11] != 0xff {
		return false
	}
	for _, b := range ip[:10] {
		if b != 0 {
			return false
		}
	}
	return true
}

// isIPv4Compatible reports whether ip uses the deprecated IPv4-compatible
// ::a.b.c.d form, excluding :: and ::1 which are classified as
// unspecified/loopback. Network stacks disagree on its meaning, so it is
// never dialed.
func isIPv4Compatible(ip net.IP) bool {
	if len(ip) != net.IPv6len || ip.To4() != nil {
		return false
	}
	for _, b := range ip[:12] {
		if b != 0 {
			return false
		}
	}
	return ip[12] != 0 || ip[13] != 0 || ip[14] != 0 || ip[15] > 1
}

func truthyEnv(key string) bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return value == "1" || value == "true"
}
