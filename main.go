// trmnl-joan-bridge: standalone PV3 server for Joan e-ink displays.
//
// Polls a TRMNL server for the current image, encodes it into a
// Visionect PV3 frame, and serves it to Joan over TCP:11112.
// The heartbeat loop keeps the connection alive between Joan's 3-minute hello cycles.
//
// The PV3 wire protocol — framing, message decode, frame encode, the session
// ACK — lives in package pv3. This file is the application: TRMNL polling, the
// frame cache, and the per-connection heartbeat loop of the Joan 6. The Joan 6
// Pro's connection is in pro.go, the replies to its on-device app in content.go,
// connection captures in capture.go.
//
// Configuration (env vars; flags override):
//
//	TRMNL_SERVER      TRMNL base URL (e.g. http://192.168.1.210:2300)
//	DEVICE_ID         Joan MAC address uppercase (e.g. 42:00:28:00:0D:51)
//	ACCESS_TOKEN      TRMNL device access token
//	REFRESH_INTERVAL  Fallback re-fetch interval if TRMNL omits refresh_rate (default: 60s)
//	LISTEN_ADDR       TCP address to bind (default: :11112)
//	MODEL             Panel model: joan6 (default) or joan6pro
//	CAPTURE_DIR       If set, write a hex-dump capture of every connection here
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trmnl-joan-bridge/pv3"
)

var httpClient = &http.Client{Timeout: 30 * time.Second}

func main() {
	trmnlServer := flag.String("trmnl-server", env("TRMNL_SERVER", ""), "TRMNL base URL (e.g. http://192.168.1.210:2300)")
	deviceID := flag.String("device-id", env("DEVICE_ID", ""), "Joan MAC address uppercase (e.g. 42:00:28:00:0D:51)")
	accessToken := flag.String("access-token", env("ACCESS_TOKEN", ""), "TRMNL device access token")
	refresh := flag.Duration("refresh", envDuration("REFRESH_INTERVAL", 60*time.Second), "Fallback refresh interval when TRMNL omits refresh_rate")
	addr := flag.String("addr", env("LISTEN_ADDR", ":11112"), "TCP listen address")
	captureDir := flag.String("capture-dir", env("CAPTURE_DIR", ""), "Write a hex-dump capture of every device connection to this directory")
	model := flag.String("model", env("MODEL", pv3.Panels[0].Name), "Panel model: "+panelNames())
	flag.Parse()

	if *trmnlServer == "" || *deviceID == "" || *accessToken == "" {
		log.Fatal("required: -trmnl-server, -device-id, -access-token")
	}
	panel, ok := pv3.PanelByName(*model)
	if !ok {
		log.Fatalf("unknown model %q (known: %s)", *model, panelNames())
	}
	log.Printf("model %s (%d×%d)", panel.Name, panel.W, panel.H)
	if *captureDir != "" {
		if err := os.MkdirAll(*captureDir, 0o755); err != nil {
			log.Fatalf("capture dir %s: %v", *captureDir, err)
		}
		log.Printf("capturing device traffic to %s", *captureDir)
	}

	fc := &frameStore{}
	st := &deviceStatus{}
	tc := &trmnlClient{server: *trmnlServer, deviceID: *deviceID, token: *accessToken, fallback: *refresh, status: st, panel: panel}
	log.Printf("polling TRMNL at %s (device %s)", *trmnlServer, *deviceID)
	for {
		if err := tc.refresh(fc); err != nil {
			log.Printf("initial TRMNL fetch failed: %v — retrying in 5s", err)
			time.Sleep(5 * time.Second)
			continue
		}
		if packed, _, _ := fc.load(); len(packed) == 0 {
			log.Printf("TRMNL has no image for this device yet — retrying in 10s")
			time.Sleep(10 * time.Second)
			continue
		}
		log.Printf("initial image ready")
		break
	}
	go tc.loop(fc)

	// A Joan 6 Pro's connections share one contentServer: it remembers whether
	// the app is in Custom Content across reconnects.
	var app *contentServer
	if panel.Name == pv3.Joan6Pro.Name {
		app = &contentServer{}
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen %s: %v", *addr, err)
	}
	log.Printf("listening on %s", *addr)

	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			continue
		}
		go handleConn(conn, fc, st, tc, panel, app, *captureDir)
	}
}

// handleConn serves a Joan connection for its full lifetime: it wraps the socket
// as a session and runs the heartbeat exchange policy (serve, or servePro for a
// Joan 6 Pro, whose app the shared contentServer answers). The touch handler
// advances the TRMNL playlist by re-polling. With captureDir set, the connection
// is recorded to a capture file first. A device that opens with a TLS handshake
// is logged and dropped: its firmware wants an encrypted session, which plaintext
// PV3 cannot serve, and reading it as PV3 would only report a garbled length.
func handleConn(conn net.Conn, fc *frameStore, st *deviceStatus, tc *trmnlClient, panel pv3.Panel, app *contentServer, captureDir string) {
	defer conn.Close()
	remote := conn.RemoteAddr().String()
	log.Printf("[%s] connected", remote)

	if captureDir != "" {
		rc, err := newRecordingConn(conn, captureDir)
		if err != nil {
			log.Printf("[%s] capture disabled for this connection: %v", remote, err)
		} else {
			defer rc.closeCapture()
			conn = rc
			log.Printf("[%s] capturing to %s", remote, rc.path)
		}
	}

	r := bufio.NewReader(conn)
	conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	if startsWithTLS(r) {
		log.Printf("[%s] device opened a TLS handshake: its firmware expects an encrypted connection, which plaintext PV3 cannot serve — closing", remote)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		drainTLSRecord(r)
		return
	}

	s := &netSession{conn: conn, r: r}
	onTouch := func() {
		if err := tc.refresh(fc); err != nil {
			log.Printf("[%s] touch refresh failed: %v", remote, err)
		}
	}
	if app != nil {
		// The Joan 6 Pro runs the Joan app, which must be put into Custom Content,
		// and takes one packet at a time.
		servePro(s, fc, st, panel, app, proPacing, onTouch, remote)
		return
	}
	serve(s, fc, st, panel, onTouch, remote)
}

// session is the per-connection transport the heartbeat policy needs: read the
// next PV3 message (waiting at most timeout) and write raw bytes. Two adapters
// satisfy it — netSession over a real socket, and a scripted fake in tests — so
// serve's push/ack/await logic is testable without a network. A read that times
// out before a message begins returns errIdle, and the session stays usable.
type session interface {
	read(timeout time.Duration) (pv3.Message, error)
	write(p []byte) error
}

// errIdle reports a read that timed out before any message began: the link was
// quiet for the whole timeout.
var errIdle = errors.New("no message within the timeout")

// messageTimeout bounds reading the rest of a message once its first byte came.
const messageTimeout = 30 * time.Second

// writeTimeout bounds writing one packet. A full frame is a few hundred KB, which
// a device on a live link takes in seconds; a link that died mid-write (the
// panel's Wi-Fi dropped, or a peer that stopped reading) fails the write instead
// of holding the connection's goroutine and frame until the kernel gives up. A
// variable so tests can shorten it.
var writeTimeout = time.Minute

// netSession adapts a net.Conn to session: it waits up to the timeout serve asks
// for until a message begins, then decodes one framed PV3 message. Waiting with
// Peek consumes nothing, so a timeout never leaves half a message read.
type netSession struct {
	conn net.Conn
	r    *bufio.Reader
}

func (s *netSession) read(timeout time.Duration) (pv3.Message, error) {
	s.conn.SetReadDeadline(time.Now().Add(timeout))
	if _, err := s.r.Peek(1); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, errIdle
		}
		return nil, err
	}
	s.conn.SetReadDeadline(time.Now().Add(messageTimeout))
	return pv3.ReadMessage(s.r)
}

func (s *netSession) write(p []byte) error {
	s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := s.conn.Write(p)
	return err
}

// serve runs the heartbeat exchange policy over a session, for the Joan 6 (the
// Joan 6 Pro has its own, servePro). Joan sends a Status hello every heartbeat
// (~3 min) and a touch packet when tapped. For each message: a touch calls
// onTouch (advance the playlist); a hello records the device's UUID and
// telemetry. Then we ACK. When the stored image is new we push it — as a partial
// update (only the changed rectangle, flicker-free) when we have a confirmed
// baseline of what the device currently shows and the change is small enough,
// otherwise as a full frame — and wait for Joan's image ACK. Requests (the Joan
// app's CBOR calls) get no reply.
//
// Every ACK and frame is addressed to the device's UUID, learnt from its hello;
// until then it is pv3.DefaultUUID. Frames are encoded for the panel at push time.
//
// lastDisplayed is the packed framebuffer the device has actually rendered; it is
// updated only on an image ACK and is local to the connection (nil at the start).
// So the first push of any connection is full, a reconnect re-syncs with a full,
// and a partial is only ever diffed against a frame we know the device shows.
// Likewise an image counts as delivered only once it is ACKed, so a push the
// device never confirmed is retried on its next hello. Returns when a session read
// fails (disconnect).
func serve(s session, fc *frameStore, st *deviceStatus, panel pv3.Panel, onTouch func(), remote string) {
	var lastDisplayed []byte
	id, known := pv3.DefaultUUID, false

	for {
		msg, err := s.read(5 * time.Minute)
		if err != nil {
			log.Printf("[%s] disconnected: %v", remote, err)
			return
		}
		switch m := msg.(type) {
		case pv3.Touch:
			log.Printf("[%s] touch (%d,%d) → advancing playlist", remote, m.X, m.Y)
			onTouch()
		case pv3.Hello:
			if !m.UUID.IsZero() && (!known || m.UUID != id) {
				id, known = m.UUID, true
				log.Printf("[%s] device %s", remote, id)
			}
			if m.Telemetry != nil {
				st.update(*m.Telemetry)
			}
		case pv3.Request:
			log.Printf("[%s] app request (%d bytes) — not served", remote, m.Len)
			continue
		case pv3.Unknown:
			log.Printf("[%s] unrecognised message, type %d (%d bytes)", remote, m.Type, m.Len)
		}

		packed, version, isNew := fc.load()
		if len(packed) == 0 {
			log.Printf("[%s] no frame ready", remote)
			return
		}

		ack := pv3.SessionACK(id)
		if err := s.write(ack); err != nil {
			log.Printf("[%s] write ack: %v", remote, err)
			return
		}
		if !isNew {
			log.Printf("[%s] heartbeat ACK", remote)
			continue
		}

		// A re-poll of identical content (TRMNL bumps the frame every interval):
		// the device already shows it, so don't repaint.
		if lastDisplayed != nil && bytes.Equal(packed, lastDisplayed) {
			fc.markSent(version)
			log.Printf("[%s] image unchanged — heartbeat ACK", remote)
			continue
		}

		frame, mode := encodeFor(panel, lastDisplayed, packed, id)
		if err := s.write(frame); err != nil {
			log.Printf("[%s] write frame: %v", remote, err)
			return
		}
		log.Printf("[%s] pushed %s frame (%d bytes)", remote, mode, len(ack)+len(frame))

		// Joan replies with an image ACK ~1.6s after rendering the frame. The ACK
		// confirms the device now shows this framebuffer — the baseline for the
		// next partial — and only then is the image delivered. A missed ACK returns
		// (disconnect), so the next connection re-pushes it as a full frame.
		reply, err := s.read(15 * time.Second)
		if err != nil {
			log.Printf("[%s] no image ACK after push: %v", remote, err)
			return
		}
		if _, ok := reply.(pv3.ImageAck); ok {
			lastDisplayed = packed
			fc.markSent(version)
			log.Printf("[%s] image ACK received", remote)
		} else {
			log.Printf("[%s] post-push: expected image ACK, got %T", remote, reply)
		}
	}
}

// encodeFor encodes packed for the device: a partial update when there is a
// confirmed baseline (prev, what the device shows), the panel takes partials and
// the change is small enough, otherwise a full frame. mode names which, for
// logging.
func encodeFor(panel pv3.Panel, prev, packed []byte, id pv3.UUID) (frame []byte, mode string) {
	if prev != nil && !panel.FullFramesOnly {
		if frame, ok := panel.EncodePartial(prev, packed, id); ok {
			return frame, "partial"
		}
	}
	return panel.EncodeFrame(packed, id), "full"
}

// deviceStatus holds the latest battery/signal readings parsed from Joan's
// Status hello, for forwarding to TRMNL on the next /api/display poll.
type deviceStatus struct {
	mu         sync.Mutex
	valid      bool
	voltageMv  int
	rssiMag    int // magnitude; actual RSSI is negative (dBm)
	batteryPct int
}

// update stores the latest telemetry, dropping implausible readings so we never
// forward garbage to TRMNL — a header that fails validation makes the
// /api/display action return 404 and Joan would get no image. The ranges were
// confirmed against the device's own readout (2000–5000 mV, RSSI ≤ 120).
func (d *deviceStatus) update(t pv3.Telemetry) {
	if t.VoltageMv < 2000 || t.VoltageMv > 5000 || t.RSSIMag > 120 || t.BatteryPct > 100 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.valid, d.voltageMv, d.rssiMag, d.batteryPct = true, t.VoltageMv, t.RSSIMag, t.BatteryPct
}

// setHeaders adds the telemetry headers TRMNL expects, in its units:
// Battery-Voltage in volts, RSSI in dBm (negative), Percent-Charged 0..100.
// No-op until a plausible hello has been parsed. The unit conversions live here,
// next to the readings they describe, rather than leaking into the HTTP client.
func (d *deviceStatus) setHeaders(h http.Header) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.valid {
		return
	}
	h.Set("Battery-Voltage", strconv.FormatFloat(float64(d.voltageMv)/1000, 'f', 3, 64))
	h.Set("RSSI", strconv.Itoa(-d.rssiMag))
	h.Set("Percent-Charged", strconv.FormatFloat(float64(d.batteryPct), 'f', 1, 64))
}

// trmnlClient polls a TRMNL /api/display endpoint for the current image URL
// and refresh rate, then fetches the image and encodes it for Joan.
type trmnlClient struct {
	mu       sync.Mutex // serializes refresh (poll loop + touch handler both call it)
	server   string
	deviceID string
	token    string
	fallback time.Duration // the configured poll interval, while TRMNL gives no refresh_rate
	rate     atomic.Int64  // TRMNL's last refresh_rate as a time.Duration, 0 if it gave none
	status   *deviceStatus
	panel    pv3.Panel // the panel images are sized and packed for
}

type displayResponse struct {
	ImageURL    string `json:"image_url"`
	RefreshRate int    `json:"refresh_rate"` // seconds; 0 means use fallback
}

// maxRefresh caps the refresh_rate TRMNL may set, so that a huge value neither
// stops the polling for days nor overflows time.Duration.
const maxRefresh = 24 * time.Hour

// refreshRate converts TRMNL's refresh_rate in seconds to a duration, capped at
// maxRefresh; 0 for none (0 or negative).
func refreshRate(seconds int) time.Duration {
	switch {
	case seconds <= 0:
		return 0
	case seconds >= int(maxRefresh/time.Second):
		return maxRefresh
	}
	return time.Duration(seconds) * time.Second
}

// interval is the poll cadence: TRMNL's last refresh_rate, or the configured
// fallback while it gave none; at least a second.
func (tc *trmnlClient) interval() time.Duration {
	d := time.Duration(tc.rate.Load())
	if d <= 0 {
		d = tc.fallback
	}
	return max(d, time.Second)
}

func (tc *trmnlClient) refresh(fc *frameStore) error {
	tc.mu.Lock()
	defer tc.mu.Unlock()

	req, err := http.NewRequest("GET", tc.server+"/api/display", nil)
	if err != nil {
		return err
	}
	req.Header.Set("ID", tc.deviceID)
	req.Header.Set("Access-Token", tc.token)
	// Panel resolution is a fixed device fact TRMNL persists and uses for
	// render sizing. Constant integers, so always valid.
	req.Header.Set("Width", strconv.Itoa(tc.panel.W))
	req.Header.Set("Height", strconv.Itoa(tc.panel.H))
	// Report our poll cadence (the refresh_rate TRMNL last gave us, or the fallback).
	req.Header.Set("Refresh-Rate", strconv.Itoa(int(tc.interval().Seconds())))
	// Forward the latest device telemetry (deviceStatus owns the units and the
	// TRMNL header contract); a no-op until a hello has been parsed.
	if tc.status != nil {
		tc.status.setHeaders(req.Header)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("TRMNL returned %s", resp.Status)
	}

	var dr displayResponse
	if err := json.NewDecoder(resp.Body).Decode(&dr); err != nil {
		return err
	}
	// Every response sets the cadence; one without a refresh_rate falls back to
	// the configured interval.
	tc.rate.Store(int64(refreshRate(dr.RefreshRate)))
	if dr.ImageURL == "" {
		return nil // no new image
	}

	// Rewrite image_url host to match configured server (TRMNL may return its
	// local hostname which won't resolve inside a container).
	imageURL := tc.rewriteHost(dr.ImageURL)
	log.Printf("TRMNL image_url=%s refresh_rate=%ds", imageURL, dr.RefreshRate)
	packed, err := tc.fetchFrame(imageURL)
	if err != nil {
		return err
	}
	fc.set(packed)
	return nil
}

// rewriteHost replaces the host in rawURL with the host from tc.server so that
// URLs containing TRMNL's local hostname (e.g. umbrel.local) resolve correctly
// inside containers that lack mDNS.
func (tc *trmnlClient) rewriteHost(rawURL string) string {
	base, err := url.Parse(tc.server)
	if err != nil {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.Scheme = base.Scheme
	u.Host = base.Host
	return u.String()
}

// fetchFrame downloads the image at url and returns it packed for the panel. It
// lives here because turning a TRMNL poll into a framebuffer is the client's job;
// frameStore just holds the result, and serve encodes it per device at push time.
func (tc *trmnlClient) fetchFrame(url string) (packed []byte, err error) {
	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("image fetch returned %s", resp.Status)
	}
	img, _, err := image.Decode(resp.Body)
	if err != nil {
		return nil, err
	}
	return tc.panel.Pack(img), nil
}

func (tc *trmnlClient) loop(fc *frameStore) {
	for {
		time.Sleep(tc.interval())
		if err := tc.refresh(fc); err != nil {
			log.Printf("TRMNL refresh failed: %v", err)
			continue
		}
		log.Printf("image updated")
	}
}

// frameStore holds the current image as its packed framebuffer: serve encodes it
// as a full frame, or diffs it against what the device last displayed to build a
// partial update, addressed to the connected device. Tracks delivery state for
// heartbeats. Pure storage — no HTTP, no image decoding.
type frameStore struct {
	mu      sync.Mutex
	packed  []byte
	version uint64
	sent    uint64
}

// set stores the packed framebuffer as current, and bumps the version so the next
// heartbeat treats it as new (until markSent records that version delivered).
func (fc *frameStore) set(packed []byte) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.packed = packed
	fc.version++
}

// load returns the current packed framebuffer, the version, and whether it's
// undelivered. Does NOT mark it delivered — call markSent(version) once the device
// confirmed it.
func (fc *frameStore) load() (packed []byte, version uint64, isNew bool) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.packed, fc.version, fc.version > fc.sent
}

// markSent records version as delivered. Only advances fc.sent, never rolls back.
func (fc *frameStore) markSent(version uint64) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if version > fc.sent {
		fc.sent = version
	}
}

// panelNames lists the known panel models for help and error text.
func panelNames() string {
	names := make([]string, len(pv3.Panels))
	for i, p := range pv3.Panels {
		names[i] = p.Name
	}
	return strings.Join(names, ", ")
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
