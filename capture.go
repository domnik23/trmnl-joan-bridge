package main

// Traffic capture for bringing up a new panel model. With -capture-dir set, every
// connection gets a text file holding a timestamped hex dump of each chunk Joan
// sent (in full) and each chunk the shim wrote (truncated — a frame is ~200 KB of
// mostly pixels; its headers are what matter). A capture is what turns "the panel
// shows nothing" into byte offsets: the hello carries the device UUID and panel
// geometry, and the replies show what the device accepted before it hung up.

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// maxTXDump caps how much of each shim→device write a capture shows.
const maxTXDump = 256

// recordingConn is a net.Conn that copies every read and write into a capture file.
// It records the bytes the socket delivered, chunk by chunk as they arrived, so
// the capture shows what came off the wire even when PV3 decoding later fails.
type recordingConn struct {
	net.Conn
	mu   sync.Mutex
	f    *os.File
	path string
}

// newRecordingConn opens a capture file in dir for conn, named after the
// connection's start time and remote address, and writes its header line.
func newRecordingConn(conn net.Conn, dir string) (*recordingConn, error) {
	remote := conn.RemoteAddr().String()
	name := fmt.Sprintf("joan-%s-%s.txt",
		time.Now().Format("20060102-150405"),
		strings.NewReplacer(":", "_", "[", "", "]", "").Replace(remote))
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(f, "# trmnl-joan-bridge capture\n# remote %s\n# start  %s\n\n",
		remote, time.Now().Format(time.RFC3339))
	return &recordingConn{Conn: conn, f: f, path: path}, nil
}

func (c *recordingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.record("RX", p[:n], n)
	}
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		c.note("RX " + err.Error()) // EOF: the device hung up. A timeout is no event: reads idle-wait
	}
	return n, err
}

func (c *recordingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.record("TX", p[:min(n, maxTXDump)], n)
	}
	if err != nil {
		c.note("TX " + err.Error())
	}
	return n, err
}

// record appends one chunk to the capture. Errors writing the capture are
// ignored: it is a diagnostic and must never break the device connection.
func (c *recordingConn) record(dir string, shown []byte, total int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	note := ""
	if len(shown) < total {
		note = fmt.Sprintf(" (first %d shown)", len(shown))
	}
	fmt.Fprintf(c.f, "%s %s %d bytes%s\n%s\n",
		time.Now().Format("15:04:05.000"), dir, total, note, hex.Dump(shown))
}

// note appends a one-line event, such as how a read ended.
func (c *recordingConn) note(event string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(c.f, "%s %s\n\n", time.Now().Format("15:04:05.000"), event)
}

// closeCapture records that the shim is closing the connection and closes the
// capture file; the connection itself is closed by its owner.
func (c *recordingConn) closeCapture() error {
	c.note("shim closes the connection")
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.f.Close()
}

// tlsHandshakeByte is the first byte of a TLS record that carries a handshake,
// i.e. of a ClientHello. A PV3 message starts with its protocol version, 3 (the
// Joan 6 and the Joan 6 Pro alike), so 0x16 first means the firmware wants TLS —
// and plaintext PV3 cannot reach it. See docs/wire-framing.md.
const tlsHandshakeByte = 0x16

// startsWithTLS reports whether the next byte waiting in r opens a TLS handshake.
// It peeks, consuming nothing, so a PV3 stream is left intact for ReadMessage.
func startsWithTLS(r *bufio.Reader) bool {
	b, err := r.Peek(1)
	return err == nil && b[0] == tlsHandshakeByte
}

// drainTLSRecord reads one whole TLS record (5-byte header, then the length it
// names), so a capture holds the complete ClientHello, and with it the TLS
// version and cipher suites the firmware asks for.
func drainTLSRecord(r *bufio.Reader) {
	hdr, err := r.Peek(5)
	if err != nil {
		return
	}
	r.Discard(5 + int(binary.BigEndian.Uint16(hdr[3:5])))
}
