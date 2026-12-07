package pv3

import (
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"

	lz4 "github.com/pierrec/lz4/v4"
	// BMP is not an optional extra. The BYOS contract has /api/display return a
	// 1-bit BMP, because that is what the stock TRMNL firmware renders, so it is
	// the format a server is most likely to hand back. Terminus happens to serve
	// PNG, which is why the gap stayed hidden until the shim was pointed at a
	// different BYOS and every fetch failed with "image: unknown format" — a
	// message that names no format and so points nowhere near its own cause.
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
)

// VSS block layout. A region's packed pixels are split in two: the first
// preHdrRawSz bytes ride raw in the pre-header, and the remaining bytes are
// LZ4-chunked into blockSz-byte dataBlocks. The pre-header fills one chunk
// past its 4-byte prefix (56 preamble bytes + 24 RectangleHeader + 4720 pixels
// = 4800), so the 4720-byte head is fixed regardless of panel dimensions. For a
// 1024×758 full frame (388096 bytes), that leaves 79×4800 + 4176 = 383376 bytes
// (80 blocks).
const (
	blockSz     = 4800
	preHdrRawSz = 4720
)

// rect is a panel-space rectangle. Its region payload is w*h/2 packed bytes (the
// panel is 4-bit grayscale, 2 px/byte).
type rect struct{ x, y, w, h int }

func (r rect) payload() int { return r.w * r.h / 2 }

func (p Panel) fullScreen() rect { return rect{x: 0, y: 0, w: p.W, h: p.H} }

// preamble is the 60-byte pre-header preamble captured from a real VSS frame:
// a 4-byte prefix, the DataHeader (priority, device UUID at bytes 8..24,
// PacketImage type 5, nonce ID, length), and the image packet head. Joan does
// NOT validate the nonces (verified on device). buildPreHeader rewrites the
// UUID and the two payload-size fields at bytes 32 and 52 per frame; the
// 24-byte RectangleHeader and the raw tail pixels follow it. See
// docs/pv3-frame-format.md.
var preamble = mustDecodeHex(
	"0000000000000000420028000d513731373439340000000005000000" +
		"b3f1a71a2cec050000000000b0e099a0010000000000000018ec0500" +
		"00000000")

// FrameID is the DataHeader packet ID stamped into every encoded Frame (full or
// partial). Devices that echo packet IDs in their image ACK return FrameID.
var FrameID = binary.LittleEndian.Uint32(preamble[4+idOff:])

// EncodeImage converts src to a complete full-screen PV3 frame for device id.
// Callers that want partial updates should call Pack once and pass the packed
// framebuffer to EncodeFrame and EncodePartial instead.
func (p Panel) EncodeImage(src image.Image, id UUID) []byte {
	return p.EncodeFrame(p.Pack(src), id)
}

// EncodeFrame builds a full PV3 frame for device id from an already-packed
// framebuffer (p.FrameSize() bytes, as returned by Pack). Separating Pack from
// EncodeFrame lets callers pack once, store the framebuffer independent of the
// device UUID, and diff successive frames for EncodePartial.
func (p Panel) EncodeFrame(packed []byte, id UUID) []byte {
	return encodeRegion(packed, p.fullScreen(), id)
}

// encodeRegion assembles a complete PV3 frame for device id painting data —
// the region's w*h/2 packed pixels — at panel rectangle r. The first
// preHdrRawSz bytes of data ride raw in the pre-header; the rest are
// LZ4-chunked into blocks. See docs/pv3-frame-format.md.
func encodeRegion(data []byte, r rect, id UUID) []byte {
	head := data[:preHdrRawSz]
	blocks, count := buildBlocks(data[preHdrRawSz:])
	preHdr := buildPreHeader(r, head, id)

	// ImageHeader: [Checksum, NrPrimitives, Options=len-4, PayloadLength, Reserved=1]
	var ih [20]byte
	binary.LittleEndian.PutUint32(ih[4:], uint32(count))
	binary.LittleEndian.PutUint32(ih[8:], uint32(len(preHdr)-4))
	binary.LittleEndian.PutUint32(ih[12:], blockSz)
	binary.LittleEndian.PutUint32(ih[16:], 1)

	// Body: ImageHeader + pre-header + blocks
	body := make([]byte, 0, 20+len(preHdr)+len(blocks))
	body = append(body, ih[:]...)
	body = append(body, preHdr...)
	body = append(body, blocks...)
	return withProtocolHeader(body)
}

// withProtocolHeader prepends the outer PV3 ProtocolHeader every server→device
// message carries: [Version=3, Security=0, Compression=1 (LZ4), len(body),
// CRC32(body)].
func withProtocolHeader(body []byte) []byte {
	outer := make([]byte, headerLen, headerLen+len(body))
	binary.LittleEndian.PutUint32(outer[0:], 3)
	binary.LittleEndian.PutUint32(outer[8:], 1)
	binary.LittleEndian.PutUint32(outer[12:], uint32(len(body)))
	binary.LittleEndian.PutUint32(outer[16:], crc32.ChecksumIEEE(body))
	return append(outer, body...)
}

// buildPreHeader assembles the pre-header for rectangle r on device id: the
// 60-byte preamble (with UUID and its two payload-size fields rewritten — the
// device validates the sizes), the 24-byte RectangleHeader, then the first
// preHdrRawSz raw pixels of the region.
// buildPreHeader(Joan6.fullScreen(), …, DefaultUUID) reproduces the captured
// full-frame header byte-for-byte.
func buildPreHeader(r rect, head []byte, id UUID) []byte {
	p := append([]byte(nil), preamble...)
	copy(p[8:24], id[:])
	binary.LittleEndian.PutUint32(p[32:], uint32(r.payload()+44))
	binary.LittleEndian.PutUint32(p[52:], uint32(r.payload()+24))

	pre := make([]byte, 0, len(p)+24+len(head))
	pre = append(pre, p...)
	pre = append(pre, rectHeader(r)...)
	pre = append(pre, head...)
	return pre
}

// rectHeader is the 24-byte RectangleHeader for region r: ImageType=1 (Gray),
// Encoding=4 (4-bit), RectangleUpdateOptions=0x0102 (4-bit), PayloadLength=w*h/2.
// All little-endian.
func rectHeader(r rect) []byte {
	var rh [24]byte
	binary.LittleEndian.PutUint16(rh[0:], 1) // ImageType = Gray
	binary.LittleEndian.PutUint16(rh[4:], uint16(r.x))
	binary.LittleEndian.PutUint16(rh[6:], uint16(r.y))
	binary.LittleEndian.PutUint16(rh[8:], uint16(r.w))
	binary.LittleEndian.PutUint16(rh[10:], uint16(r.h))
	binary.LittleEndian.PutUint16(rh[12:], 0x0102) // RectangleUpdateOptions (4-bit)
	binary.LittleEndian.PutUint16(rh[16:], 4)      // Encoding = 4-bit
	binary.LittleEndian.PutUint32(rh[20:], uint32(r.payload()))
	return rh[:]
}

// buildBlocks LZ4-chunks data into blockSz-byte blocks (the last block smaller),
// returning the wire bytes and the block count for ImageHeader.NrPrimitives. Each
// block is a 24-byte header [BlockID:u32][BlockLast:u32][compSize:u32][rawSize:u32]
// [pad:8] then the LZ4 data, stored raw when incompressible.
func buildBlocks(data []byte) (out []byte, count int) {
	count = (len(data) + blockSz - 1) / blockSz
	var comp lz4.Compressor
	tmp := make([]byte, lz4.CompressBlockBound(blockSz))
	out = make([]byte, 0, len(data)/2+count*24)

	for i := 0; i < count; i++ {
		end := (i + 1) * blockSz
		if end > len(data) {
			end = len(data)
		}
		raw := data[i*blockSz : end]

		n, err := comp.CompressBlock(raw, tmp)
		compressed := raw // incompressible — store raw
		if err == nil && n != 0 {
			compressed = append([]byte(nil), tmp[:n]...)
		}

		var hdr [24]byte
		binary.LittleEndian.PutUint32(hdr[0:], uint32(i+1))
		binary.LittleEndian.PutUint32(hdr[4:], uint32(count))
		binary.LittleEndian.PutUint32(hdr[8:], uint32(len(compressed)))
		binary.LittleEndian.PutUint32(hdr[12:], uint32(len(raw)))
		out = append(out, hdr[:]...)
		out = append(out, compressed...)
	}
	return out, count
}

// Pack converts src to the panel's packed 4-bit framebuffer (p.FrameSize()
// bytes): the panel's Rotation, resize to W×H, 4-bit quantization (via
// p.Quantize when set), and 2-px/byte packing with the ColStart scan shift.
func (p Panel) Pack(src image.Image) []byte {
	return p.toPackedGray4(rotateImage(src, p.Rotation))
}

// rotateImage applies a clockwise rotation of 0, 90, 180, or 270 degrees.
// Must match the rotation configured in Joan Configurator to avoid cyclic shift artifacts.
func rotateImage(src image.Image, deg int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	switch ((deg % 360) + 360) % 360 {
	case 90:
		// CW 90°: new image is h×w; new(x,y) = orig(y, h-1-x)
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < w; y++ {
			for x := 0; x < h; x++ {
				dst.Set(x, y, src.At(b.Min.X+y, b.Min.Y+h-1-x))
			}
		}
		return dst
	case 180:
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(x, y, src.At(b.Min.X+w-1-x, b.Min.Y+h-1-y))
			}
		}
		return dst
	case 270:
		// CW 270° (= CCW 90°): new image is h×w; new(x,y) = orig(w-1-y, x)
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < w; y++ {
			for x := 0; x < h; x++ {
				dst.Set(x, y, src.At(b.Min.X+w-1-y, b.Min.Y+x))
			}
		}
		return dst
	default:
		return src
	}
}

// toPackedGray4 resizes src to W×H, quantizes to 4-bit grayscale, and packs 2
// pixels per byte (high nibble = left pixel). Pixels are packed starting at
// ColStart and wrapping, matching the controller's hardware scan order.
func (p Panel) toPackedGray4(src image.Image) []byte {
	dst := image.NewNRGBA(image.Rect(0, 0, p.W, p.H))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)

	var gray4 []uint8
	if p.Quantize != nil {
		gray4 = p.Quantize(dst)
	}

	packed := make([]byte, p.FrameSize())
	idx := 0
	for y := 0; y < p.H; y++ {
		rowOff := y * p.W
		for i := 0; i < p.W/2; i++ {
			x0 := (i*2 + p.ColStart) % p.W
			x1 := (i*2 + 1 + p.ColStart) % p.W
			var g0, g1 uint8
			if gray4 != nil {
				g0 = gray4[rowOff+x0] & 0x0f
				g1 = gray4[rowOff+x1] & 0x0f
			} else {
				g0 = to4bit(dst.NRGBAAt(x0, y))
				g1 = to4bit(dst.NRGBAAt(x1, y))
			}
			packed[idx] = (g0 << 4) | g1
			idx++
		}
	}
	return packed
}

func to4bit(c color.NRGBA) uint8 {
	gray := color.GrayModel.Convert(c).(color.Gray)
	return uint8((uint16(gray.Y)*15 + 127) / 255)
}

func mustDecodeHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic("invalid pv3 hex constant: " + err.Error())
	}
	return b
}
