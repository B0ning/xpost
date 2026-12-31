package card

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/model"
)

type blockingTransport struct {
	calls atomic.Int32
}

func (b *blockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b.calls.Add(1)
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func readyRendererWithClient(t *testing.T, client *http.Client) *Renderer {
	t.Helper()
	medium, semibold := fontPaths(t)
	r := New(Config{
		FontFile:     medium,
		SemiboldFile: semibold,
		Client:       client,
		AllowedHosts: map[string]struct{}{"pbs.twimg.com": {}},
	})
	if err := r.Ready(); err != nil {
		t.Skipf("font asset not available: %v", err)
	}
	return r
}

func TestRenderWithOptionsDeadlineDuringMediaFetch(t *testing.T) {
	transport := &blockingTransport{}
	r := readyRendererWithClient(t, &http.Client{Transport: transport})
	tweet := &model.Tweet{
		ID: "1", URL: "https://x.com/alice/status/1", Text: "caption",
		Author: model.Author{Name: "Alice", ScreenName: "alice"},
		Media: []model.Media{{
			Type: "photo", URL: "https://pbs.twimg.com/media/slow.jpg", Width: 100, Height: 100,
		}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := r.RenderWithOptions(ctx, tweet, "", RenderOptions{Standalone: true})
	elapsed := time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline exceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("deadline not honored: %v", elapsed)
	}
	if transport.calls.Load() == 0 {
		t.Fatal("slow media fetch was not attempted")
	}
	for range cap(r.fetchSlots) {
		select {
		case r.fetchSlots <- struct{}{}:
		default:
			t.Fatal("fetch slot leaked after deadline")
		}
	}
	for range cap(r.fetchSlots) {
		<-r.fetchSlots
	}
	// The renderer must remain usable after a canceled card.
	data, err := r.RenderWithOptions(context.Background(), &model.Tweet{
		ID: "2", Text: "after timeout", Author: model.Author{Name: "Alice", ScreenName: "alice"},
	}, "", RenderOptions{})
	if err != nil || len(data) == 0 {
		t.Fatalf("render after timeout = %d bytes, err=%v", len(data), err)
	}
}

func TestRenderWithOptionsHonorsCanceledContext(t *testing.T) {
	r := cardRenderer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	if _, err := r.RenderWithOptions(ctx, testTweet(), "https://x.com/a/status/1", RenderOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("canceled render returned after %v", elapsed)
	}
}

func TestEncodeCardPNGChecksContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	if _, err := encodeCardPNG(ctx, img, 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
}

func TestRenderLinkPanelDeadlineDuringThumbnailFetch(t *testing.T) {
	transport := &blockingTransport{}
	r := readyRendererWithClient(t, &http.Client{Transport: transport})
	link := &model.LinkCard{
		URL: "https://example.com/post", Domain: "example.com", Title: "Example",
		Image: "https://pbs.twimg.com/media/panel.jpg",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := r.RenderLinkPanel(ctx, link, RenderOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("link panel deadline not honored: %v", elapsed)
	}
	if transport.calls.Load() == 0 {
		t.Fatal("slow panel thumbnail fetch was not attempted")
	}
	for range cap(r.fetchSlots) {
		select {
		case r.fetchSlots <- struct{}{}:
		default:
			t.Fatal("fetch slot leaked after link panel deadline")
		}
	}
}

func TestRenderLinkPanelNoMediaSkipsThumbnailFetch(t *testing.T) {
	transport := &blockingTransport{}
	r := readyRendererWithClient(t, &http.Client{Transport: transport})
	link := &model.LinkCard{
		URL: "https://example.com/post", Title: "Title", Description: "Description",
		Image: "https://pbs.twimg.com/media/panel.jpg",
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	imageBytes, err := r.RenderLinkPanel(ctx, link, RenderOptions{NoMedia: true})
	if err != nil {
		t.Fatal(err)
	}
	if transport.calls.Load() != 0 {
		t.Fatalf("no-media link panel fetched %d thumbnails", transport.calls.Load())
	}
	config, err := png.DecodeConfig(bytes.NewReader(imageBytes))
	if err != nil {
		t.Fatal(err)
	}
	if config.Width != LinkPanelWidth || config.Height != LinkPanelHeight {
		t.Fatalf("link panel size = %dx%d", config.Width, config.Height)
	}
}
