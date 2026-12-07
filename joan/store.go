// Package joan implements the device-facing TCP server for Visionect PV3 Joan
// e-ink panels: connection lifecycle, heartbeat exchange, partial-update
// baseline tracking, frame storage, and optional wire traffic capture.
//
// Content sources (TRMNL, Home Assistant, custom renderers) interact with
// Server through a small push API: call SetImage whenever a new image is ready,
// and register OnHello / OnTouch callbacks in Config.
package joan

import "sync"

// FrameStore holds the current image as a packed framebuffer and tracks
// delivery state across heartbeats. Frames are encoded per device UUID at push
// time so the store stays independent of whichever panel connects. Safe for
// concurrent use.
type FrameStore struct {
	mu      sync.Mutex
	packed  []byte
	version uint64
	sent    uint64
	changed chan struct{}
}

// Set stores packed as the current framebuffer, increments the version so the
// next heartbeat treats it as unsent, and wakes any goroutine waiting on
// Changed.
func (fc *FrameStore) Set(packed []byte) {
	fc.mu.Lock()
	fc.packed = packed
	fc.version++
	if fc.changed != nil {
		close(fc.changed)
		fc.changed = nil
	}
	fc.mu.Unlock()
}

// Load returns the current packed framebuffer, its version token, and whether
// that version is still undelivered. Does NOT mark it delivered — call MarkSent
// once the device confirms rendering with pv3.ImageAck.
func (fc *FrameStore) Load() (packed []byte, version uint64, isNew bool) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.packed, fc.version, fc.version > fc.sent
}

// MarkSent records version as delivered. Only moves the sent watermark forward;
// a stale lower version is a no-op.
func (fc *FrameStore) MarkSent(version uint64) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if version > fc.sent {
		fc.sent = version
	}
}

// Changed returns a channel that is closed the next time Set is called.
// Async session drivers can select on it alongside read timeouts to push new
// frames promptly without busy-polling.
func (fc *FrameStore) Changed() <-chan struct{} {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.changed == nil {
		fc.changed = make(chan struct{})
	}
	return fc.changed
}
