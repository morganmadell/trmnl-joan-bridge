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
  the **Device UUID**, packet ID, and device **Telemetry** (battery, signal,
  charge).
- **Touch** — a single screen-tap event, carrying raw panel coordinates. The
  TRMNL adapter treats any tap as "advance the playlist"; other consumers can
  route coordinates to regions or actions.
- **Image ACK** — Joan's acknowledgement that it rendered a pushed **Frame**,
  carrying the acknowledged packet ID.
- **Unknown** — a well-formed but unrecognised message; carries its packet type
  and unpacked bytes so downstream callers can handle hardware-specific packet
  types without modifying `pv3`.

A read failure or a desynced stream is *not* a Message — it is an error.

## Panel (Model)

One Joan hardware model's display geometry and scan layout (dimensions,
rotation, column scan offset, and optional 4-bit pixel quantization). The PV3
wire framing around the pixels is shared across models.

## Device UUID

The 16-byte identity a panel carries in every packet's DataHeader. The shim
learns it from the panel's **Hello** and addresses every **Session ACK** and
**Frame** to it.

## Frame

A rendered image encoded for a **Panel** and wrapped for PV3 delivery. A **full
frame** carries the whole screen (1024×758 on the Joan 6); a **partial update**
carries only a changed rectangle. The shim pushes a Frame on first contact and
whenever the image changes — a partial when it can, a full frame otherwise.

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
