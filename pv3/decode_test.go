package pv3

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

// frame wraps a body in a 20-byte PV3 header with the body length at [12:16].
func frame(body []byte) []byte {
	h := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(h[12:16], uint32(len(body)))
	return append(h, body...)
}

// helloBody builds a hello-sized body carrying the three telemetry keys.
func helloBody(v, r, p uint32) []byte {
	body := make([]byte, 436)
	off := helloKVStart
	put := func(k, val uint32) {
		binary.LittleEndian.PutUint32(body[off:], k)
		binary.LittleEndian.PutUint32(body[off+4:], val)
		off += 8
	}
	put(helloKeyBatteryPct, p)
	put(helloKeyRSSI, r)
	put(helloKeyVoltage, v)
	binary.LittleEndian.PutUint32(body[off:], 0xffffffff)
	return body
}

func touchBody(x, y uint16) []byte {
	body := make([]byte, 56)
	binary.LittleEndian.PutUint32(body[typeOff:], typeTouch)
	binary.LittleEndian.PutUint16(body[touchXOff:], x)
	binary.LittleEndian.PutUint16(body[touchYOff:], y)
	return body
}

func TestReadMessageHello(t *testing.T) {
	m, err := ReadMessage(bytes.NewReader(frame(helloBody(3676, 54, 20))))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	h, ok := m.(Hello)
	if !ok {
		t.Fatalf("got %T, want Hello", m)
	}
	if h.Telemetry == nil {
		t.Fatal("Telemetry nil, want parsed")
	}
	if got := *h.Telemetry; got.VoltageMv != 3676 || got.RSSIMag != 54 || got.BatteryPct != 20 {
		t.Errorf("telemetry = %+v, want {3676 54 20}", got)
	}
}

func TestReadMessageHelloNoTelemetry(t *testing.T) {
	body := make([]byte, 436) // hello-sized, but sentinel before any key
	binary.LittleEndian.PutUint32(body[helloKVStart:], 0xffffffff)
	m, err := ReadMessage(bytes.NewReader(frame(body)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	h, ok := m.(Hello)
	if !ok {
		t.Fatalf("got %T, want Hello", m)
	}
	if h.Telemetry != nil {
		t.Errorf("Telemetry = %+v, want nil", *h.Telemetry)
	}
}

func TestReadMessageTouch(t *testing.T) {
	m, err := ReadMessage(bytes.NewReader(frame(touchBody(970, 770))))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	tm, ok := m.(Touch)
	if !ok {
		t.Fatalf("got %T, want Touch", m)
	}
	if tm.X != 970 || tm.Y != 770 {
		t.Errorf("touch = %+v, want {970 770}", tm)
	}
}

func TestReadMessageImageAck(t *testing.T) {
	m, err := ReadMessage(bytes.NewReader(frame(make([]byte, 44))))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if _, ok := m.(ImageAck); !ok {
		t.Fatalf("got %T, want ImageAck", m)
	}
}

// An ACK names the packet it acknowledges: the Joan 6 Pro ACKs a frame with
// FrameID and each CBOR reply with the reply's ID (a type-1 packet, 44 bytes).
func TestReadMessageImageAckCarriesID(t *testing.T) {
	for _, id := range []uint32{FrameID, 4} {
		body := make([]byte, 44)
		binary.LittleEndian.PutUint32(body[typeOff:], 1)
		binary.LittleEndian.PutUint32(body[idOff:], id)
		binary.LittleEndian.PutUint32(body[lengthOff:], 8)
		binary.LittleEndian.PutUint32(body[dataHeaderLen:], 1)
		m, err := ReadMessage(bytes.NewReader(frame(body)))
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		if got, ok := m.(ImageAck); !ok || got.ID != id {
			t.Errorf("got %#v, want ImageAck{ID: %d}", m, id)
		}
	}
}

func TestReadMessageUnknown(t *testing.T) {
	m, err := ReadMessage(bytes.NewReader(frame(make([]byte, 100))))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	u, ok := m.(Unknown)
	if !ok {
		t.Fatalf("got %T, want Unknown", m)
	}
	if u.Len != headerLen+100 {
		t.Errorf("Unknown.Len = %d, want %d", u.Len, headerLen+100)
	}
	if u.Type != 0 {
		t.Errorf("Unknown.Type = %d, want 0", u.Type)
	}
}

// readFixture decodes a hex fixture from testdata (whitespace ignored).
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	b, err := hex.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A real Joan 6 Pro hello, captured off the wire, sent LZ4-compressed. Only its
// UUID bytes 2..10, the outer header's device word and the values of the unknown
// keys 91, 92, 102 and 103 (they may hold a MAC address) were replaced, all of
// them LZ4 literals; the other UUID bytes stay because later LZ4 matches copy
// them. It must decode to the same
// Hello an uncompressed Joan 6 hello does: the device UUID from the DataHeader and
// the telemetry from the key-value list.
func TestReadMessageCompressedHelloJoan6Pro(t *testing.T) {
	m, err := ReadMessage(bytes.NewReader(readFixture(t, "joan6pro-hello.hex")))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	h, ok := m.(Hello)
	if !ok {
		t.Fatalf("got %T, want Hello", m)
	}
	if got, want := h.UUID.String(), "1A000102-0304-0506-0708-093700000000"; got != want {
		t.Errorf("UUID = %s, want %s", got, want)
	}
	if h.ID != 1 {
		t.Errorf("ID = %d, want 1 (the first hello of a connection)", h.ID)
	}
	if h.Telemetry == nil {
		t.Fatal("Telemetry nil, want parsed")
	}
	if got := *h.Telemetry; got.VoltageMv != 3940 || got.RSSIMag != 64 || got.BatteryPct != 78 {
		t.Errorf("telemetry = %+v, want {3940 64 78}", got)
	}
}

// The Joan app's CBOR packets (type 12) are Requests, not hellos, even though
// they are hello-sized.
func TestReadMessageRequest(t *testing.T) {
	body := make([]byte, 655)
	binary.LittleEndian.PutUint32(body[typeOff:], typeCBOR)
	m, err := ReadMessage(bytes.NewReader(frame(body)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	r, ok := m.(Request)
	if !ok {
		t.Fatalf("got %T, want Request", m)
	}
	if r.Len != headerLen+655 {
		t.Errorf("Request.Len = %d, want %d", r.Len, headerLen+655)
	}
}

// A compressed message whose layout unpack does not know is Unknown with type -1,
// not an error: the framing is intact, so the session goes on.
func TestReadMessageUnsupportedCompression(t *testing.T) {
	body := make([]byte, 100)
	binary.LittleEndian.PutUint32(body[4:], 3) // NrPrimitives: blocks, which unpack does not handle
	msg := frame(body)
	binary.LittleEndian.PutUint32(msg[compressionOff:], 1)
	m, err := ReadMessage(bytes.NewReader(msg))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if u, ok := m.(Unknown); !ok || u.Type != -1 {
		t.Fatalf("got %#v, want Unknown with Type -1", m)
	}
}

func TestReadMessageDesync(t *testing.T) {
	h := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(h[12:16], maxMsgBody+1)
	if _, err := ReadMessage(bytes.NewReader(h)); err == nil {
		t.Fatal("want error on implausible body length")
	}
}

func TestReadMessageTruncatedBody(t *testing.T) {
	h := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(h[12:16], 436) // claims 436, supplies 10
	_, err := ReadMessage(bytes.NewReader(append(h, make([]byte, 10)...)))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want ErrUnexpectedEOF", err)
	}
}

func TestReadMessageShortHeader(t *testing.T) {
	if _, err := ReadMessage(bytes.NewReader(make([]byte, 5))); err == nil {
		t.Fatal("want error on short header")
	}
}
