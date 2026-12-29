// Package testutil contains shared local test fixtures.
package testutil

import (
	"errors"
	"net/http"
	"net/http/httptest"
)

const MediaHost = "media.test"
const MediaOrigin = "https://" + MediaHost

// MediaClient retains a TLS server's transport while routing synthetic fixture
// hosts to its local address. Never use this client outside a controlled test.
func MediaClient(server *httptest.Server, hosts ...string) *http.Client {
	client := *server.Client()
	client.Transport = fixtureTransport{client.Transport, server.Listener.Addr().String(), hosts}
	return &client
}

type fixtureTransport struct {
	base    http.RoundTripper
	address string
	hosts   []string
}

func (t fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for _, host := range t.hosts {
		if req.URL.Hostname() == host {
			clone := req.Clone(req.Context())
			clone.URL.Host = t.address
			clone.Host = t.address
			return t.base.RoundTrip(clone)
		}
	}
	return nil, errors.New("unmapped synthetic media host")
}
