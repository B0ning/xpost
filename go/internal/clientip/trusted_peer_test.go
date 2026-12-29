package clientip

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTrustedPeerUsesSocketAddressOnly(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.9:1234"
	if TrustedPeer(r, nil) {
		t.Fatal("untrusted socket peer accepted")
	}
	r.RemoteAddr = "127.0.0.1:1234"
	if !TrustedPeer(r, nil) {
		t.Fatal("loopback socket peer rejected")
	}
}
