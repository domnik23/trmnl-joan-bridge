package pv3

import (
	"encoding/binary"
	"strings"

	"github.com/fxamacker/cbor/v2"
)

// A CBOR packet (type 12) carries, after its DataHeader, a 12-byte CBOR header
// and the CBOR data: [AppID:u32][Flags:u32][Length:u32][CBOR]. The Joan app on a
// Joan 6 Pro sends its HTTP calls this way, and VSS answers each one in the same
// layout: a type-12 packet whose CBOR header echoes the request's AppID, with
// Flags 0 and a CBOR map {url, type, status, header, body}. Read from the
// public VSS gateway (bill.vnct.xyz/vss/proto/v2/packet.CBOR, ac.createCBORPacket)
// and from the app's source. See docs/joan-6-pro.md.
const cborHeaderLen = 12

// encMode encodes deterministically (sorted map keys, shortest forms), so a
// reply's bytes do not depend on Go's map order.
var encMode = func() cbor.EncMode {
	m, err := cbor.CoreDetEncOptions().EncMode()
	if err != nil {
		panic(err)
	}
	return m
}()

// Request is an HTTP call the on-device Joan app (Joan 6 Pro) asks the server to
// make for it. ID is the packet's ID and AppID the app's own request ID; Reply
// echoes both. Method and URL are empty when the CBOR payload could not be read.
// The request's headers and body are deliberately not decoded: they carry the
// app's bearer token. Len is the message's length on the wire, for logging.
type Request struct {
	Len    int
	ID     uint32
	AppID  uint32
	Method string
	URL    string
}

// Response is the server's answer to a Request, as the Joan app reads it:
// an HTTP status, the Content-Type, further headers (e.g. Set-Cookie) and the body.
type Response struct {
	Status      int
	ContentType string
	Header      map[string]string
	Body        []byte
}

// wireRequest is the part of the app's request map the shim reads.
type wireRequest struct {
	Type string `cbor:"type"`
	URL  string `cbor:"url"`
}

// wireResponse is the map the app's response callback decodes. Body is a text
// string for JSON and plain text (the app JSON.parses the former) and a byte
// string otherwise, as VSS encodes it.
type wireResponse struct {
	URL    string            `cbor:"url"`
	Type   string            `cbor:"type"`
	Status int               `cbor:"status"`
	Header map[string]string `cbor:"header"`
	Body   any               `cbor:"body"`
}

// parseRequest reads a type-12 packet. A payload that is not a CBOR header and
// map still yields a Request (with ID set, Method and URL empty), so the caller
// can log it.
func parseRequest(pkt []byte, total int) Request {
	req := Request{Len: total, ID: binary.LittleEndian.Uint32(pkt[idOff:])}
	body := pkt[dataHeaderLen:]
	if len(body) < cborHeaderLen {
		return req
	}
	req.AppID = binary.LittleEndian.Uint32(body)
	n := binary.LittleEndian.Uint32(body[8:])
	if int(n) > len(body)-cborHeaderLen {
		return req
	}
	var w wireRequest
	if err := cbor.Unmarshal(body[cborHeaderLen:cborHeaderLen+int(n)], &w); err != nil {
		return req
	}
	req.Method, req.URL = w.Type, w.URL
	return req
}

// Reply encodes resp as the answer to r for device id: a type-12 packet with r's
// packet ID, a CBOR header with r's AppID, and the response map, sent compressed
// like the Session ACK.
func (r Request) Reply(id UUID, resp Response) []byte {
	header := map[string]string{}
	for k, v := range resp.Header {
		header[k] = v
	}
	if resp.ContentType != "" {
		header["Content-Type"] = resp.ContentType
	}
	w := wireResponse{URL: r.URL, Type: r.Method, Status: resp.Status, Header: header}
	if textual(resp.ContentType) {
		w.Body = string(resp.Body)
	} else {
		w.Body = resp.Body
	}
	data, err := encMode.Marshal(w)
	if err != nil {
		panic("pv3: encoding a CBOR response: " + err.Error()) // only fixed types: cannot fail
	}

	pkt := make([]byte, dataHeaderLen+cborHeaderLen, dataHeaderLen+cborHeaderLen+len(data))
	copy(pkt[uuidOff:], id[:])
	binary.LittleEndian.PutUint32(pkt[typeOff:], typeCBOR)
	binary.LittleEndian.PutUint32(pkt[idOff:], r.ID)
	binary.LittleEndian.PutUint32(pkt[lengthOff:], uint32(cborHeaderLen+len(data)))
	binary.LittleEndian.PutUint32(pkt[dataHeaderLen:], r.AppID)
	binary.LittleEndian.PutUint32(pkt[dataHeaderLen+8:], uint32(len(data)))
	return compressedMessage(append(pkt, data...))
}

// textual reports whether a body of this Content-Type travels as a CBOR text
// string: the types VSS encodes so, and the ones the app reads as text.
func textual(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	return ct == "application/json" || ct == "text/plain"
}
