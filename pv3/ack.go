package pv3

import (
	"encoding/binary"

	lz4 "github.com/pierrec/lz4/v4"
)

// SessionACK builds the reply to a Joan Hello, addressed to device id (with
// packet ID 1). It (re)establishes the session before any Frame is pushed.
func SessionACK(id UUID) []byte { return SessionACKFor(id, 1) }

// SessionACKFor builds a Session ACK addressed to device id, echoing helloID in
// its DataHeader. Devices that keep a connection open across numbered heartbeats
// match the ACK to their hello by packet ID.
//
// Wire payload (decoded from a captured VSS reply): a 36-byte DataHeader
// (Type=1, ID=helloID, Length=8) followed by 8 bytes (u32 1, u32 0), wrapped
// as a compressed PV3 message.
func SessionACKFor(id UUID, helloID uint32) []byte {
	pkt := make([]byte, dataHeaderLen+8)
	copy(pkt[uuidOff:], id[:])
	binary.LittleEndian.PutUint32(pkt[typeOff:], typeAck)
	binary.LittleEndian.PutUint32(pkt[idOff:], helloID)
	binary.LittleEndian.PutUint32(pkt[lengthOff:], 8)
	binary.LittleEndian.PutUint32(pkt[dataHeaderLen:], 1)
	return CompressPacket(pkt)
}

// CompressPacket wraps a raw PV3 packet (starting with its 36-byte DataHeader)
// in the standard compressed PV3 wire envelope: ProtocolHeader + blockless
// ImageHeader (Options=len(lz4), PayloadLength=len(pkt)) + 4-byte zero prefix +
// single LZ4 block. Callers implementing custom PV3 packet types (e.g. Param or
// CBOR replies) can frame their replies with this helper.
func CompressPacket(pkt []byte) []byte {
	var c lz4.Compressor
	comp := make([]byte, lz4.CompressBlockBound(len(pkt)))
	n, err := c.CompressBlock(pkt, comp)
	if err != nil || n == 0 {
		comp = lz4Literals(pkt)
	} else {
		comp = comp[:n]
	}

	body := make([]byte, imageHeaderLen+4, imageHeaderLen+4+len(comp))
	binary.LittleEndian.PutUint32(body[8:], uint32(len(comp)))
	binary.LittleEndian.PutUint32(body[12:], uint32(len(pkt)))
	return withProtocolHeader(append(body, comp...))
}

// lz4Literals encodes src as a valid literals-only LZ4 block for inputs that
// the compressor declines to shrink.
func lz4Literals(src []byte) []byte {
	n := len(src)
	if n < 15 {
		return append([]byte{byte(n) << 4}, src...)
	}
	out := []byte{0xF0}
	for r := n - 15; ; r -= 255 {
		if r < 255 {
			out = append(out, byte(r))
			break
		}
		out = append(out, 255)
	}
	return append(out, src...)
}
