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

func TestProviderProxyEnvironmentCannotBypassResolvedIPCheck(t *testing.T) {
	proxyRequests := make(chan struct{}, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyRequests <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	if proxy := NewTransport(false).Proxy; proxy != nil {
		t.Fatal("provider transport still reads environment proxy settings")
	}

	original := lookupIPAddr
	t.Cleanup(func() { lookupIPAddr = original })
	lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	_, err := NewHTTPClient(false, time.Second).Get("https://blocked-provider.example/v1/models")
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("proxy environment bypassed provider IP policy: %v", err)
	}
	select {
	case <-proxyRequests:
		t.Fatal("environment proxy received a provider request")
	default:
	}
}

func TestProviderBaseURLRejectsMappedIPv4EvenWhenPrivateAllowed(t *testing.T) {
	if err := ValidateBaseURL("https://[::ffff:127.0.0.1]/v1", true); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("IPv4-mapped private provider URL was not rejected by policy: %v", err)
	}
}

func TestBlockedProviderIPClassifiesMappedAnswersAsIPv4(t *testing.T) {
	// net.ParseIP returns IPv4 literals in 16-byte mapped form, and resolver
	// answers may arrive the same way; those must stay usable when public.
	public := net.ParseIP("1.2.3.4")
	if len(public) != net.IPv6len {
		t.Fatalf("precondition: ParseIP returned %d bytes for public-ip", len(public))
	}
	if blockedProviderIP(public, false) {
		t.Fatal("public IPv4 answer in mapped form was rejected")
	}
	if !blockedProviderIP(net.ParseIP("::ffff:10.0.0.5"), false) {
		t.Fatal("mapped private IPv4 answer was allowed")
	}
	if blockedProviderIP(net.ParseIP("::ffff:10.0.0.5"), true) {
		t.Fatal("mapped private answer rejected although ALLOW_PRIVATE is set")
	}
	if !blockedProviderIP(net.ParseIP("::ffff:169.254.169.254"), false) {
		t.Fatal("mapped link-local answer was allowed")
	}
	if !blockedProviderIP(net.ParseIP("::1.2.3.4"), true) {
		t.Fatal("deprecated IPv4-compatible address was allowed")
	}
	if err := ValidateBaseURL("https://[::1.2.3.4]/v1", true); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("IPv4-compatible provider URL was not rejected: %v", err)
	}
}

func TestProviderDialRejectsMappedAndLinkLocalEvenWhenPrivateAllowed(t *testing.T) {
	transports := []*http.Transport{NewTransport(true)}
	for _, transport := range transports {
		_, err := transport.DialContext(context.Background(), "tcp", "[::ffff:127.0.0.1]:80")
		if err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Fatalf("IPv4-mapped loopback did not fail policy check: %v", err)
		}
		_, err = transport.DialContext(context.Background(), "tcp", "169.254.169.254:80")
		if err == nil {
			t.Fatal("link-local dialed")
		}
	}
}
