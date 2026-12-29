// Package mediahttp owns the outbound trust boundary for HTTP media fetches.
package mediahttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
)

const DefaultRules = "pbs.twimg.com,abs.twimg.com,video.twimg.com,twimg.com,.twimg.com,i.ytimg.com"

var ErrDestination = errors.New("media destination not allowed")

type rule struct {
	host, prefix string
	subdomains   bool
}

// Policy accepts exact DNS names, explicit subdomain suffixes (.example.com),
// and optional path prefixes matched on a segment boundary.
type Policy struct{ rules []rule }

func New(rules map[string]struct{}) Policy {
	if len(rules) == 0 {
		rules = ParseRules(DefaultRules)
	}
	p := Policy{rules: make([]rule, 0, len(rules))}
	for entry := range rules {
		host, prefix, scoped := strings.Cut(strings.TrimSpace(entry), "/")
		host = strings.ToLower(host)
		subdomains := strings.HasPrefix(host, ".")
		host = strings.TrimPrefix(host, ".")
		if !dnsName(host) {
			continue
		}
		if scoped {
			prefix = path.Clean("/" + prefix)
		}
		p.rules = append(p.rules, rule{host, prefix, subdomains})
	}
	return p
}

func ParseRules(list string) map[string]struct{} {
	rules := make(map[string]struct{})
	for entry := range strings.SplitSeq(list, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			rules[entry] = struct{}{}
		}
	}
	return rules
}

func dnsName(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func (p Policy) Allows(target *url.URL) bool {
	if target == nil || target.Scheme != "https" || target.Opaque != "" || target.User != nil ||
		(target.Port() != "" && target.Port() != "443") || strings.HasSuffix(target.Host, ":") {
		return false
	}
	host := strings.ToLower(target.Hostname())
	if !dnsName(host) {
		return false
	}
	for _, rule := range p.rules {
		match := host == rule.host
		if rule.subdomains {
			match = strings.HasSuffix(host, "."+rule.host)
		}
		if !match {
			continue
		}
		if rule.prefix == "" {
			return true
		}
		requestPath := target.Path
		if requestPath == "" {
			requestPath = "/"
		}
		clean := path.Clean(requestPath)
		if (requestPath != clean && strings.TrimSuffix(requestPath, "/") != clean) || strings.ContainsAny(requestPath, "\\%") ||
			(target.RawPath != "" && target.EscapedPath() != (&url.URL{Path: target.Path}).EscapedPath()) {
			continue
		}
		if rule.prefix == "/" || clean == rule.prefix || strings.HasPrefix(clean, rule.prefix+"/") {
			return true
		}
	}
	return false
}

// Client preserves explicitly supplied transports (including fixtures), but
// always checks redirects. A nil transport opts into the direct public DNS dialer.
func (p Policy) Client(base *http.Client, timeout time.Duration) *http.Client {
	client := http.Client{Timeout: timeout}
	if base != nil {
		client = *base
	}
	if client.Transport == nil {
		client.Transport = DirectTransport()
	}
	client.Transport = policyTransport{client.Transport, p}
	previous := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 4 || !p.Allows(req.URL) {
			return ErrDestination
		}
		// net/http otherwise forwards the full previous destination in Referer.
		req.Header.Del("Referer")
		if len(via) != 0 {
			if ref := via[0].Header.Get("Referer"); ref != "" {
				req.Header.Set("Referer", ref)
			}
		}
		if previous != nil {
			if err := previous(req, via); err != nil {
				return err
			}
			if !p.Allows(req.URL) {
				return ErrDestination
			}
		}
		return nil
	}
	return &client
}

type policyTransport struct {
	base   http.RoundTripper
	policy Policy
}

func (t policyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.policy.Allows(req.URL) {
		return nil, ErrDestination
	}
	resp, err := t.base.RoundTrip(req)
	if err == nil {
		// Use the actual outbound request, including when a fixture transport
		// does not populate Response.Request itself.
		resp.Request = req
	}
	return resp, err
}

func (t policyTransport) CloseIdleConnections() {
	if transport, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
}

// DirectTransport resolves and dials public addresses without ambient proxies.
func DirectTransport() *http.Transport {
	dialer := &net.Dialer{KeepAlive: 30 * time.Second}
	return &http.Transport{
		DialContext:           publicDialer(net.DefaultResolver.LookupNetIP, dialer.DialContext),
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
	}
}

func publicDialer(resolve func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		host = strings.ToLower(host)
		if err != nil || port != "443" || !dnsName(host) {
			return nil, ErrDestination
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		addresses, err := resolve(ctx, "ip", host)
		if err != nil || len(addresses) == 0 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("media DNS resolution failed")
		}
		// Check the complete answer before dialing. Pass only a validated numeric
		// address to the dialer so it can never resolve the host a second time.
		for _, ip := range addresses {
			if !publicAddress(ip.Unmap()) {
				return nil, ErrDestination
			}
		}
		for _, ip := range addresses {
			if conn, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port)); err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, errors.New("media connection failed")
	}
}

var (
	ipv6Global = netip.PrefixFrom(netip.AddrFrom16([16]byte{0x20}), 3)
	nonPublic  = [...]netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 88, 99}), 24),
		netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:db8::/32"),
		netip.PrefixFrom(netip.AddrFrom16([16]byte{0x20, 1}), 23),
		netip.PrefixFrom(netip.AddrFrom16([16]byte{0x20, 2}), 16),
		netip.PrefixFrom(netip.AddrFrom16([16]byte{0x3f, 0xff}), 20),
	}
)

func publicAddress(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && !ipv6Global.Contains(ip)) {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
