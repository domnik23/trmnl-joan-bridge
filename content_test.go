package main

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trmnl-joan-bridge/pv3"
)

const roomsURL = "https://portal.example/api/2.0/device/x/rooms/?start=a&end=b"

func roomsReq(id uint32) pv3.Request {
	return pv3.Request{ID: id, AppID: 1000 + id, Method: "GET", URL: roomsURL}
}

func sessionReq(id uint32) pv3.Request {
	return pv3.Request{ID: id, AppID: 1000 + id, Method: "POST", URL: "https://portal.example/api/2.0/session/"}
}

func engineReq(id uint32, method string) pv3.Request {
	return pv3.Request{ID: id, AppID: 1000 + id, Method: method, URL: engineURL}
}

func TestContentServerAnswers(t *testing.T) {
	cases := []struct {
		name   string
		req    pv3.Request
		status int
		body   string
		ev     contentEvent
	}{
		{"room query turns on Custom Content", roomsReq(2), 200, `{"customContent":true}`, contentNone},
		{"session", sessionReq(3), 200, `{}`, contentNone},
		{"engine start", engineReq(4, "POST"), 200, ``, contentStarted},
		{"engine end", engineReq(5, "DELETE"), 200, ``, contentEnded},
		{"anything else", pv3.Request{Method: "POST", URL: "https://debug.example/upload?uuid=x"}, 404, "", contentNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, ev := (&contentServer{}).answer(c.req)
			if resp.Status != c.status || ev != c.ev {
				t.Errorf("status/event = %d/%d, want %d/%d", resp.Status, ev, c.status, c.ev)
			}
			if c.body != "" && string(resp.Body) != c.body {
				t.Errorf("body = %q, want %q", resp.Body, c.body)
			}
		})
	}
}

// The app splits Set-Cookie on ", ", finds the entry starting with "sessionid"
// and joins it with the next piece. The cookie must come back whole.
func TestSessionCookieSurvivesTheAppsParse(t *testing.T) {
	resp, _ := (&contentServer{}).answer(sessionReq(3))
	parts := strings.Split(resp.Header["Set-Cookie"], ", ")
	var got string
	for i := 0; i < len(parts); i += 2 {
		if strings.HasPrefix(parts[i], "sessionid") && i+1 < len(parts) {
			got = parts[i] + ", " + parts[i+1]
			break
		}
	}
	if got != sessionCookie {
		t.Errorf("the app would keep %q, want %q", got, sessionCookie)
	}
}

// The engine requests set what a reconnect finds: POST turns Custom Content on,
// DELETE off, and the other requests leave it.
func TestContentServerRemembersCustomContent(t *testing.T) {
	app := &contentServer{}
	for _, step := range []struct {
		req  pv3.Request
		want bool
	}{
		{roomsReq(2), false},
		{engineReq(3, "POST"), true},
		{roomsReq(4), true},
		{engineReq(5, "DELETE"), false},
	} {
		app.answer(step.req)
		if got := app.inContent(); got != step.want {
			t.Errorf("after %s %s: inContent = %v, want %v", step.req.Method, step.req.URL, got, step.want)
		}
	}
}

func reply(req pv3.Request, id pv3.UUID) []byte {
	resp, _ := (&contentServer{}).answer(req)
	return req.Reply(id, resp)
}

// Scripted device messages for servePro: idle is a read that timed out with the
// link quiet, ackOf the device's ACK of the reply to request id, imageAck its
// ACK of a frame.
var (
	idle     = readResult{err: errIdle}
	imageAck = readResult{msg: pv3.ImageAck{ID: pv3.FrameID}}
)

func ackOf(id uint32) readResult   { return readResult{msg: pv3.ImageAck{ID: id}} }
func msg(m pv3.Message) readResult { return readResult{msg: m} }

var proID = pv3.UUID{0x1a, 1, 2, 3}

// hello is the Pro's hello with packet ID n, helloAck the shim's answer to it.
func hello(n uint32) readResult { return msg(pv3.Hello{UUID: proID, ID: n}) }
func helloAck(n uint32) []byte  { return pv3.SessionACKFor(proID, n) }

// runPro serves the scripted messages as a Joan 6 Pro on a fresh bridge (the app
// not yet in Custom Content) and returns the writes.
func runPro(t *testing.T, fc *frameStore, s *scriptedSession) [][]byte {
	t.Helper()
	return runProWith(t, fc, s, &contentServer{}, func() {})
}

// runProWith is runPro with the bridge's contentServer and touch handler.
func runProWith(t *testing.T, fc *frameStore, s *scriptedSession, app *contentServer, onTouch func()) [][]byte {
	t.Helper()
	servePro(s, fc, &deviceStatus{}, pv3.Joan6Pro, app, proPacing, onTouch, "test")
	return s.writes
}

func checkWrites(t *testing.T, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("writes = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("write %d (%d bytes) is not the expected one (%d bytes)", i, len(got[i]), len(want[i]))
		}
	}
}

// Until the app starts Custom Content nothing is pushed: the hello is ACKed and
// the app's requests answered, however quiet the link.
func TestServeProPushesNothingBeforeCustomContent(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6Pro, 0x77))
	got := runPro(t, fc, &scriptedSession{reads: []readResult{
		msg(pv3.Hello{UUID: proID, ID: 1}), msg(roomsReq(2)), ackOf(2), idle,
	}})
	checkWrites(t, got, [][]byte{pv3.SessionACKFor(proID, 1), reply(roomsReq(2), proID)})
	if _, _, isNew := fc.load(); !isNew {
		t.Error("frame marked delivered without a push")
	}
}

// The whole flow, one packet at a time: each reply waits for the device's ACK of
// the one before, the frame waits for the link to go quiet after the engine
// start, and a request during the push is answered after the image ACK.
func TestServeProCustomContentFlow(t *testing.T) {
	fc := &frameStore{}
	packed := framebuffer(pv3.Joan6Pro, 0x77)
	fc.set(packed)
	got := runPro(t, fc, &scriptedSession{reads: []readResult{
		msg(pv3.Hello{UUID: proID, ID: 1}),
		msg(roomsReq(2)), ackOf(2),
		msg(sessionReq(3)), ackOf(3),
		msg(engineReq(4, "POST")),
		msg(roomsReq(5)), // before the engine reply's ACK: waits for it
		ackOf(4),
		ackOf(5),         // not quiet yet: no frame
		idle,             // quiet: the frame goes out
		msg(roomsReq(6)), // during the push: waits for the image ACK
		imageAck,
		ackOf(6),
	}})
	checkWrites(t, got, [][]byte{
		pv3.SessionACKFor(proID, 1),
		reply(roomsReq(2), proID),
		reply(sessionReq(3), proID),
		reply(engineReq(4, "POST"), proID),
		reply(roomsReq(5), proID),
		pv3.Joan6Pro.EncodeFrame(packed, proID),
		reply(roomsReq(6), proID),
	})
	if _, _, isNew := fc.load(); isNew {
		t.Error("frame still new after push and image ACK")
	}
}

// A heartbeat hello is answered with its own ID, and the device's ACK of a reply
// gets no answer at all (it is not a hello, nor an image ACK).
func TestServeProAcksHelloWithItsID(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6Pro, 0x77))
	got := runPro(t, fc, &scriptedSession{reads: []readResult{
		msg(pv3.Hello{UUID: proID, ID: 1}), msg(roomsReq(2)), ackOf(2), msg(pv3.Hello{UUID: proID, ID: 2}),
	}})
	checkWrites(t, got, [][]byte{
		pv3.SessionACKFor(proID, 1), reply(roomsReq(2), proID), pv3.SessionACKFor(proID, 2),
	})
}

// An ACK that is not the awaited one does not release the next packet: here the
// image ACK is still outstanding when a stale reply ACK comes, so the queued
// request waits.
func TestServeProIgnoresUnawaitedAck(t *testing.T) {
	fc := &frameStore{}
	packed := framebuffer(pv3.Joan6Pro, 0x77)
	fc.set(packed)
	got := runPro(t, fc, &scriptedSession{reads: []readResult{
		hello(1), msg(engineReq(4, "POST")), ackOf(4), idle, // frame out
		msg(roomsReq(5)), ackOf(4), // stale: the frame is still unACKed
	}})
	checkWrites(t, got, [][]byte{
		helloAck(1),
		reply(engineReq(4, "POST"), proID),
		pv3.Joan6Pro.EncodeFrame(packed, proID),
	})
	if _, _, isNew := fc.load(); !isNew {
		t.Error("a reply ACK counted as the image ACK")
	}
}

// An awaited ACK that does not come ends the connection; nothing else is sent.
func TestServeProDropsWithoutAck(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6Pro, 0x77))
	s := &scriptedSession{reads: []readResult{hello(1), msg(engineReq(4, "POST")), idle, msg(roomsReq(5))}}
	got := runPro(t, fc, s)
	checkWrites(t, got, [][]byte{helloAck(1), reply(engineReq(4, "POST"), proID)})
	if s.ri != 3 {
		t.Errorf("read %d messages, want 3 (returned at the missing ACK)", s.ri)
	}
}

// A frame already delivered on an earlier connection is pushed again when the
// app starts Custom Content (it has painted over it), and the app's periodic
// engine requests after that push nothing new.
func TestServeProRepaintsOnCustomContentStart(t *testing.T) {
	fc := &frameStore{}
	packed := framebuffer(pv3.Joan6Pro, 0x77)
	fc.set(packed)
	_, v, _ := fc.load()
	fc.markSent(v)
	got := runPro(t, fc, &scriptedSession{reads: []readResult{
		hello(1), msg(engineReq(4, "POST")), ackOf(4), idle, imageAck,
		msg(engineReq(6, "POST")), ackOf(6), idle,
	}})
	checkWrites(t, got, [][]byte{
		helloAck(1),
		reply(engineReq(4, "POST"), proID),
		pv3.Joan6Pro.EncodeFrame(packed, proID),
		reply(engineReq(6, "POST"), proID),
	})
}

// A new image is pushed when the link next goes quiet, as a full frame: the
// Joan 6 Pro takes no partials (FullFramesOnly), even for a change small enough
// for one.
func TestServeProPushesNewFrameWhenIdle(t *testing.T) {
	p := pv3.Joan6Pro
	prev := framebuffer(p, 0)
	next := framebuffer(p, 0)
	for i := 100000; i < 130000; i++ {
		next[i] = 0x5A
	}
	if _, ok := p.EncodePartial(prev, next, proID); !ok {
		t.Fatal("test setup: change too small or large for a partial")
	}
	fc := &frameStore{}
	fc.set(prev)
	s := &scriptedSession{reads: []readResult{
		hello(1), msg(engineReq(4, "POST")), ackOf(4), idle, imageAck, idle, imageAck,
	}}
	s.beforeRead = func(i int) {
		if i == 5 {
			fc.set(next) // lands while the link is quiet
		}
	}
	got := runPro(t, fc, s)
	checkWrites(t, got, [][]byte{
		helloAck(1),
		reply(engineReq(4, "POST"), proID),
		p.EncodeFrame(prev, proID),
		p.EncodeFrame(next, proID),
	})
}

// After the app leaves Custom Content a new image is not pushed: the app has the
// screen again.
func TestServeProStopsPushingWhenContentEnds(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6Pro, 0x77))
	s := &scriptedSession{reads: []readResult{
		hello(1), msg(engineReq(4, "POST")), ackOf(4), idle, imageAck,
		msg(engineReq(5, "DELETE")), ackOf(5), idle,
		msg(roomsReq(6)), ackOf(6), idle,
	}}
	s.beforeRead = func(i int) {
		if i == 7 {
			fc.set(framebuffer(pv3.Joan6Pro, 0x11)) // a new image lands after the end
		}
	}
	if n := len(runPro(t, fc, s)); n != 5 { // hello ACK, engine reply, frame, end reply, room reply
		t.Fatalf("writes = %d, want 5 (no second frame after the end)", n)
	}
}

// A reconnect that finds the app in Custom Content gets the frame in full once
// the hello is in and the link is quiet, delivered or not: the app redrew its
// screen when the link came back. The first engine POST of the connection
// pushes it once more (on the device the room query before it redraws the
// screen); later ones push nothing.
func TestServeProRepushesAfterReconnect(t *testing.T) {
	fc := &frameStore{}
	packed := framebuffer(pv3.Joan6Pro, 0x77)
	fc.set(packed)
	_, v, _ := fc.load()
	fc.markSent(v) // delivered on the connection before
	app := &contentServer{}
	app.answer(engineReq(9, "POST"))
	got := runProWith(t, fc, &scriptedSession{reads: []readResult{
		idle,     // before the hello: no frame, the device is not known yet
		hello(1), //
		idle,     // quiet: the frame goes out
		imageAck,
		msg(roomsReq(3)), ackOf(3), idle, // no frame: the app is not yet back on its loading screen
		msg(engineReq(4, "POST")), ackOf(4), idle, // the frame again
		imageAck,
		msg(engineReq(5, "POST")), ackOf(5), idle, // nothing
	}}, app, func() {})
	full := pv3.Joan6Pro.EncodeFrame(packed, proID)
	checkWrites(t, got, [][]byte{
		helloAck(1),
		full,
		reply(roomsReq(3), proID),
		reply(engineReq(4, "POST"), proID),
		full,
		reply(engineReq(5, "POST"), proID),
	})
}

// A fresh bridge does not know the app's mode: it pushes nothing after the
// hello and waits for the engine POST.
func TestServeProWaitsForCustomContentOnAFreshBridge(t *testing.T) {
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6Pro, 0x77))
	got := runPro(t, fc, &scriptedSession{reads: []readResult{hello(1), idle, idle}})
	checkWrites(t, got, [][]byte{helloAck(1)})
}

// The app forwards touches only in Custom Content: a touch on a bridge that
// did not know starts the pushing, and the next connection knows it too.
func TestServeProTouchShowsCustomContent(t *testing.T) {
	fc := &frameStore{}
	packed := framebuffer(pv3.Joan6Pro, 0x77)
	fc.set(packed)
	app := &contentServer{}
	got := runProWith(t, fc, &scriptedSession{reads: []readResult{
		hello(1), idle, msg(pv3.Touch{X: 100, Y: 200}), idle, imageAck,
	}}, app, func() {})
	checkWrites(t, got, [][]byte{helloAck(1), pv3.Joan6Pro.EncodeFrame(packed, proID)})
	if !app.inContent() {
		t.Error("inContent = false after a forwarded touch")
	}
}

// A touch's refresh runs in the background: while it is still fetching, the
// next hello is answered at once, and a second touch starts no second refresh.
func TestServeProTouchDoesNotBlock(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}, 2), make(chan struct{})
	onTouch := func() {
		calls.Add(1)
		entered <- struct{}{}
		<-release // the TRMNL fetch, still running
	}
	fc := &frameStore{}
	fc.set(framebuffer(pv3.Joan6Pro, 0x77))
	got := runProWith(t, fc, &scriptedSession{reads: []readResult{
		hello(1),
		msg(pv3.Touch{X: 100, Y: 200}),
		msg(pv3.Touch{X: 110, Y: 210}),
		hello(2),
	}}, &contentServer{}, onTouch)
	checkWrites(t, got, [][]byte{helloAck(1), helloAck(2)})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the touch did not start a refresh")
	}
	close(release)
	if n := calls.Load(); n != 1 {
		t.Errorf("refreshes = %d, want 1 (the second touch came while the first ran)", n)
	}
}
