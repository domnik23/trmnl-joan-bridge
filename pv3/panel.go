// Package pv3 reimplements the device-facing side of the Visionect PV3 wire
// protocol for Joan e-ink panels: decoding the messages a panel sends
// (ReadMessage) and encoding the frames it renders (Panel.EncodeFrame), plus the
// Session ACK. Every byte offset and block-layout fact lives behind this
// package's interface — callers deal in typed Messages and []byte frames, never
// in offsets.
package pv3

import (
	"encoding/hex"
	"strings"
)

// Panel is one Joan model's display: the facts that decide how an image becomes
// that model's packed framebuffer. The frame format around the pixels is the
// same for every model.
type Panel struct {
	Name string
	// W and H are the native pixel grid, as the device reports it in its hello
	// (keys 38 and 39). Callers also report them to TRMNL as Width/Height.
	W, H int
	// Rotation is the clockwise rotation, in degrees, applied to the source image
	// before packing, matching how the panel is mounted and scanned.
	Rotation int
	// ColStart is the controller's column scan start in pixels: packed byte 0 of
	// each row maps to this screen column. See toPackedGray4. It must be even:
	// partial updates shift by whole packed bytes (ColStart/2).
	ColStart int
	// LowNibbleLeft packs the left pixel of each byte into the low nibble. The
	// Joan 6 takes it in the high nibble; on the Joan 6 Pro that order swaps every
	// pixel pair, which saws diagonal edges and splits thin strokes.
	LowNibbleLeft bool
	// ScanCarry takes the columns the ColStart shift wraps around (screen columns
	// 0..ColStart-1) from the next source row. The Joan 6 Pro scans its
	// framebuffer as one run, so the wrapped part of packed row y shows on screen
	// row y+1; without the carry those columns sit one pixel low.
	ScanCarry bool
	// FullFramesOnly sends every new image as a full frame. Partial-update
	// geometry is confirmed on the Joan 6 only; on the Joan 6 Pro partials landed
	// in the wrong place (rows shifted with wrap-around, stale fragments).
	FullFramesOnly bool
}

var (
	// Joan6 is the 1024×758 landscape panel the protocol was reverse-engineered on.
	Joan6 = Panel{Name: "joan6", W: 1024, H: 758, Rotation: 180, ColStart: 224}

	// Joan6Pro is provisional. Its geometry is what the device reports in its
	// own hello (758×1024, portrait). A frame pushed with Rotation 0 shows
	// upright, with the device standing portrait. ColStart is measured from a
	// video of a frame pushed with ColStart 0, whose content showed shifted
	// 339±5 px to the right with wrap-around; 340 is the nearest even value and
	// not yet confirmed on the panel. LowNibbleLeft and ScanCarry come from a
	// photo of a rendered screen: sawtoothed edges with a 2 px period, and a
	// horizontal line stepping one pixel at column 340. See docs/joan-6-pro.md.
	Joan6Pro = Panel{
		Name: "joan6pro", W: 758, H: 1024, Rotation: 0, ColStart: 340,
		LowNibbleLeft: true, ScanCarry: true, FullFramesOnly: true,
	}
)

// Panels lists the known models, the default first.
var Panels = []Panel{Joan6, Joan6Pro}

// PanelByName returns the model called name (as in Panel.Name).
func PanelByName(name string) (Panel, bool) {
	for _, p := range Panels {
		if p.Name == name {
			return p, true
		}
	}
	return Panel{}, false
}

// UUID is a device's 16-byte identity, as carried in every PV3 packet's
// DataHeader. Every frame and Session ACK is addressed to one.
type UUID [16]byte

// DefaultUUID is the Joan 6 the protocol was captured from. A connection uses it
// until the device's hello names its own UUID.
var DefaultUUID = mustUUID("42002800-0d51-3731-3734-393400000000")

// String formats u the way Visionect tools show it, e.g.
// 42002800-0D51-3731-3734-393400000000.
func (u UUID) String() string {
	h := strings.ToUpper(hex.EncodeToString(u[:]))
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// IsZero reports whether u is unset.
func (u UUID) IsZero() bool { return u == UUID{} }

func mustUUID(s string) UUID {
	return UUID(mustDecodeHex(strings.ReplaceAll(s, "-", "")))
}
