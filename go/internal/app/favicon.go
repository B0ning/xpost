package app

import (
	"net/http"
	"sync"
)

var (
	faviconOnce sync.Once
	faviconData []byte
)

// favicon serves a tiny inline SVG so browsers stop logging a 404.
func (s *server) favicon(w http.ResponseWriter, r *http.Request) {
	faviconOnce.Do(func() {
		faviconData = []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32">` +
			`<rect width="32" height="32" rx="7" fill="#0b0f14"/>` +
			`<path d="M8 9l7 8-7 8h4l5-6 5 6h4l-7-8 7-8h-4l-5 6-5-6z" fill="#e7e9ea"/>` +
			`</svg>`)
	})
	w.Header().Set("content-type", "image/svg+xml")
	w.Header().Set("cache-control", "public, max-age=604800")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(faviconData)
	}
}
