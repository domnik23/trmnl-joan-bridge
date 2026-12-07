# Context — domain glossary

The shared language of trmnl-joan-bridge. Definitions only — no implementation detail
(wire offsets and byte layouts live in [`docs/`](docs/)). When code names a type
or module after one of these terms, it means *this*.

## PV3

The Visionect device wire protocol Joan panels speak over TCP. The shim
reimplements the device-facing side of PV3 so the panel needs no Visionect
cloud. Everything Joan sends or receives on the socket is a PV3 **Message** or a
PV3 **Frame**.

## Message

One thing Joan sends *to* the shim on its connection. Exactly one of:

- **Hello** — the status heartbeat Joan sends roughly every 3 minutes. Carries
  device telemetry (battery, signal, charge).
- **Touch** — a single screen-tap event, carrying panel coordinates. The shim
  treats any tap as "advance the playlist".
- **Image ACK** — Joan's acknowledgement that it rendered a pushed **Frame**. A
  Joan 6 Pro sends the same kind of acknowledgement for each reply to a
  **Request**; it names the packet it acknowledges, and only one naming the
  Frame means the Frame is shown.
- **Request** — an app-level request from a panel running the on-device Joan
  app (the Joan 6 Pro), such as an HTTP call it wants the server to make for it.
  The shim proxies none of them. On a Joan 6 Pro it answers the few that put the
  app into **Custom Content**, and everything else with a 404.
- **Unknown** — a well-formed but unrecognised message; carried, not an error.

A read failure or a desynced stream is *not* a Message — it is an error.

## Model

The kind of Joan panel the shim drives (`joan6`, `joan6pro`), chosen per shim
instance. A model fixes the panel's native pixel grid and how an image maps onto
its scan order; the PV3 framing around the pixels is the same for every model.

## Custom Content

The Joan app's mode in which it leaves the screen to frames the server pushes
(the thin-client model the shim serves). The app enters it when its room query
says so, then asks the server to render for it (`vss://engine`). Until then the
app paints its own screen over any **Frame**, so on a Joan 6 Pro the shim pushes
nothing before the app has started Custom Content. The mode outlasts a
connection: when the Pro reconnects, the shim pushes the Frame again without
waiting for the app's next engine request. The Joan 6 Pro takes one
acknowledged packet at a time, so replies and Frames go out one after the other,
each once the one before is acknowledged.

## Device UUID

The 16-byte identity a panel puts in every packet. The shim learns it from the
panel's **Hello** and addresses every **Session ACK** and **Frame** to it.

## Frame

A rendered image encoded for the panel and wrapped for PV3 delivery. A **full
frame** carries the whole screen (1024×758 on the Joan 6); a **partial update**
carries only a changed rectangle. The shim pushes a Frame on first contact and whenever the
image changes — a partial when it can, a full frame otherwise. The Joan 6 Pro
gets full frames only: partials landed in the wrong place on it.

## Partial update

A Frame that repaints only the rectangle that changed since the device's last
rendered image, instead of the whole screen; the panel composites it with a fast,
flicker-free e-ink refresh. The shim sends one when it has a confirmed baseline of
what the device shows and the change is small enough, otherwise a full frame. See
[`docs/partial-updates.md`](docs/partial-updates.md).

## Dirty rectangle

The bounding box of the pixels that changed between the device's current image and
the next one — the region a **Partial update** paints. Found by diffing the two
packed framebuffers. A whole-screen or empty diff has no usable dirty rectangle, so
the shim falls back to a full Frame.

## Session ACK

The reply the shim sends to a Joan **Hello** to (re)establish the session before
any **Frame**, addressed to the panel's **Device UUID** and carrying the hello's
packet ID.

## Heartbeat

Joan's ~3-minute **Hello** cadence. Between heartbeats the connection is idle;
the shim keeps it open and answers each Hello with a Session ACK (plus a Frame
when the image is new).

## Playlist

The ordered set of screens TRMNL rotates through. Each TRMNL poll advances
it, so a **Touch** — which triggers an extra poll — shows the next screen.

## Telemetry

The device-health readings carried in a **Hello** (battery voltage, signal
strength, charge percent) that the shim forwards to TRMNL so they appear on
its device dashboard.
