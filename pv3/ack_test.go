package pv3

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"testing"

	lz4 "github.com/pierrec/lz4/v4"
)

// vssSessionACK is the Session ACK captured from VSS for the Joan 6 the protocol
// was reverse-engineered on — the bytes the shim sent before it built the ACK per
// device.
var vssSessionACK = mustDecodeHex(
	"03000000000000000100000040000000ee13318c" +
		"0000000000000000280000002c0000000000000000000000f00100000000" +
		"420028000d5137313734393410001301040010080d00b000000001000000" +
		"00000000")

// inflateACK unpacks a Session ACK to its packet, checking the outer header on
// the way.
func inflateACK(t *testing.T, msg []byte) []byte {
	t.Helper()
	body := msg[headerLen:]
	if got := binary.LittleEndian.Uint32(msg[12:]); int(got) != len(body) {
		t.Fatalf("Length = %d, body = %d", got, len(body))
	}
	if got, want := binary.LittleEndian.Uint32(msg[16:]), crc32.ChecksumIEEE(body); got != want {
		t.Fatalf("CRC = %08x, want %08x", got, want)
	}
	pkt, ok := unpack(msg[:headerLen], body)
	if !ok {
		t.Fatal("unpack failed")
	}
	return pkt
}

// The ACK the shim builds for the Joan 6 carries exactly the packet VSS sent it.
// The LZ4 bytes differ (a different compressor, the one every image block already
// uses), the inflated packet must not.
func TestSessionACKMatchesVSS(t *testing.T) {
	got := inflateACK(t, SessionACK(DefaultUUID))
	want := inflateACK(t, vssSessionACK)
	if !bytes.Equal(got, want) {
		t.Errorf("ACK packet:\n got  %x\n want %x", got, want)
	}
}

func TestSessionACKAddressesDevice(t *testing.T) {
	id := mustUUID("01020304-0506-0708-090a-0b0c00000000")
	pkt := inflateACK(t, SessionACK(id))
	if !bytes.Equal(pkt[uuidOff:uuidOff+16], id[:]) {
		t.Errorf("ACK UUID = %x, want %x", pkt[uuidOff:uuidOff+16], id[:])
	}
	want := inflateACK(t, SessionACK(DefaultUUID))
	copy(want[uuidOff:], id[:])
	if !bytes.Equal(pkt, want) {
		t.Errorf("ACK differs beyond the UUID:\n got  %x\n want %x", pkt, want)
	}
}

// A heartbeat hello's response echoes its ID; otherwise the bytes are
// SessionACK's.
func TestSessionACKForEchoesHelloID(t *testing.T) {
	id := mustUUID("01020304-0506-0708-090a-0b0c00000000")
	pkt := inflateACK(t, SessionACKFor(id, 2))
	if got := binary.LittleEndian.Uint32(pkt[idOff:]); got != 2 {
		t.Errorf("ACK ID = %d, want the hello's 2", got)
	}
	want := inflateACK(t, SessionACK(id))
	binary.LittleEndian.PutUint32(want[idOff:], 2)
	if !bytes.Equal(pkt, want) {
		t.Errorf("ACK differs beyond the ID:\n got  %x\n want %x", pkt, want)
	}
	if !bytes.Equal(SessionACK(id), SessionACKFor(id, 1)) {
		t.Error("SessionACK is not SessionACKFor ID 1")
	}
}

func TestLZ4LiteralsInflates(t *testing.T) {
	for _, n := range []int{0, 1, 14, 15, 16, 269, 270, 271, 600} {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(i*7 + 3)
		}
		dst := make([]byte, n)
		got, err := lz4.UncompressBlock(lz4Literals(src), dst)
		if err != nil || got != n || !bytes.Equal(dst, src) {
			t.Errorf("n=%d: inflated %d bytes, err %v, equal %v", n, got, err, bytes.Equal(dst, src))
		}
	}
}

func TestUUIDString(t *testing.T) {
	if got, want := DefaultUUID.String(), "42002800-0D51-3731-3734-393400000000"; got != want {
		t.Errorf("String = %s, want %s", got, want)
	}
}
