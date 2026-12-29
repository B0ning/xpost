package card

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"os"
	"strings"
	"testing"

	"github.com/skip2/go-qrcode"

	"xpost/internal/model"
)

func TestSharedPresentation(t *testing.T) {
	data, err := os.ReadFile("../../../test/fixtures/presentation.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Post         model.Tweet
		ReadingOrder [2]string
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	post := &fixture.Post
	medium, semibold := fontPaths(t)
	renderer := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := renderer.Ready(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	node := flatten(post)[0]
	node.standalone = post.Standalone
	renderer.prepareNode(ctx, node, nil)
	if node.name != post.Author.Name || node.handle != "@"+post.Author.ScreenName {
		t.Fatalf("card author = %q %q", node.name, node.handle)
	}
	blocks := node.textBlocks()
	if len(blocks) != 2 || blocks[0].label != fixture.ReadingOrder[0] || blocks[1].label != fixture.ReadingOrder[1] ||
		strings.Join(lineTexts(blocks[0].lines), " ") != post.Translation || strings.Join(lineTexts(blocks[1].lines), " ") != post.Text {
		t.Fatalf("card must put its translated body before the source: %#v", blocks)
	}
	if len(node.media) != 0 || node.omitted != len(post.Media) || !strings.Contains(node.mediaHint(), "查看原帖") {
		t.Fatalf("overflow should refer to the source without drawing any photos; %d shown, %d omitted, %q", len(node.media), node.omitted, node.mediaHint())
	}

	data, err = renderer.RenderWithOptions(ctx, post, post.URL, RenderOptions{Standalone: post.Standalone})
	if err != nil {
		t.Fatal(err)
	}
	card, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	// Inspect the QR's logical modules in the finished PNG, not a golden image.
	// The archived path differs from the display handle, so re-synthesizing it
	// from the author would encode the wrong destination.
	code, err := qrcode.New(post.URL, qrcode.Medium)
	if err != nil {
		t.Fatal(err)
	}
	code.DisableBorder = true
	modules := code.Bitmap()
	step := float64(qrSize) / float64(len(modules))
	x := card.Bounds().Dx() - padding - qrSize
	for row, line := range modules {
		for col, want := range line {
			r, g, b, _ := card.At(x+int((float64(col)+0.5)*step), padding+int((float64(row)+0.5)*step)).RGBA()
			if light := r > 0x8000 && g > 0x8000 && b > 0x8000; light != want {
				t.Fatalf("card QR for %s differs at module %d,%d", post.URL, row, col)
			}
		}
	}
}
