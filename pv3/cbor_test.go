package pv3

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/fxamacker/cbor/v2"
)

// requestBody builds a type-12 packet the way the Joan app sends one: DataHeader,
// CBOR header [appID][0][len], then the CBOR map.
func requestBody(t *testing.T, packetID, appID uint32, m map[string]any) []byte {
	t.Helper()
	data, err := cbor.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, dataHeaderLen+cborHeaderLen, dataHeaderLen+cborHeaderLen+len(data))
	binary.LittleEndian.PutUint32(body[typeOff:], typeCBOR)
	binary.LittleEndian.PutUint32(body[idOff:], packetID)
	binary.LittleEndian.PutUint32(body[lengthOff:], uint32(cborHeaderLen+len(data)))
	binary.LittleEndian.PutUint32(body[dataHeaderLen:], appID)
	binary.LittleEndian.PutUint32(body[dataHeaderLen+8:], uint32(len(data)))
	return append(body, data...)
}

// A Request carries the packet ID, the app's request ID, the method and the URL,
// as the app's room query has them.
func TestReadMessageRequestDecodesCall(t *testing.T) {
	url := "https://portal.example/api/2.0/device/x/rooms/?start=a&end=b"
	body := requestBody(t, 2, 1001, map[string]any{
		"type":   "GET",
		"header": map[string]string{"Content-Type": "application/json", "Authorization": "Bearer secret"},
		"url":    url,
	})
	m, err := ReadMessage(bytes.NewReader(frame(body)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	r, ok := m.(Request)
	if !ok {
		t.Fatalf("got %T, want Request", m)
	}
	want := Request{Len: headerLen + len(body), ID: 2, AppID: 1001, Method: "GET", URL: url}
	if r != want {
		t.Errorf("Request = %+v, want %+v", r, want)
	}
}

// A CBOR header whose length overruns the packet still yields a Request with its
// IDs, so the caller can log what it could not read.
func TestReadMessageRequestBadLength(t *testing.T) {
	body := requestBody(t, 5, 1004, map[string]any{"type": "GET", "url": "https://portal.example/api/2.0/device/x/rooms/"})
	binary.LittleEndian.PutUint32(body[dataHeaderLen+8:], 10000)
	m, err := ReadMessage(bytes.NewReader(frame(body)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	r, ok := m.(Request)
	if !ok {
		t.Fatalf("got %T, want Request", m)
	}
	if r.ID != 5 || r.AppID != 1004 || r.Method != "" || r.URL != "" {
		t.Errorf("Request = %+v, want IDs 5/1004 and no method or URL", r)
	}
}

// decodeReply inflates a Reply and checks its packet and CBOR header against req,
// returning the decoded response map.
func decodeReply(t *testing.T, msg []byte, id UUID, req Request) map[string]any {
	t.Helper()
	pkt := inflateACK(t, msg)
	if got := binary.LittleEndian.Uint32(pkt[typeOff:]); got != typeCBOR {
		t.Errorf("Type = %d, want %d", got, typeCBOR)
	}
	if got := binary.LittleEndian.Uint32(pkt[idOff:]); got != req.ID {
		t.Errorf("packet ID = %d, want the request's %d", got, req.ID)
	}
	if !bytes.Equal(pkt[uuidOff:uuidOff+16], id[:]) {
		t.Error("reply is not addressed to the device")
	}
	if got := binary.LittleEndian.Uint32(pkt[lengthOff:]); int(got) != len(pkt)-dataHeaderLen {
		t.Errorf("Length = %d, want %d", got, len(pkt)-dataHeaderLen)
	}
	body := pkt[dataHeaderLen:]
	if got := binary.LittleEndian.Uint32(body); got != req.AppID {
		t.Errorf("AppID = %d, want the request's %d", got, req.AppID)
	}
	if got := binary.LittleEndian.Uint32(body[4:]); got != 0 {
		t.Errorf("Flags = %d, want 0", got)
	}
	if got := binary.LittleEndian.Uint32(body[8:]); int(got) != len(body)-cborHeaderLen {
		t.Errorf("CBOR length = %d, want %d", got, len(body)-cborHeaderLen)
	}
	var m map[string]any
	if err := cbor.Unmarshal(body[cborHeaderLen:], &m); err != nil {
		t.Fatalf("CBOR: %v", err)
	}
	return m
}

// A reply mirrors the request: a type-12 packet with the request's packet ID and
// the app's request ID, and the map the app's response callback reads. A JSON
// body travels as a text string (the app JSON.parses it), headers as given.
func TestReplyJSON(t *testing.T) {
	id := UUID{0x1a, 1, 2, 3}
	req := Request{ID: 7, AppID: 1003, Method: "POST", URL: "https://portal.example/api/session/"}
	msg := req.Reply(id, Response{
		Status:      200,
		ContentType: "application/json",
		Header:      map[string]string{"Set-Cookie": "sessionid=a; Path=/"},
		Body:        []byte(`{"a":1}`),
	})
	m := decodeReply(t, msg, id, req)

	if m["url"] != req.URL || m["type"] != "POST" {
		t.Errorf("url/type = %v/%v, want the request's", m["url"], m["type"])
	}
	if m["status"] != uint64(200) {
		t.Errorf("status = %v (%T), want 200", m["status"], m["status"])
	}
	h, _ := m["header"].(map[any]any)
	if h["Content-Type"] != "application/json" || h["Set-Cookie"] != "sessionid=a; Path=/" {
		t.Errorf("header = %v", m["header"])
	}
	if m["body"] != `{"a":1}` {
		t.Errorf("body = %v (%T), want the JSON as a text string", m["body"], m["body"])
	}
}

// A body that is neither JSON nor plain text travels as a byte string.
func TestReplyBinaryBody(t *testing.T) {
	req := Request{ID: 9, AppID: 1009, Method: "GET", URL: "u"}
	m := decodeReply(t, req.Reply(UUID{}, Response{Status: 200, ContentType: "image/bmp", Body: []byte{0x42, 0x4d}}), UUID{}, req)
	if b, ok := m["body"].([]byte); !ok || !bytes.Equal(b, []byte{0x42, 0x4d}) {
		t.Errorf("body = %v (%T), want the bytes as a byte string", m["body"], m["body"])
	}
}

// Read back as a device would see it, a reply is a type-12 packet with the same
// IDs, method and URL: the request's mirror image.
func TestReplyReadsBackAsRequest(t *testing.T) {
	req := Request{ID: 3, AppID: 1002, Method: "POST", URL: "vss://engine"}
	m, err := ReadMessage(bytes.NewReader(req.Reply(UUID{}, Response{Status: 200, ContentType: "text/plain"})))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	got, ok := m.(Request)
	if !ok {
		t.Fatalf("got %T, want Request", m)
	}
	if got.ID != req.ID || got.AppID != req.AppID || got.Method != req.Method || got.URL != req.URL {
		t.Errorf("read back %+v, want the IDs, method and URL of %+v", got, req)
	}
}
