package main

import (
	"net/url"
	"strings"
	"sync/atomic"

	"trmnl-joan-bridge/pv3"
)

// contentServer answers the on-device Joan app (the Joan 6 Pro) just enough to
// put it into Custom Content mode, in which it leaves the screen to the frames
// the shim pushes. The app's flow, read from its source (docs/joan-6-pro.md):
//
//  1. Its room query (GET …/rooms/…) answered with {"customContent": true}
//     switches it to Custom Content: it stays on its Loading screen.
//  2. It fetches a session cookie: POST …/session/, taking a sessionid entry
//     from Set-Cookie.
//  3. It asks the server to render for it: POST vss://engine, repeated (every
//     5 min on the device, each time followed by a room query), and DELETE
//     vss://engine (its HTTP helper end()) when it leaves the mode.
//
// Every other request gets a 404. The shim proxies nothing, so no request (they
// carry the app's tokens) ever leaves the connection.
//
// One contentServer serves all of a bridge's connections: it remembers whether
// the app was in Custom Content, which a reconnect does not tell (the app sends
// its next engine request on its own schedule, minutes later).
type contentServer struct {
	active atomic.Bool // the app's last engine request was a POST, or it forwarded a touch
}

// contentEvent is what answering a request means for the screen.
type contentEvent int

const (
	contentNone    contentEvent = iota
	contentStarted              // the app asked for rendering: pushed frames now stay
	contentEnded                // the app left Custom Content and paints its own screen
)

const engineURL = "vss://engine"

// sessionCookie is the Set-Cookie value for the session request. The app splits
// the header on ", " and keeps a sessionid entry together with the piece after
// it, so the comma in the expiry date keeps the cookie whole.
const sessionCookie = "sessionid=trmnl-joan-bridge; expires=Fri, 01 Jan 2038 00:00:00 GMT; Path=/"

// answer returns the reply to req and what it means for the screen.
func (c *contentServer) answer(req pv3.Request) (pv3.Response, contentEvent) {
	if req.URL == engineURL {
		ok := pv3.Response{Status: 200, ContentType: "text/plain"}
		switch req.Method {
		case "POST":
			c.active.Store(true)
			return ok, contentStarted
		case "DELETE":
			c.active.Store(false)
			return ok, contentEnded
		}
		return ok, contentNone
	}

	path := urlPath(req.URL)
	switch {
	case req.Method == "GET" && strings.Contains(path, "/rooms/"):
		return jsonResponse(200, `{"customContent":true}`), contentNone
	case req.Method == "POST" && strings.HasSuffix(path, "/session/"):
		r := jsonResponse(200, `{}`)
		r.Header = map[string]string{"Set-Cookie": sessionCookie}
		return r, contentNone
	}
	return jsonResponse(404, `{"detail":"Not served by trmnl-joan-bridge.","code":"not_found"}`), contentNone
}

// inContent reports whether the app was in Custom Content when last heard.
func (c *contentServer) inContent() bool { return c.active.Load() }

func jsonResponse(status int, body string) pv3.Response {
	return pv3.Response{Status: status, ContentType: "application/json", Body: []byte(body)}
}

// urlPath is the path of a request URL, or "" if it does not parse.
func urlPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Path
}

// logURL is a request URL without its query, for logging.
func logURL(raw string) string {
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		return raw[:i]
	}
	return raw
}
