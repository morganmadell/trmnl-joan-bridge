// Package pv3 reimplements the device-facing side of the Visionect PV3 wire
// protocol for Joan e-ink panels: decoding the messages a panel sends
// (ReadMessage), encoding full and partial frames (Panel.EncodeFrame,
// Panel.EncodePartial), and building the Session ACK. Every byte offset and
// block-layout fact lives behind this package's interface — callers deal in
// Panels, UUIDs, typed Messages, and []byte frames, never in offsets.
package pv3

import (
	"encoding/hex"
	"fmt"
	"image"
	"strings"
)

// Panel describes one Joan hardware model's display geometry and scan layout.
// The PV3 wire framing around the pixels is shared across models; callers with
// different hardware supply a Panel value (either a built-in preset or custom).
type Panel struct {
	// Name is the CLI/config identifier for this model (e.g. "joan6").
	Name string
	// W and H are the native panel dimensions in pixels (as the device reports
	// in its hello and as callers report to servers like TRMNL).
	W, H int
	// Rotation is the clockwise rotation in degrees (0, 90, 180, 270) applied
	// to source images before packing, matching the panel's scan orientation.
	Rotation int
	// ColStart is the controller's hardware column scan start in pixels: packed
	// byte 0 of each row maps to this screen column. Must be even because
	// partial updates shift by whole packed bytes (ColStart/2).
	ColStart int
	// Quantize optionally converts the rotated, scaled W×H NRGBA image into
	// W*H 4-bit gray levels (0..15, row-major) before ColStart packing.
	// When nil, each pixel is rounded independently to the nearest gray4 level.
	// Callers rendering anti-aliased text or photos can plug in error-diffusion
	// dithering here without modifying pv3.
	Quantize func(src *image.NRGBA) []uint8
}

// FrameSize returns the byte length of one packed 4-bit framebuffer (W*H/2).
func (p Panel) FrameSize() int { return p.W * p.H / 2 }

// Joan6 is the 1024×758 landscape e-ink panel the protocol was originally
// reverse-engineered on.
var Joan6 = Panel{
	Name:     "joan6",
	W:        1024,
	H:        758,
	Rotation: 180,
	ColStart: 224,
}

// Panels lists the built-in panel models, with the default first.
var Panels = []Panel{Joan6}

// PanelByName looks up a built-in Panel by its Name.
func PanelByName(name string) (Panel, bool) {
	for _, p := range Panels {
		if p.Name == name {
			return p, true
		}
	}
	return Panel{}, false
}

// UUID is a device's 16-byte identity, carried in every PV3 packet's
// DataHeader. Every Session ACK and Frame is addressed to a device UUID.
type UUID [16]byte

// DefaultUUID is the Joan 6 the protocol was captured from. Connections fall
// back to it until the device's Hello announces its own UUID.
var DefaultUUID = mustUUID("42002800-0d51-3731-3734-393400000000")

// ParseUUID parses a 32-hex-digit UUID string (with or without hyphens).
func ParseUUID(s string) (UUID, error) {
	clean := strings.ReplaceAll(s, "-", "")
	b, err := hex.DecodeString(clean)
	if err != nil {
		return UUID{}, fmt.Errorf("invalid UUID %q: %w", s, err)
	}
	if len(b) != 16 {
		return UUID{}, fmt.Errorf("invalid UUID %q: got %d bytes, want 16", s, len(b))
	}
	return UUID(b), nil
}

// String formats u in canonical uppercase hyphenated form, matching Visionect
// tools (e.g. 42002800-0D51-3731-3734-393400000000).
func (u UUID) String() string {
	h := strings.ToUpper(hex.EncodeToString(u[:]))
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// IsZero reports whether u is unset.
func (u UUID) IsZero() bool { return u == UUID{} }

func mustUUID(s string) UUID {
	u, err := ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return u
}
