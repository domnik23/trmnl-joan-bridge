package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trmnl-joan-bridge/pv3"
)

// readCapture returns the contents of the single capture file in dir.
func readCapture(t *testing.T, dir string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "joan-*.txt"))
	if err != nil || len(files) != 1 {
		t.Fatalf("capture files = %v (err %v), want exactly one", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRecordingConnCapturesBothDirections(t *testing.T) {
	dir := t.TempDir()
	device, shim := net.Pipe()
	defer device.Close()

	rc, err := newRecordingConn(shim, dir)
	if err != nil {
		t.Fatal(err)
	}
	hello := []byte{0x03, 0x00, 0x00, 0x00, 0x42}
	go device.Write(hello)
	buf := make([]byte, 64)
	n, err := rc.Read(buf)
	if err != nil || n != len(hello) {
		t.Fatalf("read = %d, %v; want %d bytes", n, err, len(hello))
	}

	frame := bytes.Repeat([]byte{0xAB}, 1000)
	drained := make(chan struct{})
	go func() { io.Copy(io.Discard, device); close(drained) }()
	if _, err := rc.Write(frame); err != nil {
		t.Fatal(err)
	}
	device.Close() // the device hangs up: the next read ends in EOF
	<-drained
	if _, err := rc.Read(buf); err != io.EOF {
		t.Fatalf("read after hang-up: %v, want EOF", err)
	}
	rc.closeCapture()
	shim.Close()

	got := readCapture(t, dir)
	for _, want := range []string{
		"RX 5 bytes\n" + hex.Dump(hello),
		"TX 1000 bytes (first 256 shown)\n" + hex.Dump(frame[:maxTXDump]),
		" RX EOF\n",
		" shim closes the connection\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("capture missing %q\n--- capture ---\n%s", want, got)
		}
	}
}

// A device that opens with a TLS ClientHello is dropped without any PV3 reply,
// and the whole record lands in the capture.
func TestHandleConnDropsTLSHandshake(t *testing.T) {
	dir := t.TempDir()
	device, shim := net.Pipe()
	defer device.Close()

	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6, 0x77))
	done := make(chan struct{})
	go func() {
		handleConn(shim, fc, &deviceStatus{}, nil, pv3.Joan6, nil, dir)
		close(done)
	}()

	// TLS record header: handshake (0x16), TLS 1.0 record version, length 5.
	clientHello := []byte{0x16, 0x03, 0x01, 0x00, 0x05, 0x01, 0x00, 0x00, 0x01, 0x03}
	if _, err := device.Write(clientHello); err != nil {
		t.Fatal(err)
	}
	if n, err := device.Read(make([]byte, 64)); n != 0 || err != io.EOF {
		t.Fatalf("after ClientHello: read %d bytes, err %v; want connection closed with no reply", n, err)
	}
	<-done

	if got := readCapture(t, dir); !strings.Contains(got, "RX 10 bytes\n"+hex.Dump(clientHello)) {
		t.Errorf("capture lacks the ClientHello\n--- capture ---\n%s", got)
	}
}

// The TLS check only peeks: a PV3 stream must reach ReadMessage untouched.
func TestStartsWithTLSLeavesPV3Intact(t *testing.T) {
	msg := make([]byte, 20) // header-only PV3 message, type 3, body length 0
	msg[0] = 0x03
	r := bufio.NewReader(bytes.NewReader(msg))
	if startsWithTLS(r) {
		t.Fatal("PV3 message mistaken for TLS")
	}
	if _, err := pv3.ReadMessage(r); err != nil {
		t.Fatalf("ReadMessage after the TLS check: %v", err)
	}
}
