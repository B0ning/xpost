package card

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"xpost/internal/imageutil"
)

func coverBombHeader(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8], ihdr[9] = 8, 2
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(ihdr)))
	chunk.WriteString("IHDR")
	chunk.Write(ihdr)
	_ = binary.Write(&chunk, binary.BigEndian, crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...)))
	buf.Write(chunk.Bytes())
	return buf.Bytes()
}

func TestCoverPNGRejectsPixelBombBeforeDecode(t *testing.T) {
	if _, err := CoverPNG(coverBombHeader(40_000, 40_000)); err == nil {
		t.Fatal("CoverPNG accepted a 40000x40000 pixel bomb")
	}
}

func TestCoverPNGHonorsAggregateBudgetAndReleases(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	tight := imageutil.NewBudget(71)
	if _, err := CoverPNGWithBudget(encoded.Bytes(), tight); !errors.Is(err, imageutil.ErrDecodeBudget) {
		t.Fatalf("cover under exhausted budget = %v, want ErrDecodeBudget", err)
	}
	if tight.Used() != 0 {
		t.Fatalf("rejected cover retained %d bytes", tight.Used())
	}
	budget := imageutil.NewBudget(72)
	if _, err := CoverPNGWithBudget(encoded.Bytes(), budget); err != nil {
		t.Fatalf("cover with exact aggregate budget: %v", err)
	}
	if budget.Used() != 0 {
		t.Fatalf("completed cover retained %d bytes", budget.Used())
	}
}

type solidTestImage struct {
	bounds image.Rectangle
	value  color.Color
}

func (i solidTestImage) ColorModel() color.Model { return color.NRGBAModel }
func (i solidTestImage) Bounds() image.Rectangle { return i.bounds }
func (i solidTestImage) At(int, int) color.Color { return i.value }

func TestCoverPNGMeasuredHeapPeakStaysWithinDecodeBudget(t *testing.T) {
	const (
		width           = 4096
		height          = 4096
		actualRGBABytes = int64(width) * int64(height) * 4
		budgetBytes     = actualRGBABytes * 3
	)
	var encoded bytes.Buffer
	synthetic := solidTestImage{bounds: image.Rect(0, 0, width, height), value: color.NRGBA{R: 20, G: 40, B: 60, A: 255}}
	if err := png.Encode(&encoded, synthetic); err != nil {
		t.Fatal(err)
	}
	budget := imageutil.NewBudget(budgetBytes)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Microsecond)
		defer ticker.Stop()
		sample := func() {
			var current runtime.MemStats
			runtime.ReadMemStats(&current)
			for old := peak.Load(); current.HeapAlloc > old && !peak.CompareAndSwap(old, current.HeapAlloc); old = peak.Load() {
			}
		}
		for {
			select {
			case <-ticker.C:
				sample()
			case <-stop:
				sample()
				return
			}
		}
	}()
	cover, err := CoverPNGWithBudget(encoded.Bytes(), budget)
	close(stop)
	<-done
	if err != nil || len(cover) == 0 {
		t.Fatalf("synthetic cover render: bytes=%d err=%v", len(cover), err)
	}
	peakDelta := peak.Load()
	if peakDelta >= before.HeapAlloc {
		peakDelta -= before.HeapAlloc
	} else {
		peakDelta = 0
	}
	if peakDelta < uint64(actualRGBABytes) || peakDelta > uint64(budgetBytes+(32<<20)) {
		t.Fatalf("measured heap peak delta = %d bytes, decoded source=%d, reserved budget=%d plus bounded overhead", peakDelta, actualRGBABytes, budgetBytes)
	}
	if budget.Used() != 0 {
		t.Fatalf("synthetic render retained %d budget bytes", budget.Used())
	}
	t.Logf("synthetic cover heap peak: %d bytes; aggregate decode reservation: %d bytes", peakDelta, budgetBytes)
}
