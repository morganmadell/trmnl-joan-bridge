# PV3 frame format (Joan 6 / Visionect)

The device-side PV3 wire protocol is not publicly documented. This is the frame
format the shim implements, reverse-engineered from the VSS binaries (which ship
unstripped, with DWARF) — Go modules `bill.vnct.xyz/vss/proto@v1.2.23` and
`bill.vnct.xyz/vss/lz4`. See [vss-binary-recon.md](vss-binary-recon.md) for how
the binaries were obtained and inspected.

## Frame layout

```
ProtocolHeader (20)  +  ImageHeader (20)  +  pre-header  +  80 × dataBlock
```

Everything after the ProtocolHeader is its `Length` bytes; the ProtocolHeader
`Checksum` is `CRC32(body)`.

## Structs (exact layouts from DWARF)

**ProtocolHeader** — 20 B, the outer/transport header
| off | field | value |
|----|-------|-------|
| 0 | Version | **3** (PV3) |
| 4 | Security | 0 (unencrypted) |
| 8 | Compression | **1** (LZ4) |
| 12 | Length | body length |
| 16 | Checksum | CRC32(body) |

**ImageHeader** — 20 B
| off | field | value |
|----|-------|-------|
| 0 | Checksum | 0 |
| 4 | NrPrimitives | 80 (dataBlocks) |
| 8 | Options | pre-header length − 4 |
| 12 | PayloadLength | 4800 (block/chunk size) |
| 16 | Reserved | 1 |

**dataBlock** — 24-B header + data: `BlockID`(u32, 1-based), `BlockLast`(u32,
= NrPrimitives), `compSize`(u32), `rawSize`(u32), 8 B pad, then `compSize` bytes
of LZ4 data. Walking 80 of these consumes exactly `Length`.

**RectangleHeader** — 24 B, the **last 24 bytes of the pre-header header** in
every frame (not just partials): `ImageType`(u16, 1=Gray), `ScreenID`(u16),
`X`(u16), `Y`(u16), `Width`(u16), `Height`(u16), `RectangleUpdateOptions`(u16,
0x0102 for 4-bit), `Options`(u16), `Encoding`(u16, 4), `Reserved`(u16),
`PayloadLength`(u32, = `Width*Height/2`). It is the region the payload paints —
the whole screen (`0,0,1024,758`) for a full frame, a sub-rectangle for a partial
update. See [partial-updates.md](partial-updates.md).

**DataHeader** — 36 B: `Priority`, `UUID` (16 B), `Type`, `ID`, `Length`.

## Compression

`vss/lz4.Lz4Compress` is a CGO wrapper over the stock LZ4 C library
(`LZ4_compress` / `LZ4_decompress_safe`) — plain **stateless LZ4, no dictionary**.

## Encode pipeline (in VSS)

```
CompressPacket(packet) → Marshall(packet) → ToBlocks: chunk into PayloadLength
(4800)-byte pieces, LZ4 each → dataBlocks.
```

## Block / pixel coverage

The panel is 1024×758 at 4-bit grayscale = **388096 bytes** (2 px/byte). VSS
chunks the serialized image packet into 4800-byte pieces:

- The **pre-header** (chunk 0 past its 4-byte prefix) carries the 56-byte
  preamble + 24-byte `RectangleHeader` + the **first 4720 bytes** of the
  region's pixel payload (`packed[0:4720]`, totaling 4800 bytes).
- The 80 `dataBlock`s carry the **remaining 383376 bytes**
  (`packed[4720:388096]`, 79×4800 + 4176).

The device reassembles the region by concatenating `pre-header pixels ++ blocks`
in natural order (zero column shift, zero vertical wrap).

## The pre-header

```
pre-header = 60-byte preamble + RectangleHeader (24 B) + first 4720 pixel bytes (raw)
```

The 60-byte preamble carries the device UUID, the `PacketImage` type (5), two
nonce fields the device does **not** validate, and two **payload-size fields it
does validate** (byte 32 = payload + 44, byte 52 = payload + 24; payload = the
region byte count). The `RectangleHeader` (above) is the region descriptor; the
4720-byte raw pixel head is `data[:4720]`. `ImageHeader.Options` = the
pre-header region length − 4.

## How the shim builds a frame

`pv3/encode.go` builds the pre-header per frame: the 60-byte preamble (with the
device's UUID and region sizes), the 24-byte `RectangleHeader`, and the first
4720 pixel bytes `data[:4720]` sent raw, with `Options = len − 4`. The
remaining bytes `data[4720:]` are chunked into 4800-byte LZ4 `dataBlock`s
(stored raw when incompressible).
