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

// A clipped card with both a translation block and a long original must stop
// drawing at the content limit: no glyphs may reach the notice band or the
// footer, and the band must not sit on top of body text. This mirrors trace
// #NW9RWJDM (3194-character post with translation, card height 6000).
func TestClippedCardContentStopsAboveNoticeAndFooter(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	line := "这是一段很长的正文，用来把卡片推到高度上限。\n\n"
	translated := ""
	for len(translated) < 3000 {
		translated += line
	}
	original := ""
	for len(original) < 40000 {
		original += line
	}
	tweet := &model.Tweet{
		ID:          "1",
		Author:      model.Author{Name: "A", ScreenName: "a"},
		Translation: translated,
		Text:        original,
		CreatedAt:   "Mon Jan 02 15:04:05 +0000 2006",
	}
	data, err := r.Render(context.Background(), tweet, "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	height := img.Bounds().Dy()
	if height != maxCardHeight {
		t.Skipf("card not clipped (height %d)", height)
	}
	const (
		footerTop = maxCardHeight - 78
		bandTop   = footerTop - 92
	)
	isBG := func(x, y int) bool {
		r8, g8, b8, _ := img.At(x, y).RGBA()
		return r8 == 0 && g8 == 0 && b8 == 0
	}
	// The gap above the notice band must stay empty.
	for y := bandTop - 12; y < bandTop; y++ {
		for x := 0; x < width; x++ {
			if !isBG(x, y) {
				t.Fatalf("body content leaked into gap above notice at (%d,%d)", x, y)
			}
		}
	}
	// Rows just under the footer separator, before icons/text start, must be
	// empty: body content must not run through the footer.
	for y := footerTop + 4; y < footerTop+24; y++ {
		for x := 0; x < width; x++ {
			if !isBG(x, y) {
				t.Fatalf("body content leaked into footer at (%d,%d)", x, y)
			}
		}
	}
	// The top of the notice band is uniform background.
	for y := bandTop; y < bandTop+8; y++ {
		for x := 0; x < width; x++ {
			if !isBG(x, y) {
				t.Fatalf("notice band top is not clean at (%d,%d)", x, y)
			}
		}
	}
	// The band carries no gold "原文" label or other warm body text.
	noticeText, noticeBlue := false, false
	for y := bandTop; y < footerTop; y++ {
		for x := 0; x < width; x++ {
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r8, g8, b8 := int(r16>>8), int(g16>>8), int(b16>>8)
			if r8-b8 > 30 && g8-b8 > 20 && r8-g8 > 8 {
				t.Fatalf("gold/body text visible inside notice band at (%d,%d)", x, y)
			}
			if r8 > 150 && g8 > 150 && b8 > 150 {
				noticeText = true
			}
			if r8 < 80 && g8 > 110 && b8 > 180 {
				noticeBlue = true
			}
		}
	}
	if !noticeText {
		t.Fatal("clipped card notice text is missing")
	}
	if !noticeBlue {
		t.Fatal("clipped card notice accent line is missing")
	}
	// Footer metrics and timestamp are still drawn.
	footerInk := false
	for y := footerTop + 24; y < height-4; y++ {
		for x := 0; x < width; x++ {
			if !isBG(x, y) {
				footerInk = true
				break
			}
		}
		if footerInk {
			break
		}
	}
	if !footerInk {
		t.Fatal("footer metrics/timestamp are missing")
	}
}

// Non-clipped cards keep their natural height and still draw body and footer.
func TestShortCardKeepsNaturalLayout(t *testing.T) {
	medium, semibold := fontPaths(t)
	r := New(Config{FontFile: medium, SemiboldFile: semibold})
	if err := r.Ready(); err != nil {
		t.Skip(err)
	}
	tweet := &model.Tweet{
		ID:        "1",
		Author:    model.Author{Name: "A", ScreenName: "a"},
		Text:      "普通长度的推文正文，不应被截断。",
		CreatedAt: "Mon Jan 02 15:04:05 +0000 2006",
	}
	data, err := r.Render(context.Background(), tweet, "https://x.com/a/status/1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	height := img.Bounds().Dy()
	if height >= maxCardHeight {
		t.Fatalf("short card should not be clipped, height %d", height)
	}
	if height < 300 {
		t.Fatalf("short card height collapsed: %d", height)
	}
	// Body text exists in the body area and the footer is not empty.
	bodyInk, footerInk := false, false
	for y := 184; y < height-78; y++ {
		for x := 0; x < width; x++ {
			r16, g16, b16, _ := img.At(x, y).RGBA()
			if r16>>8 > 40 || g16>>8 > 40 || b16>>8 > 40 {
				bodyInk = true
				break
			}
		}
		if bodyInk {
			break
		}
	}
	for y := height - 78; y < height; y++ {
		for x := 0; x < width; x++ {
			r16, g16, b16, _ := img.At(x, y).RGBA()
			if r16>>8 > 40 || g16>>8 > 40 || b16>>8 > 40 {
				footerInk = true
				break
			}
		}
		if footerInk {
			break
		}
	}
	if !bodyInk || !footerInk {
		t.Fatalf("short card missing ink: body=%v footer=%v", bodyInk, footerInk)
	}
}
