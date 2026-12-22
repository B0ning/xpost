package clientip

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFromRequestIgnoresXFFFromUntrustedPeer(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	r.Header.Set("X-Forwarded-For", "198.51.100.1")
	if got := FromRequest(r, nil); got != "203.0.113.9" {
		t.Fatalf("untrusted XFF used: %q", got)
	}
}

func TestFromRequestWalksTrustedChainRightToLeft(t *testing.T) {
	trusted := ParseTrustedProxies("127.0.0.1/32,10.0.0.0/8")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:9999"
	r.Header.Set("X-Forwarded-For", "198.51.100.77, 10.0.0.4, 10.0.0.5")
	if got := FromRequest(r, trusted); got != "198.51.100.77" {
		t.Fatalf("rightmost untrusted hop = %q", got)
	}
}

func TestFromRequestRejectsMalformedXFFAndNormalizes(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:9999"
	r.Header.Set("X-Forwarded-For", "not-an-ip")
	if got := FromRequest(r, nil); got != "127.0.0.1" {
		t.Fatalf("malformed XFF = %q", got)
	}
	r.Header.Set("X-Forwarded-For", "2001:0db8::1")
	if got := FromRequest(r, nil); got != "2001:db8::1" {
		t.Fatalf("IPv6 normalization = %q", got)
	}
	r.Header.Set("X-Forwarded-For", "::ffff:203.0.113.5")
	if got := FromRequest(r, nil); got != "203.0.113.5" {
		t.Fatalf("mapped IPv4 normalization = %q", got)
	}
}

func TestParseTrustedProxiesIgnoresInvalidEntries(t *testing.T) {
	nets := ParseTrustedProxies("bad-value,10.1.2.3,not-a-cidr/99")
	if len(nets) != 1 || nets[0].String() != "10.1.2.3/32" {
		t.Fatalf("parsed nets = %v", nets)
	}
	if len(ParseTrustedProxies("garbage")) != 2 {
		t.Fatal("empty valid list did not fall back to loopback defaults")
	}
}
