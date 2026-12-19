package card

import (
	"bytes"
	"context"
	"image/png"
	"testing"

	"xpost/internal/model"
)

// A card cut at maxCardHeight must carry a visible notice; before this it ended
// mid-sentence with no indication that content was dropped.
func TestClippedCardHasNotice(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	long := ""
	for len(long) < 40000 {
		long += "这是一段很长的正文，用来把卡片推到高度上限。\n\n"
	}
	tweet := &model.Tweet{ID: "1", Author: model.Author{Name: "A", ScreenName: "a"}, Text: long}
	data, err := r.Render(context.Background(), tweet, "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dy() != maxCardHeight {
		t.Skipf("card not clipped (height %d)", img.Bounds().Dy())
	}
	// The notice band sits just above the footer: look for the bright accent line.
	found := false
	for y := maxCardHeight - 170; y < maxCardHeight-78; y++ {
		for x := padding; x < width-padding; x++ {
			r0, g0, b0, _ := img.At(x, y).RGBA()
			if int(r0>>8) > 20 && int(b0>>8) > 180 && int(g0>>8) > 120 {
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		t.Fatal("clipped card has no notice")
	}
}
