package app

import (
	"bytes"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPlaceholderCardPNGIsLightweightSkeleton(t *testing.T) {
	data, err := placeholderCardPNG()
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 512*1024 {
		t.Fatalf("placeholder card is too heavy: %d bytes", len(data))
	}
	decoded, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if bounds := decoded.Bounds(); bounds.Dx() != 1280 || bounds.Dy() != 720 {
		t.Fatalf("placeholder bounds = %v", bounds)
	}
}

func TestPlaceholderCardEndpointIsStaticPNG(t *testing.T) {
	srv := httptest.NewServer(New(ConfigFromEnv()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/card/placeholder")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("content-type") != "image/png" {
		t.Fatalf("placeholder response = %d %q", resp.StatusCode, resp.Header.Get("content-type"))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(bytes.NewReader(body)); err != nil {
		t.Fatalf("placeholder body is not PNG: %v", err)
	}
}
