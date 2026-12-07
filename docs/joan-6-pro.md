# Joan 6 Pro

**Status: experimental, working.** With `MODEL=joan6pro` the shim shows TRMNL
images on a Joan 6 Pro: it reads the Pro's compressed hello, puts the Joan app
that runs on the device into its **Custom Content** mode, and then pushes frames
for the 758×1024 portrait grid. The app leaves a pushed frame on screen and
forwards touches. Unconfirmed: the column scan start (`ColStart` 340), whether
the frame stays up over hours, the push after a reconnect, and touch handling
([Open questions](#open-questions)).

Everything below comes from one Joan 6 Pro (app 6.2.10, `org.visionect.joan`;
firmware 8.4.4603; hardware 13.1.6.1): its connections to the shim, captured with
`CAPTURE_DIR`, its serial console, the Joan app's source as stored on the device,
and the public VSS gateway binary. A second Pro connected to the Joan cloud was
used for read-only comparison.

## How the shim drives it

1. **Hello.** The Pro sends its status hello LZ4-compressed. The shim inflates
   it, reads UUID and telemetry as for the Joan 6, and answers with a Session
   ACK that echoes the hello's packet ID.
2. **Custom Content.** The Joan app sends its HTTP calls through the server as
   CBOR requests. The shim answers the three that switch the app to Custom
   Content and every other one with a 404; it proxies none
   ([The Joan app and Custom Content](#the-joan-app-and-custom-content)).
3. **Frames.** Once the app has asked for rendering (`POST vss://engine`) the
   shim pushes the current frame in full, then each new image as a full frame
   too (`FullFramesOnly`; [Partial updates](#partial-updates)).
   `DELETE vss://engine` stops the pushing. After a reconnect the shim pushes
   the frame again right away ([Reconnects](#reconnects)).
4. **One packet at a time.** Every reply and frame waits for the device's ACK of
   the one before it, and a frame also waits for the link to be quiet
   ([One packet at a time](#one-packet-at-a-time)). This is `servePro` in
   `pro.go`; the Joan 6 keeps `serve` in `main.go`.

## What the device sends

- **Plaintext PV3**, the same transport as the Joan 6. No TLS, despite the
  vendor spec's "TLS 1.3 between device and hosting server".
- **A compressed hello.** The outer header's compression word (bytes 8..12) is
  `1`, where the Joan 6 sends `0`. The body is laid out the way VSS sends a
  Session ACK: a 20-byte ImageHeader with `NrPrimitives = 0`, `Options` = the
  LZ4 length and `PayloadLength` = the inflated length (748), a 4-byte zero
  prefix, then one LZ4 block. Inflated, it is an ordinary hello packet: the
  36-byte DataHeader (type 3), then the key-value list
  [status-hello.md](status-hello.md) describes. The Pro keeps its connection
  open and numbers its heartbeat hellos from 1 on.
- **CBOR requests (packet type 12)**, sent uncompressed: HTTP calls the app
  wants the server to make for it, e.g. to the Joan cloud's room-booking API,
  with the device's bearer token in an `Authorization` header and battery/RSSI
  as `X-DEVICE-*` headers ("AC-VisionectOkular" in the User-Agent). Captures of
  them contain that token; keep them private.
- **Debug uploads**, also as CBOR requests: the app asks the server to `POST` its
  state to a Visionect debug endpoint: its virtual DOM, touch zones, timers,
  status keys, versions, its recent requests and its local storage, **including
  its access and refresh tokens**. The shim never forwards a request, so none of
  this leaves the network; a shim that ever proxied requests would have to filter
  these.
- **ACKs (type 1)** of every reply and frame the shim sends, naming the packet
  they acknowledge.
- **Touches (type 6)**, once the app is in Custom Content.

## Hello keys that differ from the Joan 6

| key | Joan 6 | Joan 6 Pro | meaning |
| --- | --- | --- | --- |
| 18, 21 | 2775 | 4603 | firmware build |
| 38, 39 | 1024, 758 | **758, 1024** | panel width, height (native grid) |
| 60, 61 | 130988, 130988 | 67108864, 55545856 | filesystem sizes (which is free and which total is unclear: on the Pro key 60 is the larger) |
| 76–80 | — | `org.visionect.joan` | app ID, as 4-byte ASCII chunks |

Battery (10), temperature (12), RSSI (13) and voltage (34) sit under the same
keys, so telemetry forwarding works unchanged once the hello is inflated. The
app's TCLV table names two more: `ImagePushAllowed` (54) and `JseStatus` (62),
1 and 0 in every Pro hello seen.

## Geometry

**The physical panel is 1024×758**, the size of the Joan 6's. The firmware runs
it portrait (`display_ext_conf_get`: `Landscape mode 0`) and rotates every image
by 90° onto it (`EPD: Rotate by 90deg` in the log), which is why the device
reports and the shim encodes 758×1024.

A video of a restart showed a pushed frame (Terminus's welcome screen) for about
3 s before the app painted over it, which settled the geometry:

- **Rotation 0 is right.** The text is upright and not mirrored, with the device
  standing portrait and the printed Joan logo on the bezel below the screen, the
  way the app's own screen shows.
- **The rows are 758 px long.** Text lines are straight, not sheared.
- **The columns were shifted by 339±5 px** to the right, with wrap-around: the
  title ran off the right edge and continued at the left one, centred at x≈718
  instead of 379. With `ColStart` 0, packed pixel 0 lands on screen column ≈339,
  so the controller's scan starts there: `pv3.Joan6Pro` uses 340, the nearest
  even value (partial updates shift by whole bytes).
- **No vertical shift is visible** at that scale, but a thin horizontal line
  shows one: left of column 340 it sits one pixel lower. The controller scans
  the framebuffer as one run, so the columns the shift wraps around come from
  the previous packed row. `pv3.Joan6Pro` sets `ScanCarry`: those columns are
  packed from the next source row.
- **The pixel order within a byte is the Joan 6's reversed.** With the left
  pixel in the high nibble every pixel pair shows swapped: diagonal edges get a
  2 px sawtooth, thin strokes split (the "I" in a logo turns into two bars) and
  small text looks hollow, while flat areas look fine. `pv3.Joan6Pro` sets
  `LowNibbleLeft`. Both facts come from a photo of a rendered room screen and a
  simulation of the two orders; `TestPackShowsSourceOnScreen` encodes the model.

**Partial updates.** Partials, confirmed on the Joan 6, landed in the wrong
place on the Pro. A photo of a room screen after a few image changes showed a
mosaic: the header, the divider and the date lines in place, but "Busy", its
"until" line and the meeting titles shifted about 45 px to the left, their cut-off
start showing at the right ("usy … B"), next to fragments of earlier images.
The wrap-around stayed within the text margins, i.e. within the changed
rectangle; a full frame wraps at the screen edges. So the Pro places a partial's
rectangle, or the pixels within it, differently from the Joan 6, probably
because its firmware rotates the portrait framebuffer onto the landscape panel.
`pv3.Joan6Pro` sets `FullFramesOnly`: every new image goes out as a full frame,
with the flash of a full refresh. `EncodePartial` does not model `ScanCarry`
either: screen columns left of `ColStart` would come out one row off.

**A landscape image is stretched.** Terminus renders this device as a 4:3
*landscape* screen: the `screen--joan_6_pro` model is 1040×780 CSS px at pixel
ratio 0.7692, i.e. 800×600. `Pack` scales any source to the panel's grid without
keeping the aspect ratio, so the landscape image is squeezed into the 758×1024
portrait grid. Either Terminus renders portrait (then Rotation 0 fits) or the
device is used lying on its side (then the landscape image needs Rotation 90 or
270, depending on which side the bezel logo is).

## The Joan app and Custom Content

The Joan app (`/app/app.js`, a webpack bundle run by the firmware's Duktape JS
engine) normally paints its own screen. The firmware does render a pushed frame
(`Image transfer pending` … `Display updated!`, then the image ACK), but the
app's next render (`display update id: 0x00000000`) clears it. The app can hand
the screen to the server, though.

**Requests and responses.** The app sends each HTTP request as a CBOR packet
(type 12) whose packet ID identifies the request. The payload is a CBOR map
`{type: <method>, header: {"Content-Type": …, "User-Agent": "AC-VisionectOkular-1",
…}, url, body?}`. The device ACKs a reply with the same packet ID (a type-1
packet, console `make packet type=1, id=N`) and hands it to the app, which
decodes it as a CBOR map `{status, header, body, url, type}`: header names are
compared upper-case, `application/json` bodies are parsed as JSON, `image/bmp`
and `text/plain` are passed through, an optional `X-Time-Offset` sets the clock.
Unanswered requests time out after 30 s, are re-queued once and then fail; the
app then shows an error on its Loading screen and, sooner or later, restarts the
device.

**The reply on the wire**, from the public VSS gateway (`visionect-server-v3`,
`packet.CBOR` and `ac.createCBORPacket`): after the DataHeader a type-12 packet
carries a 12-byte CBOR header `[AppID:u32][Flags:u32][Length:u32]`, then the
CBOR. The app's requests have it (AppID = the app's request ID, e.g. 1001;
Flags 0), and VSS answers in the same layout: a type-12 packet with the
request's packet ID, a CBOR header echoing the request's AppID, Flags 0, and the
map `{url, type, status, header, body}`, the body a text string for
`application/json` and `text/plain` and a byte string otherwise.

**Custom Content mode.** When the room query's JSON answer has
`customContent: true` (and the firmware build is at least 4358), the app stays
on its `/loading` route and:

1. gets a session cookie: `POST <API root>/session/`, expecting a `Set-Cookie`
   header with a `sessionid=…` entry;
2. starts a VSS rendering session: `POST vss://engine` with the JSON body
   `{backend: "HTML", url: "<portal>/uuid/<UUID>/", width, height, headers:
   {"set-cookie": <cookie>}, display_crc}`: it asks the server to render a web
   page and push the frames, the thin-client model the shim implements;
3. repeats the engine POST, each time followed by the room query: every 5 min
   on the device (its source reads like every 20 s, but no such interval shows
   on the panel). Neither redraws the screen once the app is in the mode. On
   leaving the mode, i.e. its `/loading` route, it sends `DELETE vss://engine`
   (its HTTP helper `end()` uses the method DELETE).

In this mode the app no longer renders over a pushed frame and forwards touches
to the server (`VNCT.sendTouch`, type-6 packets).

**What the shim answers** (`content.go`): the room query with
`{"customContent":true}`, the session request with a `sessionid` cookie,
`POST` and `DELETE vss://engine` with 200, and every other request with a 404.
Every reply is logged as `app <method> <URL without query> → <status>`.

## One packet at a time

The Pro takes one acknowledged packet at a time. A frame written right behind
the reply to `POST vss://engine` stalled its receiver, three times in a row: the
device ACKed the reply, then logged nothing for 10 s, then `PV2 RX: timeout
callback`, `Freeing unprocessed packet` twice, `PV2 RX: getting data failed (1)`
and `PV2 Err (6)`, and dropped the connection. Only then did the app see the
engine reply, and its own next request left the device only after the stall.
The same frame bytes were taken at boot, when no reply was pending.

So `servePro` keeps one packet the device ACKs in flight:

- a reply waits for the ACK of the packet before it; requests that arrive
  meanwhile queue up and are answered in order;
- a frame waits for the ACK of the last reply and for 1.5 s of silence on the
  link (the app often sends its next request within 50 ms of a reply);
- an ACK counts only if it names the awaited packet: a reply's ID, or for a
  frame `pv3.FrameID` (447214003, the ID in the frame preamble). The device's
  ACKs of replies are not image ACKs and get no answer;
- a missing ACK (15 s for a reply, a minute for a frame) drops the connection;
- once Custom Content runs, the shim looks for a new image every 3 s while the
  link is quiet.

With this the frame arrives 1.7 s after the engine start and is shown
(`Image transfer pending`, `Display updated!`, `make packet type=1,
id=447214003`).

The Session ACK, the response to the device's own hello, goes out at once and
echoes the hello's ID (`pv3.SessionACKFor`): answered with ID 1, a heartbeat
hello with ID 2 times out (`Control packet timeout (id=2)`) and the device drops
the connection. The Joan 6 keeps ID 1, what VSS sent it.

## Reconnects

The Pro drops its connection now and then: twice in the first 40 minutes of
Custom Content, both times shortly after touches, while the shim fetched the
next TRMNL image in its touch handler and read nothing (not proven to be the
cause). The app then reconnects on its own.

After a reconnect the app redraws its screen (two renders as the link comes
back), and its next engine POST may be minutes away: in the one reconnect seen,
its first room query came after 4 min, took it back to its `/loading` route (a
full redraw) and the engine POST followed 15 s later. Only then did the frame
come back.

So the shim keeps whether the app is in Custom Content across connections (one
`contentServer` per bridge, set by the engine POST, cleared by DELETE) and, on a
connection that finds the app in it:

- pushes the frame in full once the hello is answered and the link is quiet;
- pushes it in full again on the connection's first engine POST, which follows
  the room query that redraws the screen. Later engine POSTs push nothing.

A bridge that restarts knows nothing of the app and waits for its engine POST
(up to 5 min) or a touch: the app forwards touches only in Custom Content
(`handleTouch` checks for it), so a touch starts the pushing as well.

A touch runs the TRMNL fetch in the background, so hellos and requests are
answered while it runs. Touches that come meanwhile are ignored; the new image
goes out at the next 3 s poll.

## Serial console

The Pro has a serial console (USB serial, 115200 8N1; on macOS use the
`/dev/cu.usbserial-*` device). Enter gives a `> ` prompt and `help` lists the
commands; the firmware's debug log runs on the same line. Read-only commands
worth knowing:

| command | shows |
| --- | --- |
| `fw_version_get` | firmware 8.4.4603, `HW: VtabletAC v1.6, BOM: 1, APP: AC`, `EPD: 6.0",1024x758` |
| `display_ext_conf_get` | `EPD count 1`, `Landscape mode 0`, `Align horizontally 0`, `Rotate 180 deg 1`, `Reverse order 0` |
| `server_tcp_get`, `server_hb_get` | the server address and port, heartbeat interval (3 min) |
| `tls_config_get` | TLS disabled |
| `conn_state_get`, `uptime`, `task_list` | `tcp open`; `pv2_receiver_task` and `jse` (the JS engine) as separate tasks |
| `fs_ls` | the Joan app (`/app/app.js`, 720 KB, fonts, bitmaps including landscape variants) and its stored tokens |

Avoid `wifi_conf_get` and `wifi_eap_conf_get` in logs that leave the machine:
they print the network credentials. `jse_eval <JS>` evaluates JavaScript in the
app's engine; an uncaught error there makes the app restart the device, so wrap
anything in `try`/`catch`. Do not run `jse_upgrade` ("Halt the JS Engine" and
"Upgrade the JS application" share the name): an app upgrade without the Joan
cloud could leave the app broken.

**Landscape** would be `display_ext_conf_set <EPD count> <landscape mode>
<horizontal align> <rotate 180> <reverse order>` (now `1 0 0 1 0`): landscape
mode 1 would presumably make the grid 1024×758, matching the landscape image
Terminus renders. Untested: whether the hello then reports 1024×758, how the
column start moves, and whether a set takes effect without `flash_save`.

## Render backend switching

The app can switch the firmware out of the app: `VNCT.changeBackend("HTML")`.
It does so only when its server is one of Joan's own gateways (an IP allowlist,
`shouldChangeBackend`), the room answer lists the feature flag
`device.renderBackendSwitching.isEnabled` with Custom Content on, and
`GET <API root>/repair/` answers 204. The VSS gateway has the server side of
it: `pv3Connection.stopJSE` sends a parameter packet with TCLV 162 and then
`TCLV_ID_REBOOT` (91), and there are `restartJSE` and `updateRenderer`. With the
shim's address not on the allowlist the app does not switch on its own. Calling
`VNCT.changeBackend("HTML")` from the console would probably turn the Pro into a
plain thin client like the Joan 6; untried, since Custom Content works, the
call changes the device's configuration, and it is not known how to switch back.

## Firmware variants

Visionect's public firmware release notes (newest 7.3.4358) speak of a
"Joan 6 pro thin-client firmware" (7.2.4327) and of a JS application API for apps
that run on the device. This unit's firmware 8.4.4603 is not in that list; it
reports `APP: AC`, runs the Joan app on the device and uses the server as its
HTTP proxy.

## Open questions

1. Does the frame stay up over hours, and does the push after a reconnect hold
   (or does the app redraw over it before its first engine POST)? On one
   connection it stayed up for about 20 min, through a new image.
2. `ColStart` 340 is measured, not confirmed. A frame with content up to the
   left and right edges confirms it to the pixel.
3. Portrait or landscape: which orientation the Pro is meant to be used in, and
   so whether Terminus, the shim's Rotation or the device's landscape mode
   changes. The app reports its `width` and `height` in the engine POST.
4. Touch: the shim reads the app's forwarded touches as **Touch** and advances
   the playlist; not yet confirmed end to end, nor are the coordinates in
   portrait.
5. Partial updates: how the Pro places a partial's rectangle. A test partial
   with a known pattern (e.g. one full-width band of rows, then one narrow box)
   would show it; until then the Pro gets full frames only.

## Bringing it up

```bash
docker build -t trmnl-joan-bridge:dev .
docker run --rm -p 11112:11112 \
  -v "$PWD/captures:/captures" -e CAPTURE_DIR=/captures \
  -e MODEL=joan6pro \
  -e TRMNL_SERVER=... -e DEVICE_ID=... -e ACCESS_TOKEN=... \
  trmnl-joan-bridge:dev
```

In the log, `device <UUID>` confirms the hello was read, `app GET …/rooms/ → 200`
and `app POST vss://engine → 200` that the app took the replies,
`Joan app started Custom Content` that it switched, and `image ACK received`
after `pushed full frame` that the panel shows the frame.
