#!/usr/bin/env python3
"""Minimal URF (UNIRAST) and PWG Raster (RaS2) page-counting and validation helper."""

import json
import os
import struct
import sys


def parse_urf(data: bytes) -> dict:
    if len(data) < 12 or data[:8] != b"UNIRAST\x00":
        raise ValueError("invalid URF magic header")
    pos = 12
    pages = 0
    duplex_modes = set()
    dpis = set()
    while pos < len(data):
        if pos + 32 > len(data):
            raise ValueError(f"truncated URF page header at offset {pos}")
        bpp, _cs, duplex, _qual, _u1, _u2, w, h, dpi, _u3, _u4 = struct.unpack(
            ">BBBBIIIIIII", data[pos : pos + 32]
        )
        pos += 32
        if w == 0 or h == 0 or bpp == 0 or bpp % 8 != 0:
            raise ValueError(f"invalid URF page geometry w={w} h={h} bpp={bpp}")
        px_bytes = bpp // 8
        row_bytes = w * px_bytes
        y = 0
        while y < h:
            if pos >= len(data):
                raise ValueError(f"truncated URF scanline at page {pages + 1} y={y}/{h}")
            rep = data[pos] + 1
            pos += 1
            x = 0
            while x < row_bytes:
                if pos >= len(data):
                    raise ValueError(f"truncated URF RLE at page {pages + 1} x={x}/{row_bytes} y={y}")
                code = data[pos]
                pos += 1
                if code == 0x80:
                    x = row_bytes
                    break
                if code < 0x80:
                    cnt = code + 1
                    pos += px_bytes
                    x += cnt * px_bytes
                else:
                    cnt = 257 - code
                    pos += cnt * px_bytes
                    x += cnt * px_bytes
            if pos > len(data):
                raise ValueError(f"truncated URF pixel payload at page {pages + 1} y={y}")
            if x != row_bytes:
                raise ValueError(f"URF scanline length mismatch x={x} expected={row_bytes}")
            y += rep
        if y != h:
            raise ValueError(f"URF page height mismatch y={y} expected={h}")
        pages += 1
        duplex_modes.add(duplex)
        dpis.add(dpi)

    if pages == 0:
        raise ValueError("URF document contains 0 pages")
    if any(d not in (0, 1) for d in duplex_modes):
        raise ValueError(f"duplex URF pages are unsupported in HP simplex mode (duplex={sorted(duplex_modes)})")
    return {
        "format": "image/urf",
        "pages": pages,
        "simplex": True,
        "dpi": sorted(dpis),
    }


def parse_pwg(data: bytes) -> dict:
    if len(data) < 4 or data[:4] != b"RaS2":
        raise ValueError("invalid PWG RaS2 magic header")
    pos = 4
    pages = 0
    duplex_modes = set()
    while pos < len(data):
        if pos + 1796 > len(data):
            raise ValueError(f"truncated PWG page header at offset {pos}")
        hdr = data[pos : pos + 1796]
        pos += 1796
        duplex = struct.unpack(">I", hdr[272:276])[0]
        num_copies = struct.unpack(">I", hdr[340:344])[0]
        w = struct.unpack(">I", hdr[372:376])[0]
        h = struct.unpack(">I", hdr[376:380])[0]
        bpc = struct.unpack(">I", hdr[384:388])[0]
        bpp = struct.unpack(">I", hdr[388:392])[0]
        bpl = struct.unpack(">I", hdr[392:396])[0]
        if num_copies not in (0, 1):
            raise ValueError(f"unexpanded PWG NumCopies={num_copies} is unsupported")
        if w == 0 or h == 0 or bpc == 0 or bpp == 0 or bpl == 0:
            raise ValueError(f"invalid PWG page geometry w={w} h={h} bpc={bpc} bpp={bpp} bpl={bpl}")
        if bpp < 8 and (bpp not in (1, 2, 4)) or (bpp >= 8 and bpp % 8 != 0):
            raise ValueError(f"invalid PWG BitsPerPixel={bpp}")
        min_bpl = (w * bpp + 7) // 8
        if bpl < min_bpl:
            raise ValueError(f"invalid PWG BytesPerLine={bpl} < min {min_bpl}")
        px_bytes = 1 if bpp < 8 else (bpp // 8)
        y = 0
        while y < h:
            if pos >= len(data):
                raise ValueError(f"truncated PWG scanline at page {pages + 1} y={y}/{h}")
            rep = data[pos] + 1
            pos += 1
            x = 0
            while x < bpl:
                if pos >= len(data):
                    raise ValueError(f"truncated PWG RLE at page {pages + 1} x={x}/{bpl} y={y}")
                code = data[pos]
                pos += 1
                if code < 0x80:
                    cnt = code + 1
                    pos += px_bytes
                    x += cnt * px_bytes
                else:
                    cnt = 257 - code
                    pos += cnt * px_bytes
                    x += cnt * px_bytes
            if pos > len(data):
                raise ValueError(f"truncated PWG pixel payload at page {pages + 1} y={y}")
            if x != bpl:
                raise ValueError(f"PWG scanline length mismatch x={x} expected={bpl}")
            y += rep
        if y != h:
            raise ValueError(f"PWG page height mismatch y={y} expected={h}")
        pages += 1
        duplex_modes.add(duplex)

    if pages == 0:
        raise ValueError("PWG document contains 0 pages")
    if any(d != 0 for d in duplex_modes):
        raise ValueError(f"duplex PWG pages are unsupported in HP simplex mode (duplex={sorted(duplex_modes)})")
    return {
        "format": "image/pwg-raster",
        "pages": pages,
        "simplex": True,
    }


def main() -> int:
    if len(sys.argv) < 2:
        sys.stderr.write("Usage: raster_info.py <path> [content_type] [sides]\n")
        return 2
    path = sys.argv[1]
    ctype = sys.argv[2] if len(sys.argv) >= 3 else ""
    sides = sys.argv[3] if len(sys.argv) >= 4 else ""

    if ctype not in ("image/urf", "image/pwg-raster"):
        sys.stderr.write(f"ERROR: Unsupported document format {ctype!r} for synthetic HP execution\n")
        return 1
    if sides and sides not in ("one-sided", "unknown"):
        sys.stderr.write(f"ERROR: Unsupported sides={sides!r}; synthetic HP execution supports simplex only\n")
        return 1
    if not os.path.isfile(path):
        sys.stderr.write(f"ERROR: Raster document {path!r} does not exist\n")
        return 1

    with open(path, "rb") as fh:
        data = fh.read()

    try:
        if ctype == "image/urf":
            info = parse_urf(data)
        else:
            info = parse_pwg(data)
    except ValueError as exc:
        sys.stderr.write(f"ERROR: Raster validation failed: {exc}\n")
        return 1

    print(json.dumps(info))
    return 0


if __name__ == "__main__":
    sys.exit(main())
