package pv3

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"testing"
)

func gradient(w, h int) image.Image {
	img := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetGray(x, y, color.Gray{Y: uint8((x + y) % 256)})
		}
	}
	return img
}

func TestEncodeFrameStructure(t *testing.T) {
	out := EncodeFrame(gradient(300, 200))

	if len(out) < headerLen+20+len(preamble)+24 {
		t.Fatalf("frame too short: %d", len(out))
	}
	// Outer ProtocolHeader: [Version=3, Security=0, Compression=1, Length, CRC32].
	if got := binary.LittleEndian.Uint32(out[0:]); got != 3 {
		t.Errorf("Version = %d, want 3", got)
	}
	body := out[headerLen:]
	if got := binary.LittleEndian.Uint32(out[12:16]); int(got) != len(body) {
		t.Errorf("Length = %d, actual body = %d", got, len(body))
	}
	if got, want := binary.LittleEndian.Uint32(out[16:]), crc32.ChecksumIEEE(body); got != want {
		t.Errorf("Checksum = %08x, want %08x", got, want)
	}
	// ImageHeader: [Checksum, NrPrimitives, Options, PayloadLength, Reserved].
	if got := binary.LittleEndian.Uint32(body[4:]); got != numBlocks {
		t.Errorf("NrPrimitives = %d, want %d", got, numBlocks)
	}
	// Options = pre-header region length − 4 = (preamble + RectangleHeader + raw tail) − 4.
	wantOpts := uint32(len(preamble)+24+preHdrRawSz) - 4
	if got := binary.LittleEndian.Uint32(body[8:]); got != wantOpts {
		t.Errorf("Options = %d, want %d", got, wantOpts)
	}
	if got := binary.LittleEndian.Uint32(body[12:]); got != blockSz {
		t.Errorf("PayloadLength = %d, want %d", got, blockSz)
	}
}

// EncodeFrame is fully deterministic for identical input (no per-frame nonce).
func TestEncodeFrameDeterministic(t *testing.T) {
	img := gradient(64, 64)
	if a, b := EncodeFrame(img), EncodeFrame(img); !bytes.Equal(a, b) {
		t.Error("EncodeFrame not deterministic for identical input")
	}
}

// The full-frame pre-header (preamble + RectangleHeader) built by buildPreHeader
// must stay byte-identical to the 84-byte header captured from a real VSS frame —
// the device validates the size fields, and the rest is device-specific. Guards
// the region-encoder refactor against drifting the on-the-wire full frame.
func TestFullFramePreHeaderGolden(t *testing.T) {
	golden := mustDecodeHex(
		"0000000000000000420028000d513731373439340000000005000000" +
			"b3f1a71a2cec050000000000b0e099a0010000000000000018ec0500" +
			"00000000010000000000000000" +
			"04f602020100000400000000ec0500")
	if got := buildPreHeader(fullScreen, nil); !bytes.Equal(got, golden) {
		t.Errorf("full-frame pre-header changed:\n got  %x\n want %x", got, golden)
	}
}

// onebitBMP builds a valid 1-bit BMP, the shape a BYOS server returns from
// /api/display and the stock firmware renders. Hand-built rather than produced
// with x/image/bmp's encoder, because that encoder only writes 8- and 24-bit
// images and so cannot produce the case this is guarding.
func onebitBMP(w, h int) []byte {
	const fileHdr, infoHdr, palette = 14, 40, 2 * 4
	offset := fileHdr + infoHdr + palette
	rowSz := ((w + 31) / 32) * 4 // rows are padded to 4 bytes
	out := make([]byte, offset+rowSz*h)

	copy(out, "BM")
	binary.LittleEndian.PutUint32(out[2:], uint32(len(out)))
	binary.LittleEndian.PutUint32(out[10:], uint32(offset))

	binary.LittleEndian.PutUint32(out[14:], infoHdr)
	binary.LittleEndian.PutUint32(out[18:], uint32(w))
	binary.LittleEndian.PutUint32(out[22:], uint32(h)) // positive: bottom-up
	binary.LittleEndian.PutUint16(out[26:], 1)         // planes
	binary.LittleEndian.PutUint16(out[28:], 1)         // bits per pixel
	binary.LittleEndian.PutUint32(out[34:], uint32(rowSz*h))
	binary.LittleEndian.PutUint32(out[46:], 2) // colours used

	// Palette: index 0 black, index 1 white, each BGRA.
	copy(out[54:], []byte{0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0x00})

	// Alternating bits on the leftmost byte of every row, so a decoder that
	// returned a blank image would not pass.
	for y := 0; y < h; y++ {
		out[offset+y*rowSz] = 0xaa
	}
	return out
}

// TestDecodesOneBitBMP guards the blank import of x/image/bmp in encode.go.
// Without it image.Decode reports "unknown format" for every image a BYOS
// server serves, and the shim never renders anything.
func TestDecodesOneBitBMP(t *testing.T) {
	raw := onebitBMP(PanelW, PanelH)

	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeConfig: %v (is the x/image/bmp import still there?)", err)
	}
	if format != "bmp" {
		t.Errorf("format = %q, want \"bmp\"", format)
	}
	if cfg.Width != PanelW || cfg.Height != PanelH {
		t.Errorf("size = %dx%d, want %dx%d", cfg.Width, cfg.Height, PanelW, PanelH)
	}

	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode: %v (is the x/image/bmp import still there?)", err)
	}
	if format != "bmp" {
		t.Errorf("format = %q, want \"bmp\"", format)
	}
	if got := img.Bounds(); got != image.Rect(0, 0, PanelW, PanelH) {
		t.Errorf("bounds = %v, want %v", got, image.Rect(0, 0, PanelW, PanelH))
	}
	// 0xaa is 10101010, so the first two pixels of a row differ. A decoder that
	// ignored the palette or the bit packing would return them equal.
	r0, _, _, _ := img.At(0, 0).RGBA()
	r1, _, _, _ := img.At(1, 0).RGBA()
	if r0 == r1 {
		t.Errorf("pixels (0,0) and (1,0) both %d; 1-bit rows not unpacked", r0)
	}

	// The whole point: a decoded BYOS image must go on to encode as a frame.
	if n := len(EncodeFrame(img)); n == 0 {
		t.Error("EncodeFrame returned nothing for a decoded 1-bit BMP")
	}
}
