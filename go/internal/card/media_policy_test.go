package card

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"reflect"
	"testing"
)

func TestCardMediaPolicyScopesRedirectsWithInjectedTransport(t *testing.T) {
	var pixels bytes.Buffer
	if err := png.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	var paths []string
	redirectChecks := 0
	client := &http.Client{
		Transport: mediaPolicyRoundTrip(func(r *http.Request) (*http.Response, error) {
			paths = append(paths, r.URL.Path)
			header := make(http.Header)
			var status int
			body := http.NoBody
			switch r.URL.Path {
			case "/photos/redirect":
				status = http.StatusFound
				header.Set("Location", "https://edge.cdn.test/media/image.png")
			case "/photos/refused":
				status = http.StatusFound
				header.Set("Location", "https://edge.cdn.test/archive/image.png")
			case "/media/image.png":
				status = http.StatusOK
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(pixels.Bytes()))}, nil
			default:
				t.Fatalf("unexpected request %s", r.URL.Path)
			}
			return &http.Response{StatusCode: status, Header: header, Body: body}, nil
		}),
		CheckRedirect: func(next *http.Request, _ []*http.Request) error {
			redirectChecks++
			if next.Header.Get("Referer") != "https://x.com/" {
				t.Fatal("redirect exposed the initial card media destination")
			}
			return nil
		},
	}
	r := New(Config{Client: client, AllowedHosts: map[string]struct{}{"media.test/photos": {}, ".cdn.test/media": {}}})
	got, release := r.fetchImage(context.Background(), "https://media.test/photos/redirect?token=fixture", true)
	defer release()
	if got == nil || got.Bounds().Size() != (image.Point{X: 2, Y: 3}) {
		t.Fatalf("allowed redirected image: %v", got)
	}
	for _, denied := range []string{"https://media.test/photos/refused", "https://sub.media.test/photos/image.png", "https://media.test:9443/photos/image.png"} {
		if got, release := r.fetchImage(context.Background(), denied, true); got != nil {
			release()
			t.Fatal("fetched a destination outside the configured media rules")
		}
	}
	if want := []string{"/photos/redirect", "/media/image.png", "/photos/refused"}; !reflect.DeepEqual(paths, want) || redirectChecks != 1 {
		t.Fatalf("outbound paths = %v; redirect checks = %d", paths, redirectChecks)
	}
}

type mediaPolicyRoundTrip func(*http.Request) (*http.Response, error)

func (rt mediaPolicyRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }
