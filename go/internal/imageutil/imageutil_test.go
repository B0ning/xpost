package imageutil

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image/png"
	"testing"
)

func pngHeader(width, height int) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(width))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(height))
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // truecolor
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(ihdr)))
	chunk.WriteString("IHDR")
	chunk.Write(ihdr)
	_ = binary.Write(&chunk, binary.BigEndian, crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...)))
	buf.Write(chunk.Bytes())
	return buf.Bytes()
}

func TestDecodeConfigRejectsBombBeforePixelDecode(t *testing.T) {
	if _, _, err := CheckBytes(pngHeader(40_000, 40_000)); err == nil {
		t.Fatal("40000x40000 header was accepted")
	}
	if _, _, err := CheckBytes(pngHeader(4000, 20_001)); err == nil {
		t.Fatal("dimension over MaxDimension was accepted")
	}
	if _, _, err := CheckBytes(pngHeader(4000, 8001)); err == nil {
		t.Fatal("pixel budget over MaxPixels was accepted")
	}
	ok := pngHeader(1080, 6000)
	config, format, err := CheckBytes(ok)
	if err != nil || format != "png" || config.Width != 1080 || config.Height != 6000 {
		t.Fatalf("normal header = %v %q %v", config, format, err)
	}
	_ = png.Encode // keep png decoder registered in this package test
}
