package mediahttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"testing"
)

func TestMediaPolicyAllowedDestination(t *testing.T) {
	p := New(ParseRules("MEDIA.test/photos, .cdn.test/media, exact.test"))
	for _, test := range []struct {
		target  string
		allowed bool
	}{
		{"https://media.test/photos/p.jpg?name=large", true},
		{"https://MEDIA.test:443/photos/", true},
		{"https://a.cdn.test/media/thumb.png", true},
		{"https://nested.a.cdn.test/media/thumb.png", true},
		{"https://exact.test/any", true},
		{"https://cdn.test/media/thumb.png", false},
		{"https://img.exact.test/any", false},
		{"https://media.test/photostream/p.jpg", false},
		{"https://a.cdn.test/assets/thumb.png", false},
		{"https://media.test:8443/photos/p.jpg", false},
		{"http://media.test/photos/p.jpg", false},
	} {
		t.Run(test.target, func(t *testing.T) {
			u, err := url.Parse(test.target)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Allows(u); got != test.allowed {
				t.Fatalf("allows = %t, want %t", got, test.allowed)
			}
		})
	}
}

func TestMediaPolicyChecksEveryRedirectAndBoundsTheChain(t *testing.T) {
	var hits int
	base := &http.Client{Transport: fixtureRoundTrip(func(r *http.Request) (*http.Response, error) {
		hits++
		header := make(http.Header)
		header.Set("Location", "/photos/"+strconv.Itoa(hits))
		return &http.Response{StatusCode: http.StatusFound, Header: header, Body: http.NoBody}, nil
	})}
	p := New(ParseRules("media.test/photos"))
	const origin = "https://media.test/photos/0"
	resp, err := p.Client(base, 0).Get(origin)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrDestination) || hits != 5 {
		t.Fatalf("redirected %d requests, error = %v", hits, err)
	}
}

type fixtureRoundTrip func(*http.Request) (*http.Response, error)

func (rt fixtureRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func TestMediaPolicyDialsOnlyValidatedResolverAnswers(t *testing.T) {
	public := netip.AddrFrom4([4]byte{8, 8, 4, 4})
	for _, test := range []struct {
		name string
		ips  []netip.Addr
		want error
	}{
		{"public", []netip.Addr{public}, nil},
		{"mixed", []netip.Addr{public, netip.IPv4Unspecified()}, ErrDestination},
		{"private", []netip.Addr{netip.AddrFrom4([4]byte{10, 0, 0, 1})}, ErrDestination},
		{"carrier", []netip.Addr{netip.AddrFrom4([4]byte{100, 64, 0, 1})}, ErrDestination},
		{"loopback_v6", []netip.Addr{netip.IPv6Loopback()}, ErrDestination},
	} {
		t.Run(test.name, func(t *testing.T) {
			var lookedUp, dialed bool
			resolve := func(_ context.Context, network, host string) ([]netip.Addr, error) {
				if lookedUp || network != "ip" || host != "media.test" {
					t.Fatalf("unexpected DNS lookup %q %q", network, host)
				}
				lookedUp = true
				return test.ips, nil
			}
			dial := func(_ context.Context, network, address string) (net.Conn, error) {
				if dialed || network != "tcp" || address != net.JoinHostPort(public.String(), "443") {
					t.Fatalf("unexpected dial %q %q", network, address)
				}
				dialed = true
				left, right := net.Pipe()
				t.Cleanup(func() { _ = right.Close() })
				return left, nil
			}
			conn, err := publicDialer(resolve, dial)(context.Background(), "tcp", "media.test:443")
			if conn != nil {
				_ = conn.Close()
			}
			if !errors.Is(err, test.want) || !lookedUp || dialed != (test.want == nil) {
				t.Fatalf("error = %v; resolved = %t; dialed = %t", err, lookedUp, dialed)
			}
		})
	}
}
