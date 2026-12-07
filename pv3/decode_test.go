package pv3

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// frame wraps an uncompressed body in a 20-byte PV3 header with the body length at [12:16].
func frame(body []byte) []byte {
	h := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(h[12:16], uint32(len(body)))
	return append(h, body...)
}

// helloBody builds a hello-sized body carrying a DataHeader (type 3, UUID, ID)
// and the three telemetry keys.
func helloBody(id UUID, pktID, v, r, p uint32) []byte {
	body := make([]byte, 436)
	copy(body[uuidOff:], id[:])
	binary.LittleEndian.PutUint32(body[typeOff:], typeStatus)
	binary.LittleEndian.PutUint32(body[idOff:], pktID)
	off := helloKVStart
	put := func(k, val uint32) {
		binary.LittleEndian.PutUint32(body[off:], k)
		binary.LittleEndian.PutUint32(body[off+4:], val)
		off += 8
	}
	put(helloKeyBatteryPct, p)
	put(helloKeyRSSI, r)
	put(helloKeyVoltage, v)
	binary.LittleEndian.PutUint32(body[off:], 0xffffffff)
	return body
}

func touchBody(x, y uint16) []byte {
	body := make([]byte, 56)
	binary.LittleEndian.PutUint32(body[typeOff:], typeTouch)
	binary.LittleEndian.PutUint16(body[touchXOff:], x)
	binary.LittleEndian.PutUint16(body[touchYOff:], y)
	return body
}

func TestReadMessageHello(t *testing.T) {
	m, err := ReadMessage(bytes.NewReader(frame(helloBody(DefaultUUID, 7, 3676, 54, 20))))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	h, ok := m.(Hello)
	if !ok {
		t.Fatalf("got %T, want Hello", m)
	}
	if h.UUID != DefaultUUID {
		t.Errorf("UUID = %s, want %s", h.UUID, DefaultUUID)
	}
	if h.ID != 7 {
		t.Errorf("ID = %d, want 7", h.ID)
	}
	if h.Telemetry == nil {
		t.Fatal("Telemetry nil, want parsed")
	}
	if got := *h.Telemetry; got.VoltageMv != 3676 || got.RSSIMag != 54 || got.BatteryPct != 20 {
		t.Errorf("telemetry = %+v, want {3676 54 20}", got)
	}
}

func TestReadMessageCompressedHello(t *testing.T) {
	id := mustUUID("01020304-0506-0708-090a-0b0c0d0e0f10")
	wire := CompressPacket(helloBody(id, 9, 4050, 48, 85))
	m, err := ReadMessage(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadMessage compressed: %v", err)
	}
	h, ok := m.(Hello)
	if !ok {
		t.Fatalf("got %T, want Hello", m)
	}
	if h.UUID != id || h.ID != 9 {
		t.Errorf("UUID/ID = %s/%d, want %s/9", h.UUID, h.ID, id)
	}
	if h.Telemetry == nil || h.Telemetry.VoltageMv != 4050 || h.Telemetry.RSSIMag != 48 || h.Telemetry.BatteryPct != 85 {
		t.Errorf("telemetry = %+v, want {4050 48 85}", h.Telemetry)
	}
}

func TestReadMessageHelloNoTelemetry(t *testing.T) {
	body := make([]byte, 436) // hello-sized, but sentinel before any key
	binary.LittleEndian.PutUint32(body[helloKVStart:], 0xffffffff)
	m, err := ReadMessage(bytes.NewReader(frame(body)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	h, ok := m.(Hello)
	if !ok {
		t.Fatalf("got %T, want Hello", m)
	}
	if h.Telemetry != nil {
		t.Errorf("Telemetry = %+v, want nil", *h.Telemetry)
	}
}

func TestReadMessageTouch(t *testing.T) {
	m, err := ReadMessage(bytes.NewReader(frame(touchBody(970, 770))))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	tm, ok := m.(Touch)
	if !ok {
		t.Fatalf("got %T, want Touch", m)
	}
	if tm.X != 970 || tm.Y != 770 {
		t.Errorf("touch = %+v, want {970 770}", tm)
	}
}

func TestReadMessageImageAck(t *testing.T) {
	body := make([]byte, 44)
	binary.LittleEndian.PutUint32(body[typeOff:], typeAck)
	binary.LittleEndian.PutUint32(body[idOff:], FrameID)
	m, err := ReadMessage(bytes.NewReader(frame(body)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	ack, ok := m.(ImageAck)
	if !ok {
		t.Fatalf("got %T, want ImageAck", m)
	}
	if ack.ID != FrameID {
		t.Errorf("ImageAck.ID = %08x, want %08x", ack.ID, FrameID)
	}
}

func TestReadMessageUnknownPreservesPacket(t *testing.T) {
	// A large non-status packet (e.g. type 12 CBOR) must NOT be misclassified
	// as Hello, and must preserve its Type and unpacked Packet bytes.
	body := make([]byte, 450)
	binary.LittleEndian.PutUint32(body[typeOff:], 12)
	body[40] = 0xAB
	m, err := ReadMessage(bytes.NewReader(frame(body)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	u, ok := m.(Unknown)
	if !ok {
		t.Fatalf("got %T, want Unknown", m)
	}
	if u.Len != headerLen+450 || u.Type != 12 {
		t.Errorf("Unknown = {Len:%d Type:%d}, want {Len:%d Type:12}", u.Len, u.Type, headerLen+450)
	}
	if len(u.Packet) != 450 || u.Packet[40] != 0xAB {
		t.Error("Unknown.Packet not preserved")
	}
}

func TestReadMessageDesync(t *testing.T) {
	h := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(h[12:16], maxMsgBody+1)
	if _, err := ReadMessage(bytes.NewReader(h)); err == nil {
		t.Fatal("want error on implausible body length")
	}
}

func TestReadMessageTruncatedBody(t *testing.T) {
	h := make([]byte, headerLen)
	binary.LittleEndian.PutUint32(h[12:16], 436) // claims 436, supplies 10
	_, err := ReadMessage(bytes.NewReader(append(h, make([]byte, 10)...)))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want ErrUnexpectedEOF", err)
	}
}

func TestReadMessageShortHeader(t *testing.T) {
	if _, err := ReadMessage(bytes.NewReader(make([]byte, 5))); err == nil {
		t.Fatal("want error on short header")
	}
}
