package main

import (
	"bytes"
	"errors"
	"log"
	"sync/atomic"
	"time"

	"trmnl-joan-bridge/pv3"
)

// proTiming paces a Joan 6 Pro connection; see servePro.
type proTiming struct {
	settle   time.Duration // the link quiet this long before a frame goes out
	poll     time.Duration // idle wake-up, while Custom Content runs, to look for a new frame
	replyAck time.Duration // the device ACKs a CBOR reply within this
	frameAck time.Duration // and a frame within this
	silence  time.Duration // nothing from the device this long: drop the connection
}

var proPacing = proTiming{
	settle:   1500 * time.Millisecond,
	poll:     3 * time.Second,
	replyAck: 15 * time.Second,
	frameAck: time.Minute, // ACKed after 3 s at boot; the app shares the link
	silence:  5 * time.Minute,
}

// inFlight is the packet sent to the device that awaits its ACK.
type inFlight struct {
	id       uint32
	what     string
	deadline time.Time
	packed   []byte // for a frame: the framebuffer it shows (nil for a reply)
	version  uint64
}

// servePro serves a Joan 6 Pro. Its firmware runs the Joan app, and the app paints
// its own screen over any frame until it is in Custom Content mode. app answers
// the app's Requests so that it gets there, and frames go out only while it is
// (from POST vss://engine to DELETE vss://engine); new images follow as full
// frames (Panel.FullFramesOnly: partials landed in the wrong place on the Pro).
// The current frame is pushed again, delivered or not, whenever the app may have
// painted over it: on the first engine POST of each connection, and right after
// the hello of a connection that finds the app already in Custom Content (a
// reconnect: the app redraws its screen when the link comes back, and its next
// engine POST may be minutes away; on the device the first room query after a
// reconnect redraws it once more, which the engine POST that follows repaints).
//
// The Pro takes one packet at a time. A frame that arrives while it is still
// handing a CBOR reply to the app stalls its receiver: it waits 10 s, frees both
// packets and drops the connection (seen three times; docs/joan-6-pro.md). So
// every packet the device ACKs, a reply (ACKed with its ID) or a frame (with
// pv3.FrameID), waits for the ACK of the one before; Requests that arrive
// meanwhile queue up and are answered in order. A frame waits, too, until the
// link has been quiet for t.settle, so it does not land on the app's next
// request. A Session ACK, the response to the device's own hello, goes out at
// once and echoes the hello's ID: the Pro keeps its connection open and numbers
// its heartbeats, and drops a connection whose hello gets another ID.
//
// The app forwards touches only in Custom Content, so a touch also starts the
// pushing when the bridge did not know (it was restarted while the app was in
// the mode). A touch runs onTouch (the TRMNL refresh, which can take a while) in
// the background, so that the hellos and the app's requests are still answered
// in time; touches that come while it runs are ignored. The new image goes out
// at the next poll.
//
// Returns when the device disconnects, an awaited ACK does not come, or the
// device is silent for t.silence.
func servePro(s session, fc *frameStore, st *deviceStatus, panel pv3.Panel, app *contentServer, t proTiming, onTouch func(), remote string) {
	id, known := pv3.DefaultUUID, false
	showing := app.inContent()
	var (
		lastDisplayed []byte    // what the device shows, per its last image ACK
		repaint       = showing // push the current frame even if delivered: the app painted over it
		started       bool      // this connection has seen the app's engine POST
		queue         []pv3.Request
		wait          *inFlight // the packet awaiting its ACK, if any
		quiet         bool      // nothing has arrived for t.settle or longer
		lastHeard     = time.Now()
		refreshing    atomic.Bool // a touch's onTouch is running
	)
	if showing {
		log.Printf("[%s] the Joan app was in Custom Content: pushing the frame once the link is quiet", remote)
	}

	for {
		timeout := t.silence
		switch {
		case wait != nil:
			timeout = time.Until(wait.deadline)
		case showing && !quiet:
			timeout = t.settle
		case showing:
			timeout = t.poll
		}

		msg, err := s.read(timeout)
		switch {
		case errors.Is(err, errIdle):
			if wait != nil {
				log.Printf("[%s] no ACK for the %s: disconnecting", remote, wait.what)
				return
			}
			if time.Since(lastHeard) >= t.silence {
				log.Printf("[%s] device silent for %v: disconnecting", remote, t.silence)
				return
			}
			quiet = true
		case err != nil:
			log.Printf("[%s] disconnected: %v", remote, err)
			return
		default:
			lastHeard, quiet = time.Now(), false
			switch m := msg.(type) {
			case pv3.Hello:
				if !m.UUID.IsZero() && (!known || m.UUID != id) {
					id, known = m.UUID, true
					log.Printf("[%s] device %s", remote, id)
				}
				if m.Telemetry != nil {
					st.update(*m.Telemetry)
				}
				if err := s.write(pv3.SessionACKFor(id, m.ID)); err != nil {
					log.Printf("[%s] write ack: %v", remote, err)
					return
				}
				if showing {
					log.Printf("[%s] heartbeat ACK", remote)
				} else {
					log.Printf("[%s] heartbeat ACK (the Joan app has the screen)", remote)
				}
			case pv3.Request:
				queue = append(queue, m)
			case pv3.ImageAck:
				if wait == nil || m.ID != wait.id {
					log.Printf("[%s] ACK for packet %d, not awaited: ignored", remote, m.ID)
					break
				}
				if wait.packed != nil {
					lastDisplayed, repaint = wait.packed, false
					fc.markSent(wait.version)
					log.Printf("[%s] image ACK received", remote)
				}
				wait = nil
			case pv3.Touch:
				// The app forwards touches only in Custom Content (handleTouch in
				// its source), so a touch tells a bridge that has just started.
				if !showing {
					showing, repaint, lastDisplayed = true, true, nil
					app.active.Store(true)
					log.Printf("[%s] touch forwarded: the Joan app is in Custom Content, pushing the frame once the link is quiet", remote)
				}
				if !refreshing.CompareAndSwap(false, true) {
					log.Printf("[%s] touch (%d,%d) ignored: the playlist is already advancing", remote, m.X, m.Y)
					break
				}
				log.Printf("[%s] touch (%d,%d) → advancing playlist", remote, m.X, m.Y)
				go func() {
					defer refreshing.Store(false)
					onTouch()
				}()
			case pv3.Unknown:
				log.Printf("[%s] unrecognised message, type %d (%d bytes)", remote, m.Type, m.Len)
			}
		}

		// Send the next packet, if the last one is ACKed: a queued reply first.
		if wait != nil {
			continue
		}
		if len(queue) > 0 {
			req := queue[0]
			queue = queue[1:]
			resp, ev := app.answer(req)
			if err := s.write(req.Reply(id, resp)); err != nil {
				log.Printf("[%s] write app reply: %v", remote, err)
				return
			}
			log.Printf("[%s] app %s %s → %d", remote, req.Method, logURL(req.URL), resp.Status)
			wait = &inFlight{id: req.ID, what: "reply to " + req.Method + " " + logURL(req.URL), deadline: time.Now().Add(t.replyAck)}
			switch {
			case ev == contentStarted && (!showing || !started):
				showing, started, repaint, lastDisplayed = true, true, true, nil
				log.Printf("[%s] Joan app started Custom Content: pushing the frame once the link is quiet", remote)
			case ev == contentEnded && showing:
				showing = false
				log.Printf("[%s] Joan app left Custom Content", remote)
			}
			continue
		}
		// A frame goes out on a quiet link and only after a hello, addressed to the
		// device's own UUID, the way the Pro was seen to take frames.
		if !showing || !quiet || !known {
			continue
		}

		packed, version, isNew := fc.load()
		if len(packed) == 0 || (!isNew && !repaint) {
			continue
		}
		if lastDisplayed != nil && bytes.Equal(packed, lastDisplayed) {
			fc.markSent(version)
			continue // a re-poll of identical content: the device shows it
		}
		frame, mode := encodeFor(panel, lastDisplayed, packed, id)
		if err := s.write(frame); err != nil {
			log.Printf("[%s] write frame: %v", remote, err)
			return
		}
		log.Printf("[%s] pushed %s frame (%d bytes)", remote, mode, len(frame))
		wait = &inFlight{id: pv3.FrameID, what: mode + " frame", deadline: time.Now().Add(t.frameAck), packed: packed, version: version}
	}
}
