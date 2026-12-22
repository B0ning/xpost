package provider

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviderDialBlocksLoopbackUnlessExplicitlyAllowed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	blocked := NewHTTPClient(false, 2*time.Second)
	if _, err := blocked.Get(server.URL); err == nil {
		t.Fatal("public-only provider client reached loopback")
	}
	allowed := NewHTTPClient(true, 2*time.Second)
	resp, err := allowed.Get(server.URL)
	if err != nil {
		t.Fatalf("explicit private provider client refused loopback: %v", err)
	}
	resp.Body.Close()
}

func TestProviderDialRejectsDNSRebindingAnswers(t *testing.T) {
	original := lookupIPAddr
	t.Cleanup(func() { lookupIPAddr = original })
	lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("169.254.169.254")}}, nil
	}
	client := NewHTTPClient(false, time.Second)
	_, err := client.Get("https://rebind.example/v1/models")
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("DNS rebinding answer was not rejected: %v", err)
	}
}

func TestProviderDialRejectsMappedAndLinkLocalEvenWhenPrivateAllowed(t *testing.T) {
	transports := []*http.Transport{NewTransport(true)}
	for _, transport := range transports {
		_, err := transport.DialContext(context.Background(), "tcp", "[::ffff:127.0.0.1]:80")
		if err == nil {
			t.Fatal("IPv4-mapped loopback dialed")
		}
		_, err = transport.DialContext(context.Background(), "tcp", "169.254.169.254:80")
		if err == nil {
			t.Fatal("link-local dialed")
		}
	}
}
