package pv3

import (
	"encoding/binary"

	lz4 "github.com/pierrec/lz4/v4"
)

// SessionACK is the reply to a Hello, addressed to device id. It (re)establishes
// the session before any Frame is pushed. Its packet, decoded from the reply VSS
// sends a Joan 6, is a DataHeader (Type 1, ID 1, Length 8) and an 8-byte payload
// (u32 1, u32 0), sent compressed. See docs/pv3-frame-format.md.
func SessionACK(id UUID) []byte { return SessionACKFor(id, 1) }

// SessionACKFor is SessionACK answering the hello with packet ID helloID. The
// device matches a response to its packet by ID: a Joan 6 Pro keeps its
// connection open and numbers each heartbeat hello on from 1, and a hello whose
// response carries another ID times out ("Control packet timeout") and drops the
// connection. SessionACK keeps ID 1, what VSS sent the Joan 6.
func SessionACKFor(id UUID, helloID uint32) []byte {
	pkt := make([]byte, dataHeaderLen+8)
	copy(pkt[uuidOff:], id[:])
	binary.LittleEndian.PutUint32(pkt[typeOff:], 1)
	binary.LittleEndian.PutUint32(pkt[idOff:], helloID)
	binary.LittleEndian.PutUint32(pkt[lengthOff:], 8)
	binary.LittleEndian.PutUint32(pkt[dataHeaderLen:], 1)
	return compressedMessage(pkt)
}

// compressedMessage wraps a small packet the way VSS sends one, and the way the
// Joan 6 Pro sends its hello: an ImageHeader with no blocks (Options = the LZ4
// length, PayloadLength = the packet length), a 4-byte zero prefix, then the
// packet as one LZ4 block. unpack is its inverse.
func compressedMessage(pkt []byte) []byte {
	var c lz4.Compressor
	comp := make([]byte, lz4.CompressBlockBound(len(pkt)))
	n, err := c.CompressBlock(pkt, comp)
	if err != nil || n == 0 {
		comp = lz4Literals(pkt) // incompressible: the compressor declines
	} else {
		comp = comp[:n]
	}

	body := make([]byte, imageHeaderLen+4, imageHeaderLen+4+len(comp))
	binary.LittleEndian.PutUint32(body[8:], uint32(len(comp)))
	binary.LittleEndian.PutUint32(body[12:], uint32(len(pkt)))
	return withProtocolHeader(append(body, comp...))
}

// lz4Literals encodes src as a single literals-only LZ4 sequence: valid LZ4 that
// any decoder inflates back to src, for input the compressor will not shrink.
func lz4Literals(src []byte) []byte {
	n := len(src)
	if n < 15 {
		return append([]byte{byte(n) << 4}, src...)
	}
	out := []byte{0xF0}
	for r := n - 15; ; r -= 255 {
		if r < 255 {
			out = append(out, byte(r))
			break
		}
		out = append(out, 255)
	}
	return append(out, src...)
}
