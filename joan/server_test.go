package joan

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/pv3"
)

func TestFrameStoreLifecycle(t *testing.T) {
	fs := &FrameStore{}
	if packed, _, isNew := fs.Load(); packed != nil || isNew {
		t.Fatalf("empty store: packed=%v isNew=%v, want nil/false", packed, isNew)
	}

	ch := fs.Changed()
	fs.Set([]byte("a"))
	select {
	case <-ch:
	default:
		t.Fatal("Changed channel not closed after Set")
	}

	packed, v, isNew := fs.Load()
	if string(packed) != "a" || !isNew {
		t.Fatalf("after Set: packed=%q isNew=%v, want \"a\"/true", packed, isNew)
	}
	fs.MarkSent(v)
	if _, _, isNew := fs.Load(); isNew {
		t.Fatal("after MarkSent: isNew=true, want false")
	}

	fs.Set([]byte("b"))
	if packed, _, isNew := fs.Load(); string(packed) != "b" || !isNew {
		t.Fatalf("new frame after sent: packed=%q isNew=%v, want \"b\"/true", packed, isNew)
	}
}

func TestFrameStoreMarkSentDoesNotSwallowNewerFrame(t *testing.T) {
	fs := &FrameStore{}
	fs.Set([]byte("a"))
	_, vA, _ := fs.Load()
	fs.Set([]byte("b"))
	fs.MarkSent(vA)
	if packed, _, isNew := fs.Load(); string(packed) != "b" || !isNew {
		t.Fatalf("after MarkSent(A): packed=%q isNew=%v, want \"b\"/true", packed, isNew)
	}
}

func TestFrameStoreMarkSentNeverRollsBack(t *testing.T) {
	fs := &FrameStore{}
	fs.Set([]byte("a"))
	fs.Set([]byte("b"))
	_, v2, _ := fs.Load()
	fs.MarkSent(v2)
	fs.MarkSent(v2 - 1)
	if _, _, isNew := fs.Load(); isNew {
		t.Fatal("stale MarkSent rolled back sent")
	}
}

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

func (s *scriptedSession) Read(timeout time.Duration) (pv3.Message, error) {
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

func (s *scriptedSession) Write(p []byte) error {
	s.writes = append(s.writes, append([]byte(nil), p...))
	return nil
}

func TestServePushesNewFrameToDeviceUUID(t *testing.T) {
	id, err := pv3.ParseUUID("11223344-5566-7788-99aa-bbccddeeff00")
	if err != nil {
		t.Fatal(err)
	}
	packed := make([]byte, pv3.Joan6.FrameSize())
	srv := New(Config{Panel: pv3.Joan6})
	srv.SetPacked(packed)

	s := &scriptedSession{reads: []readResult{
		{msg: pv3.Hello{UUID: id}},
		{msg: pv3.ImageAck{ID: pv3.FrameID}},
	}}
	srv.ServeSession(s, "test")

	if len(s.writes) != 2 {
		t.Fatalf("writes = %d, want 2 (ACK + frame)", len(s.writes))
	}
	if !bytes.Equal(s.writes[0], pv3.SessionACK(id)) {
		t.Error("first write is not SessionACK addressed to device UUID")
	}
	if !bytes.Equal(s.writes[1], pv3.Joan6.EncodeFrame(packed, id)) {
		t.Error("second write is not full frame addressed to device UUID")
	}
	if _, _, isNew := srv.FrameStore().Load(); isNew {
		t.Error("frame still marked new after push + ImageAck")
	}
}

func TestServePushesPartialAgainstBaseline(t *testing.T) {
	fbSize := pv3.Joan6.FrameSize()
	prev := make([]byte, fbSize)
	next := make([]byte, fbSize)
	copy(next, prev)
	for i := 100000; i < 130000; i++ {
		next[i] = 0x5A
	}
	fullPrev := pv3.Joan6.EncodeFrame(prev, pv3.DefaultUUID)
	wantPartial, ok := pv3.Joan6.EncodePartial(prev, next, pv3.DefaultUUID)
	if !ok {
		t.Fatal("test setup: EncodePartial returned ok=false")
	}

	srv := New(Config{Panel: pv3.Joan6})
	srv.SetPacked(prev)
	s := &scriptedSession{reads: []readResult{
		{msg: pv3.Hello{}}, {msg: pv3.ImageAck{}},
		{msg: pv3.Hello{}}, {msg: pv3.ImageAck{}},
	}}
	s.beforeRead = func(i int) {
		if i == 2 {
			srv.SetPacked(next)
		}
	}
	srv.ServeSession(s, "test")

	if len(s.writes) != 4 {
		t.Fatalf("writes = %d, want 4 (ACK+full, ACK+partial)", len(s.writes))
	}
	if !bytes.Equal(s.writes[1], fullPrev) {
		t.Error("first push is not the full frame")
	}
	if !bytes.Equal(s.writes[3], wantPartial) {
		t.Errorf("second push = %d bytes, want partial (%d bytes)", len(s.writes[3]), len(wantPartial))
	}
}

func TestServeAckOnlyWhenUnchanged(t *testing.T) {
	srv := New(Config{Panel: pv3.Joan6})
	srv.SetPacked(make([]byte, pv3.Joan6.FrameSize()))
	_, v, _ := srv.FrameStore().Load()
	srv.FrameStore().MarkSent(v)

	s := &scriptedSession{reads: []readResult{{msg: pv3.Hello{}}}}
	srv.ServeSession(s, "test")
	if len(s.writes) != 1 {
		t.Fatalf("writes = %d, want 1 (ACK only)", len(s.writes))
	}
}

func TestServeTouchReceivesCoordinatesAndPushesUpdatedFrame(t *testing.T) {
	var gotTouch pv3.Touch
	var srv *Server
	updated := make([]byte, pv3.Joan6.FrameSize())
	updated[0] = 0x55

	srv = New(Config{
		Panel: pv3.Joan6,
		OnTouch: func(tm pv3.Touch) {
			gotTouch = tm
			srv.SetPacked(updated)
		},
	})
	srv.SetPacked(make([]byte, pv3.Joan6.FrameSize()))
	_, v, _ := srv.FrameStore().Load()
	srv.FrameStore().MarkSent(v) // already delivered before touch

	s := &scriptedSession{reads: []readResult{
		{msg: pv3.Touch{X: 321, Y: 654}},
		{msg: pv3.ImageAck{}},
	}}
	srv.ServeSession(s, "test")

	if gotTouch != (pv3.Touch{X: 321, Y: 654}) {
		t.Fatalf("OnTouch got %+v, want {321 654}", gotTouch)
	}
	if len(s.writes) != 2 {
		t.Fatalf("writes = %d, want 2 (ACK + newly set frame)", len(s.writes))
	}
	if !bytes.Equal(s.writes[1], pv3.Joan6.EncodeFrame(updated, pv3.DefaultUUID)) {
		t.Error("pushed frame did not reflect image updated inside OnTouch")
	}
}

func TestServeOnHelloCallback(t *testing.T) {
	var got pv3.Hello
	srv := New(Config{
		Panel:   pv3.Joan6,
		OnHello: func(h pv3.Hello) { got = h },
	})
	srv.SetPacked(make([]byte, pv3.Joan6.FrameSize()))

	want := pv3.Hello{
		UUID:      pv3.DefaultUUID,
		ID:        3,
		Telemetry: &pv3.Telemetry{VoltageMv: 3676, RSSIMag: 54, BatteryPct: 20},
	}
	s := &scriptedSession{reads: []readResult{{msg: want}, {msg: pv3.ImageAck{}}}}
	srv.ServeSession(s, "test")

	if got.ID != 3 || got.Telemetry == nil || got.Telemetry.VoltageMv != 3676 {
		t.Errorf("OnHello got %+v, want %+v", got, want)
	}
}

func TestServeDoesNotMarkSentWithoutImageAck(t *testing.T) {
	srv := New(Config{Panel: pv3.Joan6})
	srv.SetPacked(make([]byte, pv3.Joan6.FrameSize()))
	s := &scriptedSession{reads: []readResult{{msg: pv3.Hello{}}, {err: io.EOF}}}
	srv.ServeSession(s, "test")

	if _, _, isNew := srv.FrameStore().Load(); !isNew {
		t.Fatal("frame marked sent despite missing ImageAck")
	}
}

func TestServeCustomSessionOverride(t *testing.T) {
	called := false
	srv := New(Config{
		ServeSession: func(s Session, store *FrameStore, remote string) {
			called = true
		},
	})
	srv.ServeSession(&scriptedSession{}, "custom")
	if !called {
		t.Fatal("custom ServeSession hook was not invoked")
	}
}

func TestNetSessionIdleAndWriteTimeout(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	s := NewNetSession(c1, bufio.NewReader(c1))

	if _, err := s.Read(20 * time.Millisecond); !errors.Is(err, ErrIdle) {
		t.Fatalf("idle Read err = %v, want ErrIdle", err)
	}

	go func() {
		pkt := make([]byte, 20+44)
		binary.LittleEndian.PutUint32(pkt[12:16], 44)
		c2.Write(pkt)
	}()
	msg, err := s.Read(time.Second)
	if err != nil {
		t.Fatalf("Read after idle: %v", err)
	}
	if _, ok := msg.(pv3.ImageAck); !ok {
		t.Fatalf("got %T, want pv3.ImageAck", msg)
	}

	s.WriteTimeout = 20 * time.Millisecond
	if err := s.Write([]byte("blocked")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("blocked Write err = %v, want os.ErrDeadlineExceeded", err)
	}
}
