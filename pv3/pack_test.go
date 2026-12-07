package pv3

import (
	"image"
	"image/color"
	"math/rand"
	"testing"
)

// grayImage returns a w×h image of random 4-bit grays (multiples of 17), so the
// packed nibbles are exact and every pixel is distinguishable from its neighbours.
func grayImage(w, h int, seed int64) *image.NRGBA {
	rng := rand.New(rand.NewSource(seed))
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := uint8(rng.Intn(16) * 17)
			img.SetNRGBA(x, y, color.NRGBA{v, v, v, 255})
		}
	}
	return img
}

// nibble reads packed pixel c of packed row y the way panel p's controller does.
func nibble(p Panel, packed []byte, c, y int) uint8 {
	b := packed[y*p.W/2+c/2]
	left := c%2 == 0
	if left != p.LowNibbleLeft {
		return b >> 4
	}
	return b & 0x0F
}

// screen models what panel p shows for a packed framebuffer: each screen row is
// scanned from packed column 0 at screen column ColStart. Without ScanCarry the
// scan wraps within the row; with it the framebuffer is one run, so the wrapped
// screen columns come from the previous packed row.
func screen(p Panel, packed []byte) [][]uint8 {
	out := make([][]uint8, p.H)
	for y := range out {
		out[y] = make([]uint8, p.W)
		for x := 0; x < p.W; x++ {
			c, row := x-p.ColStart, y
			if c < 0 {
				c += p.W
				if p.ScanCarry {
					row = (y - 1 + p.H) % p.H
				}
			}
			out[y][x] = nibble(p, packed, c, row)
		}
	}
	return out
}

func TestPackShowsSourceOnScreen(t *testing.T) {
	for _, p := range Panels {
		t.Run(p.Name, func(t *testing.T) {
			src := grayImage(p.W, p.H, 1)
			if p.Rotation == 90 || p.Rotation == 270 {
				src = grayImage(p.H, p.W, 1)
			}
			want := rotateImage(src, p.Rotation)
			shown := screen(p, p.Pack(src))

			for y := 0; y < p.H; y++ {
				for x := 0; x < p.W; x++ {
					if got, exp := shown[y][x], want.(*image.NRGBA).NRGBAAt(x, y).R/17; got != exp {
						t.Fatalf("screen (%d,%d) = %d, want %d", x, y, got, exp)
					}
				}
			}
		})
	}
}

func TestJoan6PackingUnchanged(t *testing.T) {
	p := Joan6
	if p.LowNibbleLeft || p.ScanCarry {
		t.Fatal("Joan 6 packing must keep high-nibble-left, per-row wrap")
	}
}

func TestJoan6ProNibbleOrder(t *testing.T) {
	p := Joan6Pro
	img := image.NewNRGBA(image.Rect(0, 0, p.W, p.H))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	img.SetNRGBA(p.ColStart, 0, color.NRGBA{0, 0, 0, 255}) // packed column 0 of row 0

	if got := p.Pack(img)[0]; got != 0xF0 {
		t.Fatalf("packed[0] = %#02x, want 0xf0 (left pixel black in the low nibble)", got)
	}
}

func TestJoan6ProScanCarry(t *testing.T) {
	p := Joan6Pro
	img := image.NewNRGBA(image.Rect(0, 0, p.W, p.H))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	img.SetNRGBA(0, 1, color.NRGBA{0, 0, 0, 255}) // screen column 0, row 1

	packed := p.Pack(img)
	c := p.W - p.ColStart // packed column that wraps to screen column 0
	if got := nibble(p, packed, c, 0); got != 0 {
		t.Fatalf("packed row 0, column %d = %d, want 0: wrapped columns carry the next row", c, got)
	}
	if got := nibble(p, packed, c, 1); got != 15 {
		t.Fatalf("packed row 1, column %d = %d, want 15", c, got)
	}
}

func TestFullFramesOnly(t *testing.T) {
	if Joan6.FullFramesOnly {
		t.Error("Joan 6 must keep partial updates")
	}
	if !Joan6Pro.FullFramesOnly {
		t.Error("Joan 6 Pro must send full frames only until partials are confirmed")
	}
}
