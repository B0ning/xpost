// Package clientip derives a bounded, canonical client key from an HTTP
// request without trusting arbitrary X-Forwarded-For headers.
//
// X-Forwarded-For is honored only when the socket peer is in the trusted proxy
// list. The header is walked from right to left, skipping trusted hops, so a
// client cannot prepend a fake address to its bucket key. Malformed headers
// fall back to the socket peer.
package clientip

import (
	"net"
	"net/http"
	"strings"
)

// ParseTrustedProxies parses a comma-separated list of IP addresses or CIDR
// ranges (TRUSTED_PROXIES). When the list is empty or has no valid entries it
// defaults to loopback only, which keeps local proxies and tests working
// without trusting every RFC1918 peer. Invalid entries are ignored rather than
// widening trust.
func ParseTrustedProxies(raw string) []*net.IPNet {
	var nets []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		value := strings.TrimSpace(part)
		if value == "" {
			continue
		}
		if strings.Contains(value, "/") {
			_, network, err := net.ParseCIDR(value)
			if err == nil && network != nil {
				nets = append(nets, network)
			}
			continue
		}
		ip := canonicalIP(value)
		if ip == nil {
			continue
		}
		bits := 128
		if ip.To4() != nil {
			bits = 32
		}
		nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	if len(nets) == 0 {
		return DefaultTrustedProxies()
	}
	return nets
}

// DefaultTrustedProxies returns the loopback ranges (IPv4 and IPv6).
func DefaultTrustedProxies() []*net.IPNet {
	return []*net.IPNet{
		{IP: net.IPv4(127, 0, 0, 0), Mask: net.CIDRMask(8, 32)},
		{IP: net.IPv6loopback, Mask: net.CIDRMask(128, 128)},
	}
}

// FromRequest returns a normalized client IP. trusted nil means loopback only.
func FromRequest(r *http.Request, trusted []*net.IPNet) string {
	if r == nil {
		return "unknown"
	}
	if len(trusted) == 0 {
		trusted = DefaultTrustedProxies()
	}
	remote := remoteIP(r.RemoteAddr)
	if remote == nil {
		return "unknown"
	}
	if !isTrusted(remote, trusted) {
		return remote.String()
	}
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return remote.String()
	}
	var hops []net.IP
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			token := strings.TrimSpace(part)
			if token == "" {
				continue
			}
			ip := canonicalIP(token)
			if ip == nil {
				// A malformed chain is not trustworthy; use the socket peer.
				return remote.String()
			}
			hops = append(hops, ip)
		}
	}
	if len(hops) == 0 {
		return remote.String()
	}
	// Walk from the closest hop backwards; the first untrusted hop is the
	// client address the trusted proxy actually observed.
	for index := len(hops) - 1; index >= 0; index-- {
		if !isTrusted(hops[index], trusted) {
			return hops[index].String()
		}
	}
	// Every hop is a trusted proxy; return the farthest left entry as the
	// originating address.
	return hops[0].String()
}

// TrustedPeer reports whether the socket peer is in the configured trusted
// proxy ranges. An empty configuration trusts loopback only.
func TrustedPeer(r *http.Request, trusted []*net.IPNet) bool {
	if r == nil {
		return false
	}
	if len(trusted) == 0 {
		trusted = DefaultTrustedProxies()
	}
	return isTrusted(remoteIP(r.RemoteAddr), trusted)
}

func remoteIP(remoteAddr string) net.IP {
	value := strings.TrimSpace(remoteAddr)
	if value == "" {
		return nil
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		return canonicalIP(host)
	}
	// Drop brackets for a bare IPv6 literal if present.
	return canonicalIP(strings.Trim(value, "[]"))
}

func canonicalIP(value string) net.IP {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil {
		return nil
	}
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

func isTrusted(ip net.IP, trusted []*net.IPNet) bool {
	for _, network := range trusted {
		if network != nil && network.Contains(ip) {
			return true
		}
	}
	return false
}
