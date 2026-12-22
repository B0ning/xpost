package card

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"testing"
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
