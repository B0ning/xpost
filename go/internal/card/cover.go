package card

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"math"

	"github.com/fogleman/gg"
	xdraw "golang.org/x/image/draw"

	"xpost/internal/imageutil"
)

// CoverPNG crops the top 1080x566 area of a card and fades its bottom edge
// into the card background. Telegram uses it as the inline thumbnail.
func CoverPNG(data []byte) ([]byte, error) {
	return CoverPNGWithBudget(data, nil)
}

func CoverPNGWithBudget(data []byte, budget *imageutil.Budget) ([]byte, error) {
	config, _, err := imageutil.CheckBytes(data)
	if err != nil {
		return nil, fmt.Errorf("decode card: %w", err)
	}
	// Cover resampling can retain multiple RGBA surfaces and scratch rows.
	pixels := int64(config.Width) * int64(config.Height)
	reserve, err := budget.Reserve(context.Background(), pixels*3)
	if err != nil {
		return nil, fmt.Errorf("decode card: %w", err)
	}
	defer reserve()
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode card: %w", err)
	}
	bounds := src.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return nil, fmt.Errorf("empty card image")
	}
	cropH := int(math.Round(float64(bounds.Dx()) * 566 / 1080))
	if cropH > bounds.Dy() {
		cropH = bounds.Dy()
	}
	if cropH < 1 {
		cropH = 1
	}
	height := int(math.Round(1080 * float64(cropH) / float64(bounds.Dx())))
	if height < 1 {
		height = 1
	}
	source := image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Min.Y+cropH)
	dst := image.NewRGBA(image.Rect(0, 0, 1080, height))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, source, xdraw.Over, nil)
	dc := gg.NewContextForRGBA(dst)
	fadeH := 90
	if fadeH > height/3 {
		fadeH = height / 3
	}
	if fadeH > 0 {
		gradient := gg.NewLinearGradient(0, float64(height-fadeH), 0, float64(height))
		gradient.AddColorStop(0, color.RGBA{R: bgColor.R, G: bgColor.G, B: bgColor.B, A: 0})
		gradient.AddColorStop(1, bgColor)
		dc.SetFillStyle(gradient)
		dc.DrawRectangle(0, float64(height-fadeH), 1080, float64(fadeH))
		dc.Fill()
	}
	var out bytes.Buffer
	if err := png.Encode(&out, dc.Image()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
