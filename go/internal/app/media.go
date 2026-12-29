package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/webp"

	"xpost/internal/imageutil"
	"xpost/internal/mediahttp"
	"xpost/internal/model"
)

const (
	imageSlots         = 16
	videoSlots         = 8
	maxImageBytes      = 8 << 20
	maxPlaylistBytes   = 2 << 20
	maxVideoBytes      = 512 << 20
	mediaFetchTimeout  = 15 * time.Second
	videoStreamTimeout = 5 * time.Minute
	mediaUserAgent     = "XPost-Go/0.1 (+https://xpost.cloady.io)"
)

func defaultImageHosts() map[string]struct{} {
	return mediahttp.ParseRules(env("IMAGE_PROXY_HOSTS", mediahttp.DefaultRules))
}

func defaultMediaClients() (upstream, video *http.Client) {
	transport := mediahttp.DirectTransport()
	return &http.Client{Transport: transport, Timeout: mediaFetchTimeout}, &http.Client{Transport: transport}
}

func configureMedia(cfg *Config) mediahttp.Policy {
	if len(cfg.AllowedHosts) == 0 {
		cfg.AllowedHosts = defaultImageHosts()
	}
	policy := mediahttp.New(cfg.AllowedHosts)
	if cfg.VideoClient == nil {
		if cfg.UpstreamClient == nil || cfg.UpstreamClient.Transport == nil {
			if cfg.UpstreamClient == nil {
				cfg.UpstreamClient = &http.Client{Timeout: mediaFetchTimeout}
			} else {
				client := *cfg.UpstreamClient
				cfg.UpstreamClient = &client
			}
			cfg.UpstreamClient.Transport = mediahttp.DirectTransport()
		}
		stream := *cfg.UpstreamClient
		stream.Timeout = 0
		cfg.VideoClient = &stream
	}
	cfg.UpstreamClient = policy.Client(cfg.UpstreamClient, mediaFetchTimeout)
	cfg.VideoClient = policy.Client(cfg.VideoClient, 0)
	return policy
}

func (d *mediaDelivery) fetch(ctx context.Context, client *http.Client, target *url.URL, accept, rangeValue string) (*http.Response, error) {
	d.attempts++
	d.upstreamStatus = 0
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", mediaUserAgent)
	req.Header.Set("Referer", "https://x.com/")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if rangeValue != "" {
		req.Header.Set("Range", rangeValue)
	}
	resp, err := client.Do(req)
	if resp != nil {
		d.upstreamStatus = resp.StatusCode
	}
	return resp, err
}

func (s *server) admitMedia(w http.ResponseWriter, r *http.Request, slots chan struct{}, message string, delivery *mediaDelivery) (release func(), ok bool) {
	fairRelease, fairOK := s.mediaFair.acquire(s.clientIP(r))
	if !fairOK {
		delivery.result = "busy"
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "BUSY", message)
		return nil, false
	}
	if r.Context().Err() != nil {
		fairRelease()
		delivery.result = "canceled"
		return nil, false
	}
	if !s.tryAdmission(slots) {
		fairRelease()
		delivery.result = "busy"
		w.Header().Set("retry-after", "1")
		writeError(w, http.StatusServiceUnavailable, "BUSY", message)
		return nil, false
	}
	delivery.admitted = true
	return func() {
		s.releaseAdmission(slots)
		fairRelease()
	}, true
}

func (s *server) image(w http.ResponseWriter, r *http.Request) {
	delivery := startMediaDelivery(w)
	release, ok := s.admitMedia(w, r, s.imageSlots, "图片队列已满，请稍后重试", delivery)
	if !ok {
		return
	}
	defer release()
	raw := strings.TrimSpace(r.URL.Query().Get("u"))
	if raw == "" {
		delivery.result = "invalid_target"
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "missing u")
		return
	}
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != "https" || target.Host == "" {
		delivery.result = "invalid_target"
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid image url")
		return
	}
	if !s.mediaPolicy.Allows(target) {
		delivery.result = "denied_target"
		writeError(w, http.StatusForbidden, "FORBIDDEN", "image host not allowed")
		return
	}
	const attempts = 2
	var lastErr error
	for index, candidate := range imageTargets(target) {
		if !s.mediaPolicy.Allows(candidate) {
			continue
		}
		for attempt := range attempts {
			if err := r.Context().Err(); err != nil {
				delivery.result = "canceled"
				return
			}
			if attempt == 0 && index > 0 {
				delivery.fallback = true
			}
			resp, err := delivery.fetch(r.Context(), s.cfg.UpstreamClient, candidate, "image/*", "")
			lastErr = err
			if err != nil {
				delivery.result = mediaFailure(r.Context(), err, "upstream_fetch")
				if delivery.result == "denied_target" {
					break
				}
				continue
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				delivery.result = "upstream_status"
				resp.Body.Close()
				if resp.StatusCode >= 500 && attempt+1 < attempts {
					continue
				}
				// A missing maxres thumbnail has a smaller known fallback.
				break
			}
			ctype := mediaContentType(resp)
			if !isImageContentType(ctype) {
				resp.Body.Close()
				delivery.result = "invalid_type"
				break
			}
			body, err := readMediaBody(resp, maxImageBytes)
			resp.Body.Close()
			lastErr = err
			if err != nil {
				delivery.result = mediaFailure(r.Context(), err, "upstream_read")
				continue
			}
			serveImage(w, r, body, ctype, delivery, s.decodeBudget)
			return
		}
	}
	if r.Context().Err() != nil {
		delivery.result = "canceled"
		return
	}
	writeImageFailure(w, imageFailureStatus(delivery.upstreamStatus, lastErr))
}

// serveImage forwards the original bytes. Only older links with an explicit
// page parameter request a slice of a tall image.
func serveImage(w http.ResponseWriter, r *http.Request, body []byte, ctype string, delivery *mediaDelivery, budget *imageutil.Budget) {
	query := r.URL.Query()
	if !query.Has("page") {
		writeImageBody(w, r, body, ctype, delivery)
		return
	}
	page, err := strconv.Atoi(strings.TrimSpace(query.Get("page")))
	if err != nil || page < 1 {
		delivery.result = "page_missing"
		writeImagePageMissing(w)
		return
	}
	config, format, err := imageutil.CheckBytes(body)
	if err != nil {
		delivery.result = "invalid_image"
		if errors.Is(err, imageutil.ErrTooLarge) {
			delivery.result = "oversize"
		}
		writeImageFailure(w, http.StatusBadGateway)
		return
	}
	reserve, err := budget.Reserve(r.Context(), int64(config.Width)*int64(config.Height))
	if err != nil {
		delivery.result = "memory_budget"
		writeError(w, http.StatusServiceUnavailable, "BUSY", "图片解码资源暂时繁忙")
		return
	}
	defer reserve()
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		// An unreadable image cannot be sliced; repeating the whole image
		// would give callers the wrong content for every page.
		delivery.result = "invalid_image"
		writeImageFailure(w, http.StatusBadGateway)
		return
	}
	bounds := img.Bounds()
	pages := model.ImagePages(int64(bounds.Dx()), int64(bounds.Dy()))
	if page > pages {
		delivery.result = "page_missing"
		writeImagePageMissing(w)
		return
	}
	if pages > 1 {
		slice, sliceType, err := imagePage(img, format, page, pages)
		if err != nil {
			delivery.result = "image_encode"
			writeImageFailure(w, http.StatusBadGateway)
			return
		}
		body, ctype = slice, sliceType
	}
	writeImageBody(w, r, body, ctype, delivery)
}

// imagePage cuts one page out of img and re-encodes it. Integer offsets put
// every source row in exactly one slice without a gap or overlap.
func imagePage(img image.Image, format string, page, pages int) ([]byte, string, error) {
	bounds := img.Bounds()
	top := (page - 1) * bounds.Dy() / pages
	bottom := page * bounds.Dy() / pages
	rect := image.Rect(bounds.Min.X, bounds.Min.Y+top, bounds.Max.X, bounds.Min.Y+bottom)
	slice := cropImage(img, rect)
	var buffer bytes.Buffer
	if format == "jpeg" {
		if err := jpeg.Encode(&buffer, slice, &jpeg.Options{Quality: 90}); err != nil {
			return nil, "", err
		}
		return buffer.Bytes(), "image/jpeg", nil
	}
	// WebP has no encoder in the stdlib or x/image, and a palette or alpha
	// slice should not turn into a lossy JPEG. PNG keeps every pixel.
	if err := png.Encode(&buffer, slice); err != nil {
		return nil, "", err
	}
	return buffer.Bytes(), "image/png", nil
}

func cropImage(img image.Image, rect image.Rectangle) image.Image {
	if sub, ok := img.(interface {
		SubImage(image.Rectangle) image.Image
	}); ok {
		return sub.SubImage(rect)
	}
	cropped := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	draw.Draw(cropped, cropped.Bounds(), img, rect.Min, draw.Src)
	return cropped
}

func writeImagePageMissing(w http.ResponseWriter) {
	w.Header().Set("cache-control", "no-store")
	writeError(w, http.StatusNotFound, "NOT_FOUND", "image page not found")
}

func writeImageBody(w http.ResponseWriter, r *http.Request, body []byte, ctype string, delivery *mediaDelivery) {
	w.Header().Set("content-type", ctype)
	w.Header().Set("cache-control", "public, max-age=604800, immutable")
	w.Header().Set("x-content-type-options", "nosniff")
	// Telegram's media fetcher drops chunked image responses.
	writeBufferedMedia(w, r, body, delivery)
}

func imageTargets(target *url.URL) []*url.URL {
	targets := []*url.URL{target}
	// Older YouTube videos may only have a smaller thumbnail without baked-in bars.
	if !strings.EqualFold(target.Hostname(), "i.ytimg.com") || !strings.HasSuffix(strings.ToLower(target.Path), "/maxresdefault.jpg") {
		return targets
	}
	fallback := *target
	dir := target.Path[:strings.LastIndex(target.Path, "/")+1]
	fallback.Path, fallback.RawPath = dir+"mqdefault.jpg", ""
	return append(targets, &fallback)
}

func isImageContentType(ctype string) bool {
	switch ctype {
	case "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp", "image/avif":
		return true
	}
	return false
}

// A 200 placeholder would stick in Telegram's cache after the real cover recovers.
func writeImageFailure(w http.ResponseWriter, status int) {
	w.Header().Set("cache-control", "no-store")
	code := "IMAGE_UPSTREAM_FAILED"
	if status == http.StatusGatewayTimeout {
		code = "IMAGE_TIMEOUT"
	}
	writeError(w, status, code, "image upstream failed")
}

func imageFailureStatus(upstreamStatus int, err error) int {
	var netErr net.Error
	if upstreamStatus == http.StatusGatewayTimeout || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

var errMediaTooLarge = errors.New("media body too large")

func readMediaBody(resp *http.Response, limit int64) ([]byte, error) {
	if resp.ContentLength > limit {
		return nil, errMediaTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(body)) > limit {
		return nil, errMediaTooLarge
	}
	if err == nil && resp.ContentLength > int64(len(body)) {
		return nil, io.ErrUnexpectedEOF
	}
	return body, err
}

func mediaFailure(ctx context.Context, err error, fallback string) string {
	switch {
	case ctx.Err() != nil, errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errMediaTooLarge):
		return "oversize"
	case errors.Is(err, mediahttp.ErrDestination):
		return "denied_target"
	default:
		return fallback
	}
}

func mediaContentType(resp *http.Response) string {
	ctype, _, _ := strings.Cut(resp.Header.Get("content-type"), ";")
	return strings.ToLower(strings.TrimSpace(ctype))
}

func writeBufferedMedia(w http.ResponseWriter, r *http.Request, body []byte, delivery *mediaDelivery) {
	if r.Context().Err() != nil {
		delivery.result = "canceled"
		return
	}
	w.Header().Set("content-length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		delivery.result = "headers_only"
		return
	}
	n, err := w.Write(body)
	delivery.bytes = int64(n)
	if err != nil || n != len(body) {
		delivery.result = mediaFailure(r.Context(), err, "downstream_write")
		panic(http.ErrAbortHandler)
	}
	delivery.result = "complete"
}

func (s *server) video(w http.ResponseWriter, r *http.Request) {
	s.streamMedia(w, r, "video", allowedVideoContentType)
}

func (s *server) hlsResource(w http.ResponseWriter, r *http.Request) {
	s.streamMedia(w, r, "hls resource", allowedHLSResourceType)
}

func (s *server) streamMedia(w http.ResponseWriter, r *http.Request, kind string, allowedType func(string) bool) {
	delivery := startMediaDelivery(w)
	message := "媒体队列已满，请稍后重试"
	if kind == "video" {
		message = "视频队列已满，请稍后重试"
	}
	release, ok := s.admitMedia(w, r, s.videoSlots, message, delivery)
	if !ok {
		return
	}
	defer release()
	target, err := url.Parse(strings.TrimSpace(r.URL.Query().Get("u")))
	if err != nil || !s.mediaPolicy.Allows(target) {
		delivery.result = "denied_target"
		writeError(w, http.StatusForbidden, "FORBIDDEN", kind+" host not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), videoStreamTimeout)
	defer cancel()
	resp, err := delivery.fetch(ctx, s.cfg.VideoClient, target, "", r.Header.Get("Range"))
	if err != nil {
		delivery.result = mediaFailure(r.Context(), err, "upstream_fetch")
		if r.Context().Err() != nil {
			return
		}
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", kind+" fetch failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		delivery.result = "upstream_status"
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", fmt.Sprintf("%s upstream %d", kind, resp.StatusCode))
		return
	}
	if !allowedType(mediaContentType(resp)) {
		delivery.result = "invalid_type"
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", kind+" upstream content type not allowed")
		return
	}
	if resp.ContentLength > maxVideoBytes {
		delivery.result = "oversize"
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", kind+" upstream too large")
		return
	}
	for _, header := range [...]string{"content-type", "content-length", "content-range", "accept-ranges", "etag"} {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	if kind == "video" {
		w.Header().Set("cache-control", "public, max-age=86400")
	} else {
		w.Header().Set("cache-control", "no-store")
	}
	w.Header().Set("x-content-type-options", "nosniff")
	if r.Context().Err() != nil {
		delivery.result = "canceled"
		return
	}
	controller := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	_ = controller.SetWriteDeadline(deadline)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		delivery.result = "headers_only"
		return
	}
	var flush func() error
	if resp.ContentLength < 0 {
		flush = controller.Flush
	}
	delivery.bytes, delivery.result = copyMediaStream(r.Context(), w, resp, maxVideoBytes, flush)
	if delivery.result != "complete" {
		// Status is already committed. Abort the response rather than present
		// a truncated chunked body as a complete representation.
		panic(http.ErrAbortHandler)
	}
	if err := controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		delivery.result = mediaFailure(r.Context(), err, "downstream_write")
		panic(http.ErrAbortHandler)
	}
}

func allowedVideoContentType(value string) bool {
	switch value {
	case "video/mp4", "video/quicktime", "video/webm", "video/x-m4v":
		return true
	}
	return false
}

func allowedHLSResourceType(value string) bool {
	if allowedVideoContentType(value) {
		return true
	}
	switch value {
	case "application/octet-stream", "binary/octet-stream", "application/json", "video/mp2t", "video/iso.segment",
		"audio/aac", "audio/aacp", "audio/mpeg", "audio/mp4", "audio/iso.segment", "text/vtt":
		return true
	}
	return false
}

type mediaStreamWriter struct {
	io.Writer
	flush func() error
	err   error
}

func (w *mediaStreamWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil && w.flush != nil {
		if flushErr := w.flush(); !errors.Is(flushErr, http.ErrNotSupported) {
			err = flushErr
		}
	}
	w.err = err
	return n, err
}

func copyMediaStream(ctx context.Context, w io.Writer, resp *http.Response, limit int64, flush func() error) (int64, string) {
	dst := mediaStreamWriter{Writer: w, flush: flush}
	n, err := io.Copy(&dst, &io.LimitedReader{R: resp.Body, N: limit})
	if err == nil && n == limit {
		var extra [1]byte
		if count, probeErr := io.ReadFull(resp.Body, extra[:]); count != 0 {
			err = errMediaTooLarge
		} else if probeErr != io.EOF {
			err = probeErr
		}
	}
	if err == nil && resp.ContentLength > n {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		if dst.err != nil {
			return n, mediaFailure(ctx, dst.err, "downstream_write")
		}
		return n, mediaFailure(ctx, err, "upstream_read")
	}
	if ctx.Err() != nil {
		return n, "canceled"
	}
	return n, "complete"
}

func (s *server) hls(w http.ResponseWriter, r *http.Request) {
	delivery := startMediaDelivery(w)
	release, ok := s.admitMedia(w, r, s.videoSlots, "媒体队列已满，请稍后重试", delivery)
	if !ok {
		return
	}
	defer release()
	target, err := url.Parse(strings.TrimSpace(r.URL.Query().Get("u")))
	if err != nil || !s.mediaPolicy.Allows(target) {
		delivery.result = "denied_target"
		writeError(w, http.StatusForbidden, "FORBIDDEN", "hls host not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	resp, err := delivery.fetch(ctx, s.cfg.UpstreamClient, target, "", "")
	if err != nil {
		delivery.result = mediaFailure(r.Context(), err, "upstream_fetch")
		if r.Context().Err() != nil {
			return
		}
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "hls fetch failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		delivery.result = "upstream_status"
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", fmt.Sprintf("hls upstream %d", resp.StatusCode))
		return
	}
	if !allowedPlaylistContentType(mediaContentType(resp)) {
		delivery.result = "invalid_type"
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "hls playlist content type not allowed")
		return
	}
	body, err := readMediaBody(resp, maxPlaylistBytes)
	if err != nil {
		delivery.result = mediaFailure(r.Context(), err, "upstream_read")
		if r.Context().Err() != nil {
			return
		}
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "hls playlist unavailable")
		return
	}
	rewritten, err := rewriteHLS(string(body), resp.Request.URL, s.mediaPolicy)
	if err != nil {
		delivery.result = mediaFailure(r.Context(), err, "invalid_playlist")
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", "hls playlist not supported")
		return
	}
	w.Header().Set("content-type", "application/vnd.apple.mpegurl")
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("x-content-type-options", "nosniff")
	writeBufferedMedia(w, r, rewritten, delivery)
}

func allowedPlaylistContentType(ctype string) bool {
	switch ctype {
	case "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl", "audio/x-mpegurl", "text/plain", "application/octet-stream", "":
		return true
	}
	return false
}

var errHLS = errors.New("unsupported HLS playlist")

func rewriteHLS(playlist string, base *url.URL, policy mediahttp.Policy) ([]byte, error) {
	first, tail, _ := strings.Cut(playlist, "\n")
	if strings.TrimSuffix(first, "\r") != "#EXTM3U" {
		return nil, errHLS
	}
	rewrite := func(value, endpoint string) (string, error) {
		if value == "" || strings.Contains(value, "{$") {
			return "", errHLS
		}
		reference, err := url.Parse(value)
		if err != nil {
			return "", errHLS
		}
		absolute := base.ResolveReference(reference)
		if !policy.Allows(absolute) {
			return "", mediahttp.ErrDestination
		}
		return endpoint + "?u=" + url.QueryEscape(absolute.String()), nil
	}
	const manifest, resource = "/api/hls", "/api/hls/resource"
	var out bytes.Buffer
	out.Grow(len(playlist))
	out.WriteString("#EXTM3U")
	variant := false
	for raw := range strings.SplitSeq(tail, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#EXT") {
			tag, attrs, _ := strings.Cut(line, ":")
			var endpoint string
			switch tag {
			case "#EXT-X-STREAM-INF":
				variant = true
			case "#EXT-X-MEDIA", "#EXT-X-I-FRAME-STREAM-INF", "#EXT-X-IMAGE-STREAM-INF", "#EXT-X-RENDITION-REPORT":
				endpoint = manifest
			case "#EXT-X-KEY", "#EXT-X-SESSION-KEY", "#EXT-X-MAP", "#EXT-X-PART", "#EXT-X-PRELOAD-HINT", "#EXT-X-SESSION-DATA":
				endpoint = resource
			case "#EXT-X-CONTENT-STEERING", "#EXT-X-DEFINE":
				return nil, errHLS
			case "#EXT-X-DATERANGE":
				if strings.Contains(attrs, "X-ASSET-URI=") || strings.Contains(attrs, "X-ASSET-LIST=") {
					return nil, errHLS
				}
			}
			if endpoint != "" {
				var err error
				line, err = rewriteHLSAttribute(line, attrs, endpoint, rewrite)
				if err != nil {
					return nil, err
				}
			}
		} else if line != "" && !strings.HasPrefix(line, "#") {
			endpoint := resource
			if variant {
				endpoint = manifest
				variant = false
			}
			var err error
			line, err = rewrite(line, endpoint)
			if err != nil {
				return nil, err
			}
		}
		if len(line)+out.Len()+1 > maxPlaylistBytes {
			return nil, errMediaTooLarge
		}
		out.WriteByte('\n')
		out.WriteString(line)
	}
	if variant {
		return nil, errHLS
	}
	return out.Bytes(), nil
}

func rewriteHLSAttribute(line, attrs, endpoint string, rewrite func(string, string) (string, error)) (string, error) {
	var start, length int
	var found bool
	for attrs != "" {
		name, value, ok := strings.Cut(attrs, "=")
		if !ok || strings.ContainsAny(name, ",\"") {
			return "", errHLS
		}
		value = strings.TrimLeft(value, " \t")
		quoted := strings.HasPrefix(value, `"`)
		var text string
		if quoted {
			text, attrs, ok = strings.Cut(value[1:], `"`)
			if !ok {
				return "", errHLS
			}
			attrs = strings.TrimLeft(attrs, " \t")
			if attrs != "" && attrs[0] != ',' {
				return "", errHLS
			}
			attrs = strings.TrimPrefix(attrs, ",")
		} else {
			_, attrs, _ = strings.Cut(value, ",")
		}
		if strings.TrimSpace(name) == "URI" {
			if !quoted || found {
				return "", errHLS
			}
			start, length = len(line)-len(value)+1, len(text)
			found = true
		}
	}
	if !found {
		return line, nil
	}
	uri, err := rewrite(line[start:start+length], endpoint)
	if err != nil {
		return "", err
	}
	return line[:start] + uri + line[start+length:], nil
}

type mediaDelivery struct {
	admitted       bool
	fallback       bool
	attempts       int
	upstreamStatus int
	bytes          int64
	result         string
}

func (d mediaDelivery) abortCode() string {
	switch d.result {
	case "upstream_read":
		return "MEDIA_UPSTREAM_READ"
	case "downstream_write":
		return "MEDIA_DOWNSTREAM_WRITE"
	case "oversize":
		return "MEDIA_OVERSIZE"
	}
	return ""
}

func startMediaDelivery(w http.ResponseWriter) *mediaDelivery {
	if rec, ok := w.(*statusRecorder); ok {
		rec.media = true
		return &rec.mediaDelivery
	}
	return &mediaDelivery{}
}
