package pv3

// maxPartialFraction is the largest dirty area (as a fraction of the framebuffer,
// over 10) still worth sending as a partial; above it a full frame is simpler and
// no larger.
const maxPartialFraction = 6

// EncodePartial builds a partial-update PV3 frame for device id that repaints only
// the bounding box of the bytes that changed between prev and next — both packed
// gray4 framebuffers (W*H/2 bytes) as produced by Pack. It is encodeRegion over the
// dirty rectangle: the same frame as EncodeFrame but with a sub-region
// RectangleHeader and only the region's pixels, which the device composites onto
// its current framebuffer with a flicker-free waveform.
//
// Returns ok=false — the caller falls back to EncodeFrame — when nothing changed,
// when the dirty box spans too much of the screen, or when the region is too small
// to fill the fixed tail. See docs/partial-updates.md.
//
// The region geometry is the Joan 6's. It does not model ScanCarry: screen
// columns left of ColStart would come out one row off. The Joan 6 Pro placed
// partials wrongly anyway, which is why it has FullFramesOnly.
func (p Panel) EncodePartial(prev, next []byte, id UUID) (frame []byte, ok bool) {
	r, ok := p.dirtyRect(prev, next)
	if !ok {
		return nil, false
	}
	return encodeRegion(p.readRegion(next, r), r, id), true
}

// rowBytes is one packed row's length (2 px/byte).
func (p Panel) rowBytes() int { return p.W / 2 }

// colShift is ColStart expressed in packed bytes: a region's panel column maps to
// a packed-framebuffer column shifted by this, wrapping at the row width — the
// inverse of the scan shift toPackedGray4 applies.
func (p Panel) colShift() int { return p.ColStart / 2 }

// dirtyRect returns the panel-space bounding box of the bytes that differ between
// prev and next, or ok=false when there is no change worth a partial (nothing
// changed, too large, or too small to fill the tail). A packed byte at index i
// sits at row i/rowBytes and packed column i%rowBytes; the panel byte-column is
// (packed column + colShift) mod rowBytes — undoing the scan shift.
func (p Panel) dirtyRect(prev, next []byte) (rect, bool) {
	fbSize := p.W * p.H / 2
	rowBytes, shift := p.rowBytes(), p.colShift()
	if len(prev) != fbSize || len(next) != fbSize {
		return rect{}, false
	}
	minRow, maxRow, minCol, maxCol := p.H, -1, rowBytes, -1
	for i := 0; i < fbSize; i++ {
		if prev[i] == next[i] {
			continue
		}
		row := i / rowBytes
		col := (i%rowBytes + shift) % rowBytes
		if row < minRow {
			minRow = row
		}
		if row > maxRow {
			maxRow = row
		}
		if col < minCol {
			minCol = col
		}
		if col > maxCol {
			maxCol = col
		}
	}
	if maxRow < 0 {
		return rect{}, false // nothing changed
	}
	r := rect{x: minCol * 2, y: minRow, w: (maxCol - minCol + 1) * 2, h: maxRow - minRow + 1}
	if n := r.payload(); n > fbSize*maxPartialFraction/10 || n <= preHdrRawSz {
		return rect{}, false
	}
	return r, true
}

// readRegion extracts rectangle r's packed pixels from a framebuffer, undoing the
// scan-start shift so region byte (row, cb) reads framebuffer[(y+row)*rowBytes +
// ((x/2 + cb − colShift) mod rowBytes)]. Returns r.payload() bytes, row-major with
// stride r.w/2.
func (p Panel) readRegion(packed []byte, r rect) []byte {
	rowBytes, shift := p.rowBytes(), p.colShift()
	wb, xb := r.w/2, r.x/2
	out := make([]byte, r.payload())
	for row := 0; row < r.h; row++ {
		base, dst := (r.y+row)*rowBytes, row*wb
		for cb := 0; cb < wb; cb++ {
			pc := (xb + cb - shift + rowBytes) % rowBytes
			out[dst+cb] = packed[base+pc]
		}
	}
	return out
}
