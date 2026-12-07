package pv3

import (
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"

	lz4 "github.com/pierrec/lz4/v4"
	// BMP is not an optional extra. The BYOS contract has /api/display return a
	// 1-bit BMP, because that is what the stock TRMNL firmware renders, so it is
	// the format a server is most likely to hand back. Terminus happens to serve
	// PNG, which is why the gap stayed hidden until the shim was pointed at a
	// different BYOS and every fetch failed with "image: unknown format" — a
	// message that names no format and so points nowhere near its own cause.
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
)

// VSS block layout. A region's packed pixels are split in two: the last
// preHdrRawSz bytes ride raw in the pre-header, the rest is LZ4-chunked into
// blockSz-byte dataBlocks. The pre-header fills exactly one chunk past its 4-byte
// prefix (56 preamble bytes + 24 RectangleHeader + 4720 pixels = 4800), so the
// split is the same for every panel. A full frame of either model's 388096-byte
// screen is 79 blocks × 4800 + 1 × 4176 + the 4720-byte tail.
const (
	blockSz     = 4800
	preHdrRawSz = 4720
)

// rect is a panel-space rectangle. Its region payload is w*h/2 packed bytes (the
// panel is 4-bit grayscale, 2 px/byte).
type rect struct{ x, y, w, h int }

func (r rect) payload() int { return r.w * r.h / 2 }

// fullScreen is the rectangle a full frame paints — the whole panel.
func (p Panel) fullScreen() rect { return rect{x: 0, y: 0, w: p.W, h: p.H} }

// preamble is the 60-byte pre-header preamble captured from a real VSS frame for
// a Joan 6: a 4-byte prefix, the DataHeader (priority, device UUID at bytes 8..24,
// the PacketImage type 5, a nonce ID, the length) and the image packet head, with
// a second nonce. Joan does NOT validate the nonces (verified on device).
// buildPreHeader rewrites the UUID and the two payload-size fields at bytes 32 and
// 52 per frame; the 24-byte RectangleHeader and the raw tail pixels follow it. See
// docs/pv3-frame-format.md.
var preamble = mustDecodeHex(
	"0000000000000000420028000d513731373439340000000005000000" +
		"b3f1a71a2cec050000000000b0e099a0010000000000000018ec0500" +
		"00000000")

// FrameID is the packet ID of every Frame, full or partial: the preamble's
// DataHeader ID. The device's image ACK carries it.
var FrameID = binary.LittleEndian.Uint32(preamble[4+idOff:])

// EncodeFrame builds a complete PV3 Frame painting the whole screen, addressed to
// device id, from a packed framebuffer (W*H/2 bytes, as returned by Pack). Packing
// is separate so a caller can pack once and diff the same framebuffer for a later
// EncodePartial. See docs/pv3-frame-format.md.
func (p Panel) EncodeFrame(packed []byte, id UUID) []byte {
	return encodeRegion(packed, p.fullScreen(), id)
}

// encodeRegion assembles a complete PV3 frame for device id painting data — the
// region's w*h/2 packed pixels — at panel rectangle r. The last preHdrRawSz bytes
// of data ride in the pre-header tail; the rest are LZ4-chunked into blocks. A full
// frame is encodeRegion(packed, fullScreen, id); a partial is
// encodeRegion(readRegion(packed, r), r, id). See docs/pv3-frame-format.md.
func encodeRegion(data []byte, r rect, id UUID) []byte {
	tail := data[len(data)-preHdrRawSz:]
	blocks, count := buildBlocks(data[:len(data)-preHdrRawSz])
	preHdr := buildPreHeader(r, tail, id)

	// ImageHeader: [Checksum, NrPrimitives, Options=len-4, PayloadLength, Reserved=1]
	var ih [20]byte
	binary.LittleEndian.PutUint32(ih[4:], uint32(count))
	binary.LittleEndian.PutUint32(ih[8:], uint32(len(preHdr)-4))
	binary.LittleEndian.PutUint32(ih[12:], blockSz)
	binary.LittleEndian.PutUint32(ih[16:], 1)

	// Body: ImageHeader + pre-header + blocks
	body := make([]byte, 0, 20+len(preHdr)+len(blocks))
	body = append(body, ih[:]...)
	body = append(body, preHdr...)
	body = append(body, blocks...)
	return withProtocolHeader(body)
}

// withProtocolHeader prepends the outer PV3 ProtocolHeader every shim→device
// message carries: [Version 3, Security 0, Compression 1 (LZ4), len(body),
// CRC32(body)].
func withProtocolHeader(body []byte) []byte {
	outer := make([]byte, headerLen, headerLen+len(body))
	binary.LittleEndian.PutUint32(outer[0:], 3)
	binary.LittleEndian.PutUint32(outer[8:], 1)
	binary.LittleEndian.PutUint32(outer[12:], uint32(len(body)))
	binary.LittleEndian.PutUint32(outer[16:], crc32.ChecksumIEEE(body))
	return append(outer, body...)
}

// buildPreHeader assembles the pre-header for rectangle r on device id: the
// 60-byte preamble (with the UUID and its two payload-size fields rewritten — the
// device validates the sizes), the 24-byte RectangleHeader, then the raw tail
// pixels. buildPreHeader(Joan6.fullScreen(), …, DefaultUUID) reproduces the
// captured full-frame header exactly.
func buildPreHeader(r rect, tail []byte, id UUID) []byte {
	p := append([]byte(nil), preamble...)
	copy(p[8:24], id[:])
	binary.LittleEndian.PutUint32(p[32:], uint32(r.payload()+44))
	binary.LittleEndian.PutUint32(p[52:], uint32(r.payload()+24))

	pre := make([]byte, 0, len(p)+24+len(tail))
	pre = append(pre, p...)
	pre = append(pre, rectHeader(r)...)
	pre = append(pre, tail...)
	return pre
}

// rectHeader is the 24-byte RectangleHeader for region r: ImageType=1 (Gray),
// Encoding=4 (4-bit), RectangleUpdateOptions=0x0102 (4-bit), PayloadLength=w*h/2.
// All little-endian.
func rectHeader(r rect) []byte {
	var rh [24]byte
	binary.LittleEndian.PutUint16(rh[0:], 1) // ImageType = Gray
	binary.LittleEndian.PutUint16(rh[4:], uint16(r.x))
	binary.LittleEndian.PutUint16(rh[6:], uint16(r.y))
	binary.LittleEndian.PutUint16(rh[8:], uint16(r.w))
	binary.LittleEndian.PutUint16(rh[10:], uint16(r.h))
	binary.LittleEndian.PutUint16(rh[12:], 0x0102) // RectangleUpdateOptions (4-bit)
	binary.LittleEndian.PutUint16(rh[16:], 4)      // Encoding = 4-bit
	binary.LittleEndian.PutUint32(rh[20:], uint32(r.payload()))
	return rh[:]
}

// buildBlocks LZ4-chunks data into blockSz-byte blocks (the last block smaller),
// returning the wire bytes and the block count for ImageHeader.NrPrimitives. Each
// block is a 24-byte header [BlockID:u32][BlockLast:u32][compSize:u32][rawSize:u32]
// [pad:8] then the LZ4 data, stored raw when incompressible. A full frame's
// blockTotal bytes chunk to numBlocks (79×blockSz + lastBlockSz).
func buildBlocks(data []byte) (out []byte, count int) {
	count = (len(data) + blockSz - 1) / blockSz
	var comp lz4.Compressor
	tmp := make([]byte, lz4.CompressBlockBound(blockSz))
	out = make([]byte, 0, len(data)/2+count*24)

	for i := 0; i < count; i++ {
		end := (i + 1) * blockSz
		if end > len(data) {
			end = len(data)
		}
		raw := data[i*blockSz : end]

		n, err := comp.CompressBlock(raw, tmp)
		compressed := raw // incompressible — store raw
		if err == nil && n != 0 {
			compressed = append([]byte(nil), tmp[:n]...)
		}

		var hdr [24]byte
		binary.LittleEndian.PutUint32(hdr[0:], uint32(i+1))
		binary.LittleEndian.PutUint32(hdr[4:], uint32(count))
		binary.LittleEndian.PutUint32(hdr[8:], uint32(len(compressed)))
		binary.LittleEndian.PutUint32(hdr[12:], uint32(len(raw)))
		out = append(out, hdr[:]...)
		out = append(out, compressed...)
	}
	return out, count
}

// Pack converts an image to the panel's packed 4-bit framebuffer (W*H/2 bytes):
// the panel's fixed rotation, a resize to W×H, and 2-px-per-byte gray4 packing with
// the ColStart scan shift. Callers that want partial updates keep the packed
// framebuffer of the last displayed image and pass successive ones to
// EncodePartial.
func (p Panel) Pack(src image.Image) []byte {
	return p.toPackedGray4(rotateImage(src, p.Rotation))
}

// rotateImage applies a clockwise rotation of 0, 90, 180, or 270 degrees.
// Must match the rotation configured in Joan Configurator to avoid cyclic shift artifacts.
func rotateImage(src image.Image, deg int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	switch ((deg % 360) + 360) % 360 {
	case 90:
		// CW 90°: new image is h×w; new(x,y) = orig(y, h-1-x)
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < w; y++ {
			for x := 0; x < h; x++ {
				dst.Set(x, y, src.At(b.Min.X+y, b.Min.Y+h-1-x))
			}
		}
		return dst
	case 180:
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(x, y, src.At(b.Min.X+w-1-x, b.Min.Y+h-1-y))
			}
		}
		return dst
	case 270:
		// CW 270° (= CCW 90°): new image is h×w; new(x,y) = orig(w-1-y, x)
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < w; y++ {
			for x := 0; x < h; x++ {
				dst.Set(x, y, src.At(b.Min.X+w-1-y, b.Min.Y+x))
			}
		}
		return dst
	default:
		return src
	}
}

// toPackedGray4 resizes src to W×H, converts to 4-bit grayscale, and packs 2
// pixels per byte (high nibble = left pixel unless LowNibbleLeft), W*H/2 bytes in all. The controller
// begins each row's scan at column ColStart (224 on the Joan 6), so packed byte 0
// of a row holds screen column ColStart, wrapping at the row's end: pre-shifting
// the source this way makes the image appear where it belongs.
func (p Panel) toPackedGray4(src image.Image) []byte {
	dst := image.NewNRGBA(image.Rect(0, 0, p.W, p.H))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)

	packed := make([]byte, p.W*p.H/2)
	i := 0
	for y := 0; y < p.H; y++ {
		for b := 0; b < p.W/2; b++ {
			g0 := to4bit(dst.NRGBAAt(p.source(b*2, y)))
			g1 := to4bit(dst.NRGBAAt(p.source(b*2+1, y)))
			if p.LowNibbleLeft {
				g0, g1 = g1, g0
			}
			packed[i] = (g0 << 4) | g1
			i++
		}
	}
	return packed
}

// source returns the image pixel that packed column c of packed row y shows: the
// column shifted by ColStart and wrapped at the row's end, from the next row when
// the panel carries its scan over (ScanCarry).
func (p Panel) source(c, y int) (int, int) {
	x := c + p.ColStart
	if x < p.W {
		return x, y
	}
	if p.ScanCarry {
		y = (y + 1) % p.H
	}
	return x - p.W, y
}

func to4bit(c color.NRGBA) uint8 {
	gray := color.GrayModel.Convert(c).(color.Gray)
	return uint8((uint16(gray.Y)*15 + 127) / 255)
}

func mustDecodeHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic("invalid pv3 hex constant: " + err.Error())
	}
	return b
}
