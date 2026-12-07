package pv3

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"testing"
)

// capturedSessionACK is the 84-byte Session ACK originally captured from VSS
// for DefaultUUID (Joan 6). Unpacking our dynamically-built SessionACK must
// produce the exact same inner packet bytes.
var capturedSessionACK = mustDecodeHex(
	"03000000000000000100000040000000ee13318c" +
		"0000000000000000280000002c0000000000000000000000f00100000000" +
		"420028000d5137313734393410001301040010080d00b000000001000000" +
		"00000000")

func TestSessionACKMatchesCapturedPacket(t *testing.T) {
	wantPkt, ok := unpack(capturedSessionACK[:headerLen], capturedSessionACK[headerLen:])
	if !ok {
		t.Fatal("failed to unpack captured SessionACK")
	}

	got := SessionACK(DefaultUUID)
	body := got[headerLen:]
	if v := binary.LittleEndian.Uint32(got[0:]); v != 3 {
		t.Errorf("Version = %d, want 3", v)
	}
	if comp := binary.LittleEndian.Uint32(got[8:]); comp != 1 {
		t.Errorf("Compression = %d, want 1", comp)
	}
	if l := binary.LittleEndian.Uint32(got[12:]); int(l) != len(body) {
		t.Errorf("Length = %d, actual body = %d", l, len(body))
	}
	if sum := binary.LittleEndian.Uint32(got[16:]); sum != crc32.ChecksumIEEE(body) {
		t.Errorf("CRC = %08x, want %08x", sum, crc32.ChecksumIEEE(body))
	}

	gotPkt, ok := unpack(got[:headerLen], body)
	if !ok {
		t.Fatal("failed to unpack generated SessionACK")
	}
	if !bytes.Equal(gotPkt, wantPkt) {
		t.Errorf("unpacked SessionACK differs:\n got  %x\n want %x", gotPkt, wantPkt)
	}
}

func TestSessionACKForCustomUUIDAndID(t *testing.T) {
	id, err := ParseUUID("11223344-5566-7788-99aa-bbccddeeff00")
	if err != nil {
		t.Fatalf("ParseUUID: %v", err)
	}
	if got := id.String(); got != "11223344-5566-7788-99AA-BBCCDDEEFF00" {
		t.Errorf("UUID.String() = %q", got)
	}

	wire := SessionACKFor(id, 42)
	pkt, ok := unpack(wire[:headerLen], wire[headerLen:])
	if !ok {
		t.Fatal("failed to unpack SessionACKFor")
	}
	if !bytes.Equal(pkt[uuidOff:uuidOff+16], id[:]) {
		t.Errorf("UUID = %x, want %x", pkt[uuidOff:uuidOff+16], id[:])
	}
	if got := binary.LittleEndian.Uint32(pkt[idOff:]); got != 42 {
		t.Errorf("packet ID = %d, want 42", got)
	}
}

func TestCompressPacketRoundTripIncompressible(t *testing.T) {
	// Random-ish bytes that LZ4 won't shrink exercise lz4Literals.
	pkt := make([]byte, 300)
	for i := range pkt {
		pkt[i] = byte((i*37 + 11) % 251)
	}
	wire := CompressPacket(pkt)
	got, ok := unpack(wire[:headerLen], wire[headerLen:])
	if !ok {
		t.Fatal("unpack failed on CompressPacket output")
	}
	if !bytes.Equal(got, pkt) {
		t.Error("CompressPacket round-trip mismatch")
	}
}
