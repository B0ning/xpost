// Package imageutil centralizes image dimension limits so compressed
// decompression bombs are rejected from the header before a decoder allocates
// the full pixel buffer.
package imageutil

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
)

const (
	// MaxDimension bounds either image side. Long cards are tall, not wide.
	MaxDimension = 20_000
	// MaxPixels caps decoded pixel count (32 MP). At 4 bytes per RGBA pixel
	// this bounds one decode to roughly 128 MiB.
	MaxPixels = 32_000_000
)

var ErrTooLarge = errors.New("image dimensions exceed limits")

// CheckDimensions validates width/height before decoding pixels.
func CheckDimensions(width, height int) error {
	if width <= 0 || height <= 0 {
		return errors.New("image has empty dimensions")
	}
	if width > MaxDimension || height > MaxDimension || int64(width)*int64(height) > MaxPixels {
		return fmt.Errorf("%w: %dx%d", ErrTooLarge, width, height)
	}
	return nil
}

// DecodeConfig reads only the image header and applies the dimension policy.
func DecodeConfig(r io.Reader) (image.Config, string, error) {
	config, format, err := image.DecodeConfig(r)
	if err != nil {
		return image.Config{}, "", err
	}
	if err := CheckDimensions(config.Width, config.Height); err != nil {
		return image.Config{}, format, err
	}
	return config, format, nil
}

// CheckBytes is DecodeConfig over an in-memory byte slice.
func CheckBytes(data []byte) (image.Config, string, error) {
	return DecodeConfig(bytes.NewReader(data))
}
