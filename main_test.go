package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/pv3"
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
	packed := make([]byte, pv3.Joan6.FrameSize())
	fc := &frameStore{}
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
		t.Error("second write is not the full frame")
	}
	if _, _, isNew := fc.load(); isNew {
		t.Error("frame still marked new after push + image ACK")
	}
}

// With a confirmed baseline, the next image is pushed as a partial (the
// EncodePartial diff), not a full frame.
func TestServePushesPartialAgainstBaseline(t *testing.T) {
	fbSize := pv3.Joan6.FrameSize()
	prev := make([]byte, fbSize)
	next := make([]byte, fbSize)
	copy(next, prev)
	for i := 100000; i < 130000; i++ { // a sizable contiguous change → a valid partial
		next[i] = 0x5A
	}
	fullPrev := pv3.Joan6.EncodeFrame(prev, pv3.DefaultUUID)
	wantPartial, ok := pv3.Joan6.EncodePartial(prev, next, pv3.DefaultUUID)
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
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() {}, "test")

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
	fc.set(make([]byte, pv3.Joan6.FrameSize()))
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
	fc.set(make([]byte, pv3.Joan6.FrameSize()))
	touched := 0
	s := &scriptedSession{reads: []readResult{{msg: pv3.Touch{X: 1, Y: 2}}, {msg: pv3.ImageAck{}}}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() { touched++ }, "test")

	if touched != 1 {
		t.Fatalf("onTouch called %d times, want 1", touched)
	}
}

func TestServeRecordsTelemetry(t *testing.T) {
	fc := &frameStore{}
	fc.set(make([]byte, pv3.Joan6.FrameSize()))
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

// If the panel disconnects before sending an image ACK, the frame must remain
// marked unsent so the next connection re-pushes it.
func TestServeDoesNotMarkSentWithoutImageAck(t *testing.T) {
	fc := &frameStore{}
	fc.set(make([]byte, pv3.Joan6.FrameSize()))
	s := &scriptedSession{reads: []readResult{
		{msg: pv3.Hello{}},
		{err: io.EOF}, // dropped before ImageAck
	}}
	serve(s, fc, &deviceStatus{}, pv3.Joan6, func() {}, "test")

	if _, _, isNew := fc.load(); !isNew {
		t.Fatal("frame marked sent despite missing ImageAck")
	}
}

func TestNetSessionIdleAndWriteTimeout(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	s := &netSession{conn: c1, r: bufio.NewReader(c1)}

	// Idle read returns errIdle without consuming anything.
	if _, err := s.read(20 * time.Millisecond); !errors.Is(err, errIdle) {
		t.Fatalf("idle read err = %v, want errIdle", err)
	}

	// Stream is still usable after errIdle: send a valid 44-byte ImageAck body.
	go func() {
		pkt := make([]byte, 20+44)
		binary.LittleEndian.PutUint32(pkt[12:16], 44)
		c2.Write(pkt)
	}()
	msg, err := s.read(time.Second)
	if err != nil {
		t.Fatalf("read after idle: %v", err)
	}
	if _, ok := msg.(pv3.ImageAck); !ok {
		t.Fatalf("got %T, want pv3.ImageAck", msg)
	}

	// Write timeout triggers when the peer stops reading.
	orig := writeTimeout
	writeTimeout = 20 * time.Millisecond
	defer func() { writeTimeout = orig }()
	if err := s.write([]byte("blocked")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("blocked write err = %v, want os.ErrDeadlineExceeded", err)
	}
}

func TestTrmnlRefreshRateAndRace(t *testing.T) {
	if got := refreshRate(0); got != 0 {
		t.Errorf("refreshRate(0) = %v, want 0", got)
	}
	if got := refreshRate(-5); got != 0 {
		t.Errorf("refreshRate(-5) = %v, want 0", got)
	}
	if got := refreshRate(math.MaxInt); got != maxRefresh {
		t.Errorf("refreshRate(MaxInt) = %v, want %v", got, maxRefresh)
	}

	var mu sync.Mutex
	respRate := 120
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rate := respRate
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if rate > 0 {
			w.Write([]byte(`{"image_url":"","refresh_rate":120}`))
		} else {
			w.Write([]byte(`{"image_url":""}`))
		}
	}))
	defer srv.Close()

	tc := &trmnlClient{server: srv.URL, deviceID: "AA:BB:CC:DD:EE:FF", token: "tok", fallback: 45 * time.Second, panel: pv3.Joan6}
	fc := &frameStore{}

	// Concurrent refresh + interval read must pass under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = tc.refresh(fc)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = tc.interval()
		}
	}()
	wg.Wait()

	if got := tc.interval(); got != 120*time.Second {
		t.Fatalf("interval after refresh_rate=120 = %v, want 120s", got)
	}

	// Response without refresh_rate reverts to configured fallback.
	mu.Lock()
	respRate = 0
	mu.Unlock()
	if err := tc.refresh(fc); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := tc.interval(); got != 45*time.Second {
		t.Fatalf("interval after omitted refresh_rate = %v, want 45s", got)
	}
}
