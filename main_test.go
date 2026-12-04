package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"trmnl-joan-bridge/pv3"
)

func TestFrameStoreNewFrameIsNew(t *testing.T) {
	fs := &frameStore{}
	if packed, _, isNew := fs.load(); packed != nil || isNew {
		t.Fatalf("empty store: packed=%v isNew=%v, want nil/false", packed, isNew)
	}
	fs.set([]byte("a"))
	packed, v, isNew := fs.load()
	if string(packed) != "a" || !isNew {
		t.Fatalf("after set: packed=%q isNew=%v, want \"a\"/true", packed, isNew)
	}
	fs.markSent(v)
	if _, _, isNew := fs.load(); isNew {
		t.Fatal("after markSent: isNew=true, want false")
	}
}

func TestFrameStoreSetAfterSentIsNewAgain(t *testing.T) {
	fs := &frameStore{}
	fs.set([]byte("a"))
	_, v, _ := fs.load()
	fs.markSent(v)
	fs.set([]byte("b"))
	if packed, _, isNew := fs.load(); string(packed) != "b" || !isNew {
		t.Fatalf("new frame after sent: packed=%q isNew=%v, want \"b\"/true", packed, isNew)
	}
}

// The version token guards the race where a new frame lands between load and
// markSent: marking the peeked version sent must NOT swallow the newer frame.
func TestFrameStoreMarkSentDoesNotSwallowNewerFrame(t *testing.T) {
	fs := &frameStore{}
	fs.set([]byte("a"))
	_, vA, _ := fs.load() // peek version A
	fs.set([]byte("b"))   // newer frame lands before we mark A sent
	fs.markSent(vA)       // mark only A delivered
	if packed, _, isNew := fs.load(); string(packed) != "b" || !isNew {
		t.Fatalf("after markSent(A): packed=%q isNew=%v, want \"b\"/true (B still unsent)", packed, isNew)
	}
}

func TestFrameStoreMarkSentNeverRollsBack(t *testing.T) {
	fs := &frameStore{}
	fs.set([]byte("a")) // v1
	fs.set([]byte("b")) // v2
	_, v2, _ := fs.load()
	fs.markSent(v2)
	fs.markSent(v2 - 1) // stale, lower — must be a no-op
	if _, _, isNew := fs.load(); isNew {
		t.Fatal("stale markSent rolled back sent; isNew=true, want false")
	}
}

// framebuffer returns a packed framebuffer for panel p filled with v.
func framebuffer(p pv3.Panel, v byte) []byte {
	return bytes.Repeat([]byte{v}, p.W*p.H/2)
}

// scriptedSession is a test session: it returns queued read results (then io.EOF
// to end serve's loop) and records every write. beforeRead, if set, fires before
// each read with the upcoming read index — letting a test mutate the frameStore
// between messages (e.g. land a new frame before the next hello).
type scriptedSession struct {
	reads      []readResult
	ri         int
	writes     [][]byte
	beforeRead func(i int)
}

type readResult struct {
	msg pv3.Message
	err error
}

func (s *scriptedSession) read(timeout time.Duration) (pv3.Message, error) {
	if s.beforeRead != nil {
		s.beforeRead(s.ri)
	}
	if s.ri >= len(s.reads) {
		return nil, io.EOF
	}
	rr := s.reads[s.ri]
	s.ri++
	return rr.msg, rr.err
}

func (s *scriptedSession) write(p []byte) error {
	s.writes = append(s.writes, append([]byte(nil), p...))
	return nil
}

func TestServePushesNewFrame(t *testing.T) {
	fc := &frameStore{}
	packed := framebuffer(pv3.Joan6, 0x77)
	fc.set(packed)
	s := &scriptedSession{reads: []readResult{{msg: pv3.Hello{}}, {msg: pv3.ImageAck{}}}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() {}, "test")

	if len(s.writes) != 2 {
		t.Fatalf("writes = %d, want 2 (ACK + frame)", len(s.writes))
	}
	if !bytes.Equal(s.writes[0], pv3.SessionACK(pv3.DefaultUUID)) {
		t.Error("first write is not the SessionACK")
	}
	if !bytes.Equal(s.writes[1], pv3.Joan6.EncodeFrame(packed, pv3.DefaultUUID)) {
		t.Errorf("second write (%d bytes) is not the full frame (full on first push)", len(s.writes[1]))
	}
	if _, _, isNew := fc.load(); isNew {
		t.Error("frame still marked new after push + image ACK")
	}
}

// A hello names the device; the ACK and the frame are addressed to it, and the
// frame is encoded for the configured panel.
func TestServeAddressesDeviceFromHello(t *testing.T) {
	id := pv3.UUID{0x1a, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x37}
	fc := &frameStore{}
	packed := framebuffer(pv3.Joan6Pro, 0x77)
	fc.set(packed)
	s := &scriptedSession{reads: []readResult{{msg: pv3.Hello{UUID: id}}, {msg: pv3.ImageAck{}}}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6Pro, func() {}, "test")

	if len(s.writes) != 2 {
		t.Fatalf("writes = %d, want 2 (ACK + frame)", len(s.writes))
	}
	if !bytes.Equal(s.writes[0], pv3.SessionACK(id)) {
		t.Error("ACK is not addressed to the device from the hello")
	}
	if !bytes.Equal(s.writes[1], pv3.Joan6Pro.EncodeFrame(packed, id)) {
		t.Error("frame is not the Joan 6 Pro frame addressed to the device")
	}
}

// A push the device never confirms is not delivered: the next connection
// pushes it again instead of only ACKing.
func TestServeRetriesUnconfirmedPush(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6, 0x77))
	s := &scriptedSession{reads: []readResult{{msg: pv3.Hello{}}}} // then EOF: no image ACK
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() {}, "test")
	if _, _, isNew := fc.load(); !isNew {
		t.Fatal("unconfirmed push marked the image delivered")
	}

	s = &scriptedSession{reads: []readResult{{msg: pv3.Hello{}}, {msg: pv3.ImageAck{}}}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() {}, "test")
	if len(s.writes) != 2 {
		t.Fatalf("reconnect writes = %d, want 2 (ACK + the frame again)", len(s.writes))
	}
}

// A Request from the on-device Joan app gets no reply: no ACK, no frame.
func TestServeLeavesRequestUnanswered(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6Pro, 0x77))
	s := &scriptedSession{reads: []readResult{{msg: pv3.Request{Len: 675}}}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6Pro, func() {}, "test")
	if len(s.writes) != 0 {
		t.Fatalf("writes = %d, want 0 (a Request is not answered)", len(s.writes))
	}
}

// With a confirmed baseline, the next image is pushed as a partial (the
// EncodePartial diff), not a full frame.
func TestServePushesPartialAgainstBaseline(t *testing.T) {
	p := pv3.Joan6
	prev := framebuffer(p, 0)
	next := framebuffer(p, 0)
	for i := 100000; i < 130000; i++ { // a sizable contiguous change → a valid partial
		next[i] = 0x5A
	}
	fullPrev := p.EncodeFrame(prev, pv3.DefaultUUID)
	wantPartial, ok := p.EncodePartial(prev, next, pv3.DefaultUUID)
	if !ok {
		t.Fatal("test setup: EncodePartial returned ok=false")
	}

	fc := &frameStore{}
	fc.set(prev)
	s := &scriptedSession{reads: []readResult{
		{msg: pv3.Hello{}}, {msg: pv3.ImageAck{}}, // push full(prev) → baseline
		{msg: pv3.Hello{}}, {msg: pv3.ImageAck{}}, // push partial(next)
	}}
	s.beforeRead = func(i int) {
		if i == 2 { // a new frame lands before the second hello
			fc.set(next)
		}
	}
	serve(s, fc, &deviceStatus{}, p, func() {}, "test")

	if len(s.writes) != 4 {
		t.Fatalf("writes = %d, want 4 (ACK+full, ACK+partial)", len(s.writes))
	}
	if !bytes.Equal(s.writes[1], fullPrev) {
		t.Error("first push is not the full frame")
	}
	if !bytes.Equal(s.writes[3], wantPartial) {
		t.Errorf("second push = %d bytes, want the partial (%d bytes)", len(s.writes[3]), len(wantPartial))
	}
	if len(s.writes[3]) >= len(fullPrev) {
		t.Errorf("partial (%d) not smaller than full (%d)", len(s.writes[3]), len(fullPrev))
	}
}

func TestServeAckOnlyWhenUnchanged(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6, 0x77))
	_, v, _ := fc.load()
	fc.markSent(v) // already delivered
	s := &scriptedSession{reads: []readResult{{msg: pv3.Hello{}}}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() {}, "test")

	if len(s.writes) != 1 {
		t.Fatalf("writes = %d, want 1 (ACK only, frame unchanged)", len(s.writes))
	}
}

func TestServeTouchAdvances(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6, 0x77))
	touched := 0
	s := &scriptedSession{reads: []readResult{{msg: pv3.Touch{X: 1, Y: 2}}, {msg: pv3.ImageAck{}}}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() { touched++ }, "test")

	if touched != 1 {
		t.Fatalf("onTouch called %d times, want 1", touched)
	}
}

func TestServeRecordsTelemetry(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6, 0x77))
	st := &deviceStatus{}
	s := &scriptedSession{reads: []readResult{
		{msg: pv3.Hello{Telemetry: &pv3.Telemetry{VoltageMv: 3676, RSSIMag: 54, BatteryPct: 20}}},
		{msg: pv3.ImageAck{}},
	}}
	serve(s, fc, st, pv3.Joan6, func() {}, "test")

	h := http.Header{}
	st.setHeaders(h)
	if got := h.Get("Battery-Voltage"); got != "3.676" {
		t.Errorf("Battery-Voltage = %q, want 3.676", got)
	}
}

func TestDeviceStatusHeaders(t *testing.T) {
	st := &deviceStatus{}
	h := http.Header{}
	st.setHeaders(h) // no hello parsed yet → nothing forwarded
	if len(h) != 0 {
		t.Fatalf("headers before any hello = %v, want none", h)
	}

	st.update(pv3.Telemetry{VoltageMv: 3676, RSSIMag: 54, BatteryPct: 20})
	st.setHeaders(h)
	for k, want := range map[string]string{
		"Battery-Voltage": "3.676",
		"Rssi":            "-54", // http.Header canonicalises RSSI → Rssi
		"Percent-Charged": "20.0",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestDeviceStatusDropsImplausible(t *testing.T) {
	st := &deviceStatus{}
	st.update(pv3.Telemetry{VoltageMv: 1000, RSSIMag: 54, BatteryPct: 20}) // 1000 mV implausible
	h := http.Header{}
	st.setHeaders(h)
	if len(h) != 0 {
		t.Errorf("implausible telemetry forwarded: %v", h)
	}
}

// A read that times out on a quiet link is errIdle and consumes nothing: the
// next message still reads whole.
func TestNetSessionIdleKeepsStream(t *testing.T) {
	dev, shim := net.Pipe()
	defer dev.Close()
	defer shim.Close()
	s := &netSession{conn: shim, r: bufio.NewReader(shim)}

	if _, err := s.read(10 * time.Millisecond); !errors.Is(err, errIdle) {
		t.Fatalf("quiet read: err = %v, want errIdle", err)
	}
	go dev.Write(pv3.SessionACKFor(pv3.DefaultUUID, 7)) // a type-1 packet: reads as an ACK
	m, err := s.read(time.Second)
	if err != nil {
		t.Fatalf("read after idle: %v", err)
	}
	if ack, ok := m.(pv3.ImageAck); !ok || ack.ID != 7 {
		t.Errorf("got %#v, want ImageAck{ID: 7}", m)
	}
}

// A write the peer does not take fails after writeTimeout instead of blocking.
func TestNetSessionWriteTimesOut(t *testing.T) {
	defer func(d time.Duration) { writeTimeout = d }(writeTimeout)
	writeTimeout = 50 * time.Millisecond
	dev, shim := net.Pipe() // unbuffered: a write waits for a read that never comes
	defer dev.Close()
	defer shim.Close()
	s := &netSession{conn: shim, r: bufio.NewReader(shim)}

	done := make(chan error, 1)
	go func() { done <- s.write(make([]byte, 1024)) }()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("write err = %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write to a peer that does not read still blocked after 5s")
	}
}

// fakeTRMNL serves /api/display with the refresh_rate rate() returns, and a blank
// image for the panel.
func fakeTRMNL(t *testing.T, p pv3.Panel, rate func() string) *httptest.Server {
	t.Helper()
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, p.W, p.H))); err != nil {
		t.Fatal(err)
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/display" {
			fmt.Fprintf(w, `{"image_url":"%s/screen.png"%s}`, srv.URL, rate())
			return
		}
		w.Write(img.Bytes())
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Each display response sets the poll cadence: its refresh_rate, capped at
// maxRefresh, or the configured fallback when it has none. Reading the cadence
// while a refresh runs is safe (run with -race).
func TestTrmnlClientRefreshRate(t *testing.T) {
	var rate string
	srv := fakeTRMNL(t, pv3.Joan6, func() string { return rate })
	tc := &trmnlClient{server: srv.URL, deviceID: "x", token: "y", fallback: time.Minute, panel: pv3.Joan6}
	fc := &frameStore{}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // the poll loop reads the cadence while touches refresh
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				tc.interval()
			}
		}
	}()
	defer func() { close(stop); wg.Wait() }()

	for _, c := range []struct {
		rate string
		want time.Duration
	}{
		{``, time.Minute},
		{`,"refresh_rate":900`, 15 * time.Minute},
		{`,"refresh_rate":0`, time.Minute}, // back to the fallback, not stuck at 900
		{`,"refresh_rate":900`, 15 * time.Minute},
		{``, time.Minute},
		{`,"refresh_rate":-5`, time.Minute},
		{`,"refresh_rate":4611686018427387904`, maxRefresh}, // 2^62 s: would overflow
	} {
		rate = c.rate
		if err := tc.refresh(fc); err != nil {
			t.Fatalf("refresh with %q: %v", c.rate, err)
		}
		if got := tc.interval(); got != c.want {
			t.Errorf("after %q: interval = %v, want %v", c.rate, got, c.want)
		}
	}
}

// The cadence never drops below a second, whatever the fallback.
func TestTrmnlClientIntervalFloor(t *testing.T) {
	tc := &trmnlClient{}
	if got := tc.interval(); got != time.Second {
		t.Errorf("interval with no fallback = %v, want 1s", got)
	}
}
