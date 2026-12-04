package pv3

import (
	"encoding/binary"
	"fmt"
	"io"

	lz4 "github.com/pierrec/lz4/v4"
)

// maxMsgBody caps a PV3 message body length to guard against a desynced read
// allocating absurd amounts of memory. Joan's hello body is 436/512 bytes (about
// 600 compressed on the Joan 6 Pro) and its image ACK body is 44 bytes, so 4096 is
// a comfortable ceiling. maxPacket caps what a compressed body may inflate to.
const (
	maxMsgBody = 4096
	maxPacket  = 1 << 16
)

// Wire facts for framing and classification. The 20-byte outer header carries a
// compression flag at [8:12] and the little-endian body length at [12:16]; the
// body follows. The body is the packet, or for a compressed message an
// ImageHeader wrapping the packet's LZ4 (see unpack).
const (
	headerLen      = 20
	compressionOff = 8
	imageHeaderLen = 20

	// DataHeader, the first 36 bytes of every packet: Priority u32, UUID [16],
	// Type u32, ID u32, Length u32 (of what follows the header), Reserved u32.
	dataHeaderLen = 36
	uuidOff       = 4
	typeOff       = 20
	idOff         = 24
	lengthOff     = 28

	// Packet types (DataHeader.Type). See docs/packet-types.md.
	typeTouch = 6
	typeCBOR  = 12

	// Touch: coordinates at packet+48 / packet+52 (u16 LE), flipped 180° from
	// the displayed image on the Joan 6.
	touchXOff = 48
	touchYOff = 52

	// Hello telemetry: a list of [key:u32][value:u32] LE pairs right after the
	// DataHeader, terminated by 0xffffffff. Parsing starts at packet offset 0x34
	// (key 2), skipping keys 0 and 1. Parse by key, not fixed offset.
	helloKVStart       = 0x34
	helloKeyBatteryPct = 10 // value = battery charge percent (0..100)
	helloKeyRSSI       = 13 // value = |dBm| (signal is negative)
	helloKeyVoltage    = 34 // value = battery millivolts

	// Packet-length bands used to classify the remaining messages.
	imageAckMaxBody = 64  // image ACK packet is ~44 bytes
	helloMinBody    = 400 // hello packets are 436/512 bytes (748 on the Joan 6 Pro)
)

// Message is one thing Joan sends on its connection: exactly one of Hello,
// Touch, ImageAck, Request, or Unknown. A framing or I/O failure is an error, not
// a Message. The interface is sealed (isMessage is unexported) so callers can rely
// on a type switch covering every variant.
type Message interface{ isMessage() }

// Telemetry is the device-health reading carried in a Hello. RSSIMag is the
// magnitude; the real RSSI is negative (dBm). Plausibility (sane ranges) is the
// caller's concern — pv3 reports whatever it parsed.
type Telemetry struct {
	VoltageMv  int
	RSSIMag    int
	BatteryPct int
}

// Hello is Joan's status heartbeat (~every 3 min). UUID is the device's identity
// from the packet's DataHeader (zero if the packet carried none), ID its packet
// ID, which the response must echo (SessionACKFor). Telemetry is nil if the hello
// carried no recognised telemetry keys.
type Hello struct {
	UUID      UUID
	ID        uint32
	Telemetry *Telemetry
}

// Touch is a single screen-tap, carrying raw panel coordinates.
type Touch struct{ X, Y int }

// ImageAck is Joan's acknowledgement (a type-1 packet) of a packet the shim sent:
// ID is that packet's ID. For a Frame (ID FrameID) it means the device rendered
// it. A Joan 6 Pro also acknowledges each CBOR reply this way, with the reply's
// (= its request's) ID, before its app has read it.
type ImageAck struct{ ID uint32 }

// Unknown is a well-formed but unrecognised message. Len is the total length and
// Type the packet type (-1 if the packet could not be unpacked), for logging.
type Unknown struct{ Len, Type int }

func (Hello) isMessage()    {}
func (Touch) isMessage()    {}
func (ImageAck) isMessage() {}
func (Request) isMessage()  {}
func (Unknown) isMessage()  {}

// ReadMessage reads one complete length-prefixed PV3 message from r and
// classifies it. Reading whole messages (rather than "whatever is buffered")
// keeps us in sync with Joan. Deadlines are the caller's concern — set them on
// the underlying connection before calling.
func ReadMessage(r io.Reader) (Message, error) {
	h := make([]byte, headerLen)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, err
	}
	blen := binary.LittleEndian.Uint32(h[12:16])
	if blen > maxMsgBody {
		return nil, fmt.Errorf("implausible body length %d (out of sync)", blen)
	}
	body := make([]byte, blen)
	if blen > 0 {
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
	}
	total := headerLen + len(body)
	pkt, ok := unpack(h, body)
	if !ok {
		return Unknown{Len: total, Type: -1}, nil
	}
	return classify(pkt, total), nil
}

// unpack returns the packet a message carries. An uncompressed message's body is
// the packet. A compressed one (compression flag 1; the Joan 6 Pro sends its hello
// so) is laid out like compressedMessage writes it: an ImageHeader with no blocks
// whose Options is the LZ4 length and PayloadLength the packet length, a 4-byte
// prefix, then the LZ4 block. ok=false for any other layout or a corrupt block.
func unpack(h, body []byte) (pkt []byte, ok bool) {
	if binary.LittleEndian.Uint32(h[compressionOff:]) != 1 {
		return body, true
	}
	if len(body) < imageHeaderLen+4 {
		return nil, false
	}
	nprim := binary.LittleEndian.Uint32(body[4:])
	compLen := binary.LittleEndian.Uint32(body[8:])
	size := binary.LittleEndian.Uint32(body[12:])
	if nprim != 0 || int(compLen) != len(body)-imageHeaderLen-4 || size > maxPacket {
		return nil, false
	}
	pkt = make([]byte, size)
	n, err := lz4.UncompressBlock(body[imageHeaderLen+4:], pkt)
	if err != nil || n != int(size) {
		return nil, false
	}
	return pkt, true
}

// classify maps a packet to its Message type. Touch and Request are recognised
// by their DataHeader type; everything else falls into a packet-length band. The
// image ACK band is checked before the CBOR type: on the Joan 6 a small packet
// has always been an ImageAck, whatever its type (on the Joan 6 Pro it is type 1).
// total is the message's length on the wire, for logging.
func classify(pkt []byte, total int) Message {
	switch {
	case packetType(pkt) == typeTouch && len(pkt) >= touchYOff+2:
		return Touch{
			X: int(binary.LittleEndian.Uint16(pkt[touchXOff:])),
			Y: int(binary.LittleEndian.Uint16(pkt[touchYOff:])),
		}
	case len(pkt) <= imageAckMaxBody:
		var ack ImageAck
		if len(pkt) >= dataHeaderLen {
			ack.ID = binary.LittleEndian.Uint32(pkt[idOff:])
		}
		return ack
	case packetType(pkt) == typeCBOR:
		return parseRequest(pkt, total)
	case len(pkt) >= helloMinBody:
		var id UUID
		copy(id[:], pkt[uuidOff:])
		return Hello{UUID: id, ID: binary.LittleEndian.Uint32(pkt[idOff:]), Telemetry: parseTelemetry(pkt)}
	default:
		return Unknown{Len: total, Type: packetType(pkt)}
	}
}

// packetType is the packet's DataHeader type, or -1 if it is too short to have one.
func packetType(pkt []byte) int {
	if len(pkt) < dataHeaderLen {
		return -1
	}
	return int(binary.LittleEndian.Uint32(pkt[typeOff:]))
}

// parseTelemetry walks the hello key-value list and returns the battery/RSSI/
// charge readings, or nil if any of the three keys is absent. No range check —
// plausibility belongs with the caller that forwards to TRMNL.
func parseTelemetry(pkt []byte) *Telemetry {
	var v, r, p uint32
	var haveV, haveR, haveP bool
	for off := helloKVStart; off+8 <= len(pkt); off += 8 {
		key := binary.LittleEndian.Uint32(pkt[off:])
		if key == 0xffffffff || key > 0x200 {
			break // end-of-list sentinel, or left the key-value region
		}
		val := binary.LittleEndian.Uint32(pkt[off+4:])
		switch key {
		case helloKeyVoltage:
			v, haveV = val, true
		case helloKeyRSSI:
			r, haveR = val, true
		case helloKeyBatteryPct:
			p, haveP = val, true
		}
	}
	if !haveV || !haveR || !haveP {
		return nil
	}
	return &Telemetry{VoltageMv: int(v), RSSIMag: int(r), BatteryPct: int(p)}
}
