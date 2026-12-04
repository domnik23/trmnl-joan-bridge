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

// fullFrameBlocks is how many dataBlocks a full frame of either model's
// 388096-byte screen chunks into: 79 × 4800 + 1 × 4176, past the 4720-byte tail.
const fullFrameBlocks = 80

func TestEncodeFrameStructure(t *testing.T) {
	for _, p := range Panels {
		t.Run(p.Name, func(t *testing.T) { testEncodeFrameStructure(t, p) })
	}
}

func testEncodeFrameStructure(t *testing.T, p Panel) {
	packed := p.Pack(gradient(300, 200))
	if len(packed) != p.W*p.H/2 {
		t.Fatalf("packed = %d bytes, want %d", len(packed), p.W*p.H/2)
	}
	out := p.EncodeFrame(packed, DefaultUUID)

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
	if got := binary.LittleEndian.Uint32(body[4:]); got != fullFrameBlocks {
		t.Errorf("NrPrimitives = %d, want %d", got, fullFrameBlocks)
	}
	// Options = pre-header region length − 4 = (preamble + RectangleHeader + raw tail) − 4.
	wantOpts := uint32(len(preamble)+24+preHdrRawSz) - 4
	if got := binary.LittleEndian.Uint32(body[8:]); got != wantOpts {
		t.Errorf("Options = %d, want %d", got, wantOpts)
	}
	if got := binary.LittleEndian.Uint32(body[12:]); got != blockSz {
		t.Errorf("PayloadLength = %d, want %d", got, blockSz)
	}
	// The RectangleHeader paints the panel's whole native grid.
	rh := body[20+60:]
	if w, h := binary.LittleEndian.Uint16(rh[8:]), binary.LittleEndian.Uint16(rh[10:]); int(w) != p.W || int(h) != p.H {
		t.Errorf("rect = %dx%d, want %dx%d", w, h, p.W, p.H)
	}
}

// EncodeFrame is fully deterministic for identical input (no per-frame nonce).
func TestEncodeFrameDeterministic(t *testing.T) {
	img := gradient(64, 64)
	encode := func() []byte { return Joan6.EncodeFrame(Joan6.Pack(img), DefaultUUID) }
	if a, b := encode(), encode(); !bytes.Equal(a, b) {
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
	if got := buildPreHeader(Joan6.fullScreen(), nil, DefaultUUID); !bytes.Equal(got, golden) {
		t.Errorf("full-frame pre-header changed:\n got  %x\n want %x", got, golden)
	}
}

// A frame is addressed to the device it is for: the DataHeader UUID in the
// preamble is the one passed in, and nothing else in the header moves.
func TestPreHeaderCarriesDeviceUUID(t *testing.T) {
	id := mustUUID("01020304-0506-0708-090a-0b0c00000000")
	got := buildPreHeader(Joan6.fullScreen(), nil, id)
	want := buildPreHeader(Joan6.fullScreen(), nil, DefaultUUID)
	if !bytes.Equal(got[8:24], id[:]) {
		t.Errorf("preamble UUID = %x, want %x", got[8:24], id[:])
	}
	copy(want[8:24], id[:])
	if !bytes.Equal(got, want) {
		t.Errorf("pre-header differs beyond the UUID:\n got  %x\n want %x", got, want)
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
	raw := onebitBMP(Joan6.W, Joan6.H)

	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeConfig: %v (is the x/image/bmp import still there?)", err)
	}
	if format != "bmp" {
		t.Errorf("format = %q, want \"bmp\"", format)
	}
	if cfg.Width != Joan6.W || cfg.Height != Joan6.H {
		t.Errorf("size = %dx%d, want %dx%d", cfg.Width, cfg.Height, Joan6.W, Joan6.H)
	}

	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode: %v (is the x/image/bmp import still there?)", err)
	}
	if format != "bmp" {
		t.Errorf("format = %q, want \"bmp\"", format)
	}
	if got := img.Bounds(); got != image.Rect(0, 0, Joan6.W, Joan6.H) {
		t.Errorf("bounds = %v, want %v", got, image.Rect(0, 0, Joan6.W, Joan6.H))
	}
	// 0xaa is 10101010, so the first two pixels of a row differ. A decoder that
	// ignored the palette or the bit packing would return them equal.
	r0, _, _, _ := img.At(0, 0).RGBA()
	r1, _, _, _ := img.At(1, 0).RGBA()
	if r0 == r1 {
		t.Errorf("pixels (0,0) and (1,0) both %d; 1-bit rows not unpacked", r0)
	}

	// The whole point: a decoded BYOS image must go on to encode as a frame.
	if n := len(Joan6.EncodeFrame(Joan6.Pack(img), DefaultUUID)); n == 0 {
		t.Error("EncodeFrame returned nothing for a decoded 1-bit BMP")
	}
}

// Partial updates shift a region by ColStart/2 packed bytes, so an odd ColStart
// would put every partial one pixel off from the full frame.
func TestPanelColStartEven(t *testing.T) {
	for _, p := range Panels {
		if p.ColStart%2 != 0 {
			t.Errorf("%s: ColStart %d is odd", p.Name, p.ColStart)
		}
	}
}

// Every frame, full or partial, carries FrameID in its pre-header, the ID the
// device's image ACK names (captured from the Joan 6 Pro: 447214003).
func TestFramesCarryFrameID(t *testing.T) {
	if FrameID != 447214003 {
		t.Errorf("FrameID = %d, want 447214003", FrameID)
	}
	for _, r := range []rect{Joan6Pro.fullScreen(), {x: 8, y: 16, w: 64, h: 32}} {
		pre := buildPreHeader(r, nil, DefaultUUID)
		if got := binary.LittleEndian.Uint32(pre[4+idOff:]); got != FrameID {
			t.Errorf("rect %+v: packet ID = %d, want FrameID", r, got)
		}
	}
}
