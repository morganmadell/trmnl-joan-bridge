package pv3

import (
	"encoding/binary"
	"fmt"
	"io"

	lz4 "github.com/pierrec/lz4/v4"
)

// maxMsgBody caps a PV3 message body length to guard against a desynced read
// allocating absurd amounts of memory. Joan's hello body is 436/512 bytes (or
// ~600 compressed on newer firmware) and its image ACK body is 44 bytes, so
// 4096 is a comfortable ceiling. maxPacket caps what a compressed body may
// inflate to.
const (
	maxMsgBody = 4096
	maxPacket  = 1 << 16
)

// Wire facts for framing and classification. The 20-byte outer header carries
// a compression flag at [8:12] and the little-endian body length at [12:16];
// the body follows. Uncompressed bodies are the raw packet; compressed bodies
// carry a blockless ImageHeader + 4-byte prefix + LZ4 block (see unpack).
const (
	headerLen      = 20
	compressionOff = 8
	imageHeaderLen = 20

	// DataHeader: the first 36 bytes of every packet:
	// [Priority:u32][UUID:16][Type:u32][ID:u32][Length:u32][Reserved:u32].
	dataHeaderLen = 36
	uuidOff       = 4
	typeOff       = 20
	idOff         = 24
	lengthOff     = 28

	// Known DataHeader packet types. See docs/packet-types.md.
	typeAck    = 1
	typeStatus = 3
	typeTouch  = 6

	// Touch coordinates at packet+48 / packet+52 (u16 LE).
	touchXOff = 48
	touchYOff = 52

	// Hello telemetry: a list of [key:u32][value:u32] LE pairs starting at
	// packet offset 0x34, terminated by 0xffffffff. Parse by key, not fixed offset.
	helloKVStart       = 0x34
	helloKeyBatteryPct = 10 // value = battery charge percent (0..100)
	helloKeyRSSI       = 13 // value = |dBm| (signal is negative)
	helloKeyVoltage    = 34 // value = battery millivolts

	// Packet-length bands used to classify non-touch messages.
	imageAckMaxBody = 64  // image ACK packet is ~44 bytes
	helloMinBody    = 400 // hello packets are 436/512+ bytes
)

// Message is one thing Joan sends on its connection: exactly one of Hello,
// Touch, ImageAck, or Unknown. A framing or I/O failure is an error, not a
// Message. The interface is sealed (isMessage is unexported) so callers can rely
// on a type switch covering every variant.
type Message interface{ isMessage() }

// Telemetry is the device-health reading carried in a Hello. RSSIMag is the
// magnitude; the real RSSI is negative (dBm). Plausibility (sane ranges) is the
// caller's concern — pv3 reports whatever it parsed.
type Telemetry struct {
	VoltageMv  int
	RSSIMag    int
	BatteryPct int
}

// Hello is Joan's status heartbeat (~every 3 min). UUID is the device's
// identity from the packet's DataHeader (zero if absent), ID is the hello's
// packet ID (echoed in SessionACKFor), and Telemetry is nil if the hello
// carried no recognised telemetry keys.
type Hello struct {
	UUID      UUID
	ID        uint32
	Telemetry *Telemetry
}

// Touch is a single screen-tap, carrying raw panel coordinates.
type Touch struct{ X, Y int }

// ImageAck is Joan's acknowledgement of a packet sent by the server. ID is the
// acknowledged packet's DataHeader ID (FrameID for a pushed frame, or 0 if the
// ACK packet had no DataHeader).
type ImageAck struct{ ID uint32 }

// Unknown is a well-formed but unrecognised message. Len is the total wire
// length, Type is its DataHeader type (-1 if unavailable or unpack failed),
// and Packet holds the unpacked packet bytes so callers handling additional
// hardware-specific packet types can decode them without modifying pv3.
type Unknown struct {
	Len    int
	Type   int
	Packet []byte
}

func (Hello) isMessage()    {}
func (Touch) isMessage()    {}
func (ImageAck) isMessage() {}
func (Unknown) isMessage()  {}

// ReadMessage reads one complete length-prefixed PV3 message from r and
// classifies it. Reading whole messages (rather than "whatever is buffered")
// keeps us in sync with Joan. Deadlines are the caller's concern — set them on
// the underlying connection before calling.
func ReadMessage(r io.Reader) (Message, error) {
	h := make([]byte, headerLen)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, err
	}
	blen := binary.LittleEndian.Uint32(h[12:16])
	if blen > maxMsgBody {
		return nil, fmt.Errorf("implausible body length %d (out of sync)", blen)
	}
	body := make([]byte, blen)
	if blen > 0 {
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
	}
	total := headerLen + len(body)
	pkt, ok := unpack(h, body)
	if !ok {
		return Unknown{Len: total, Type: -1}, nil
	}
	return classify(pkt, total), nil
}

// unpack returns the packet carried by a PV3 message. Uncompressed messages
// carry the packet directly in body; compressed messages (compression flag 1)
// carry a blockless ImageHeader + 4-byte prefix + LZ4 block, the inverse of
// CompressPacket.
func unpack(h, body []byte) (pkt []byte, ok bool) {
	if binary.LittleEndian.Uint32(h[compressionOff:]) != 1 {
		return body, true
	}
	if len(body) < imageHeaderLen+4 {
		return nil, false
	}
	nprim := binary.LittleEndian.Uint32(body[4:])
	compLen := binary.LittleEndian.Uint32(body[8:])
	size := binary.LittleEndian.Uint32(body[12:])
	if nprim != 0 || int(compLen) != len(body)-imageHeaderLen-4 || size > maxPacket {
		return nil, false
	}
	pkt = make([]byte, size)
	n, err := lz4.UncompressBlock(body[imageHeaderLen+4:], pkt)
	if err != nil || n != int(size) {
		return nil, false
	}
	return pkt, true
}

// classify maps an unpacked packet to its Message type. Touch is recognised by
// its DataHeader type; small packets are ImageAck; large status packets (type 3,
// or 0 for minimal fixtures) are Hello; anything else is preserved as Unknown
// with its unpacked bytes intact.
func classify(pkt []byte, total int) Message {
	pt := packetType(pkt)
	switch {
	case pt == typeTouch && len(pkt) >= touchYOff+2:
		return Touch{
			X: int(binary.LittleEndian.Uint16(pkt[touchXOff:])),
			Y: int(binary.LittleEndian.Uint16(pkt[touchYOff:])),
		}
	case len(pkt) <= imageAckMaxBody:
		var ack ImageAck
		if len(pkt) >= dataHeaderLen {
			ack.ID = binary.LittleEndian.Uint32(pkt[idOff:])
		}
		return ack
	case len(pkt) >= helloMinBody && (pt == typeStatus || pt == 0):
		var id UUID
		copy(id[:], pkt[uuidOff:])
		return Hello{
			UUID:      id,
			ID:        binary.LittleEndian.Uint32(pkt[idOff:]),
			Telemetry: parseTelemetry(pkt),
		}
	default:
		return Unknown{Len: total, Type: pt, Packet: pkt}
	}
}

func packetType(pkt []byte) int {
	if len(pkt) < dataHeaderLen {
		return -1
	}
	return int(binary.LittleEndian.Uint32(pkt[typeOff:]))
}

// parseTelemetry walks the hello key-value list and returns the battery/RSSI/
// charge readings, or nil if any of the three keys is absent. No range check —
// plausibility belongs with the caller that forwards to downstream servers.
func parseTelemetry(pkt []byte) *Telemetry {
	var v, r, p uint32
	var haveV, haveR, haveP bool
	for off := helloKVStart; off+8 <= len(pkt); off += 8 {
		key := binary.LittleEndian.Uint32(pkt[off:])
		if key == 0xffffffff || key > 0x200 {
			break // end-of-list sentinel, or left the key-value region
		}
		val := binary.LittleEndian.Uint32(pkt[off+4:])
		switch key {
		case helloKeyVoltage:
			v, haveV = val, true
		case helloKeyRSSI:
			r, haveR = val, true
		case helloKeyBatteryPct:
			p, haveP = val, true
		}
	}
	if !haveV || !haveR || !haveP {
		return nil
	}
	return &Telemetry{VoltageMv: int(v), RSSIMag: int(r), BatteryPct: int(p)}
}
