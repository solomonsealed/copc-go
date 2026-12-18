"""The test corpus: LAS and LAZ files generated with laspy, and what the
reference tools say about each of them.

    .venv/bin/python consistency/corpus.py consistency/testdata/corpus

The points come from a generator seeded with the case's name, and the headers carry
fixed dates and identifiers, so every file comes out the same each time, except for
the COPC files: PDAL's writers.copc samples at random, on several threads. A case
writes:

    <case>.las                 uncompressed
    <case>.laszip.laz          compressed by LASzip through laspy (chunks of 50000)
    <case>.lazrs.laz           compressed by lazrs through laspy (chunks of 50000)
    <case>.c<N>.laszip344.laz  compressed by LASzip 3.4.4 with chunks of N (laszipcli)
    <case>.c<N>.lazrs.laz      compressed by lazrs with chunks of N
    <case>.var.lazrs.laz       compressed by lazrs with variable chunks

answers.json holds what laspy read from each file with both backends: the
header, the VLRs and EVLRs, the LASzip record and, for every field, a digest of
its raw values (see `fields`). A backend that refuses a file records the error
instead. See README.md.
"""

import argparse
import datetime
import hashlib
import io
import json
import multiprocessing
import os
import shutil
import struct
import subprocess
import sys
import uuid
import warnings
import zlib

import numpy as np

warnings.simplefilter("ignore")

import laspy  # noqa: E402
import lazrs  # noqa: E402
from laspy import ExtraBytesParams, LazBackend  # noqa: E402

CORPUS_DATE = datetime.date(2026, 10, 30)
SOFTWARE = "copc-go corpus"

# Every version with the point formats it allows.
VERSIONS = {
    "1.0": [0, 1],
    "1.1": [0, 1],
    "1.2": [0, 1, 2, 3],
    "1.3": [0, 1, 2, 3, 4, 5],
    "1.4": [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10],
}

# The oldest version that allows a point format, for cases about something else.
MIN_VERSION = {0: "1.2", 1: "1.2", 2: "1.2", 3: "1.2", 4: "1.3", 5: "1.3",
               6: "1.4", 7: "1.4", 8: "1.4", 9: "1.4", 10: "1.4"}

EXTRA_TYPES = ["uint8", "int8", "uint16", "int16", "uint32", "int32", "uint64", "int64", "float32", "float64"]

HEADER_POINT_FORMAT_OFFSET = 104
LASZIP_USER_ID = b"laszip encoded"
LASZIP_RECORD_ID = 22204


def sha(b) -> str:
    """A digest of bytes, short because it guards consistency, not security."""
    return hashlib.sha256(bytes(b)).hexdigest()[:24]


# Changes every case's points, for live runs on a corpus of the same shape.
SEED = 0


def seed_of(name: str) -> int:
    return zlib.crc32(name.encode()) ^ SEED


# ---------------------------------------------------------------------------
# Points


def has_gps(fmt):
    return fmt in (1, 3, 4, 5, 6, 7, 8, 9, 10)


def has_rgb(fmt):
    return fmt in (2, 3, 5, 7, 8, 10)


def has_nir(fmt):
    return fmt in (8, 10)


def has_wave(fmt):
    return fmt in (4, 5, 9, 10)


def is_layered(fmt):
    return fmt >= 6


def survey(fmt, n, rng):
    """Points that look like a flight: sweeps, multiple returns, smooth values."""
    f = {}
    t = np.arange(n, dtype=np.int64)
    sweep = 180
    phase = t % (2 * sweep)
    across = np.where(phase < sweep, phase, 2 * sweep - phase)
    line = (t * 4 // max(n, 1)).astype(np.int64)
    f["X"] = 1_000_000 + across * 37 + rng.integers(-3, 4, n) + line * 500
    f["Y"] = 2_000_000 + t * 3 + rng.integers(-2, 3, n)
    f["Z"] = 150_000 + (2000 * np.sin(t / 97.0)).astype(np.int64) + rng.integers(-40, 41, n)
    f["intensity"] = (900 + 400 * np.sin(t / 53.0) + rng.integers(-20, 21, n)).astype(np.int64)

    max_returns = 15 if is_layered(fmt) else 5
    number = np.zeros(n, dtype=np.int64)
    ret = np.zeros(n, dtype=np.int64)
    time = np.zeros(n, dtype=np.float64)
    i = 0
    pulse = 0
    clock = 3.5e8
    while i < n:
        k = int(rng.choice([1, 1, 1, 2, 2, 3, max_returns]))
        k = min(k, n - i)
        number[i:i + k] = k
        ret[i:i + k] = np.arange(1, k + 1)
        clock += 1.5e-5
        if pulse and pulse % 300 == 0:
            clock += 3600.0  # a new flight line
        time[i:i + k] = clock
        i += k
        pulse += 1
    f["return_number"] = ret
    f["number_of_returns"] = number
    f["scan_direction_flag"] = (phase < sweep).astype(np.int64)
    f["edge_of_flight_line"] = (across == 0).astype(np.int64)
    classes = np.array([1, 2, 2, 2, 3, 4, 5, 6, 9, 17 if is_layered(fmt) else 12])
    f["classification"] = classes[(t // 11 + rng.integers(0, 2, n)) % len(classes)]
    f["synthetic"] = (rng.random(n) < 0.01).astype(np.int64)
    f["key_point"] = (rng.random(n) < 0.01).astype(np.int64)
    f["withheld"] = (rng.random(n) < 0.01).astype(np.int64)
    angle = across * 60 // sweep - 30  # includes negative angles
    if is_layered(fmt):
        f["scan_angle"] = angle * 166 + rng.integers(-3, 4, n)
        f["overlap"] = (rng.random(n) < 0.02).astype(np.int64)
        f["scanner_channel"] = (t // 37) % 3
    else:
        f["scan_angle_rank"] = angle
    f["user_data"] = (t // 50) % 7
    f["point_source_id"] = 100 + line
    if has_gps(fmt):
        f["gps_time"] = time
    if has_rgb(fmt):
        base = (30000 + 20000 * np.sin(t / 211.0)).astype(np.int64)
        f["red"] = base + rng.integers(-300, 300, n)
        f["green"] = np.where(t % 3 == 0, f["red"], base // 2 + rng.integers(-300, 300, n))
        f["blue"] = np.where(t % 5 == 0, f["red"], base // 3 + rng.integers(-300, 300, n))
    if has_nir(fmt):
        f["nir"] = (20000 + 15000 * np.cos(t / 131.0)).astype(np.int64)
    if has_wave(fmt):
        f["wavepacket_index"] = 1 + (t // 200) % 3
        f["wavepacket_offset"] = 4096 + t * 256
        f["wavepacket_size"] = np.full(n, 256)
        f["return_point_wave_location"] = (ret * 12.5).astype(np.float32)
        f["x_t"] = (1e-4 * np.sin(t / 19.0)).astype(np.float32)
        f["y_t"] = (1e-4 * np.cos(t / 19.0)).astype(np.float32)
        f["z_t"] = np.full(n, -1e-3, dtype=np.float32)
    return f


def uniform(fmt, n, rng):
    """Every field uniformly random over its whole range."""
    f = {}
    for dim in laspy.PointFormat(fmt).dimensions:
        name = dim.name
        if name in ("X", "Y", "Z"):
            f[name] = rng.integers(-(2**31), 2**31, n, dtype=np.int64)
        elif dim.kind.name == "FloatingPoint":
            if dim.num_bits == 64:
                f[name] = rng.uniform(-1e12, 1e12, n)
            else:
                f[name] = rng.uniform(-1e6, 1e6, n).astype(np.float32)
        elif dim.kind.name == "BitField" or dim.kind.name == "UnsignedInteger":
            f[name] = rng.integers(0, 2**dim.num_bits, n, dtype=np.uint64)
        else:
            f[name] = rng.integers(-(2 ** (dim.num_bits - 1)), 2 ** (dim.num_bits - 1), n, dtype=np.int64)
    return f


def constant(fmt, n, rng):
    """Every point equal, so only the "nothing changed" paths of the coder run."""
    one = {k: v[:1] for k, v in survey(fmt, 8, rng).items()}
    return {k: np.repeat(v, n) for k, v in one.items()}


def colors(fmt, n, rng):
    """Colours whose channels and bytes change independently, for the change
    masks of the RGB and NIR coders."""
    f = survey(fmt, n, rng)
    r = np.zeros(n, dtype=np.int64)
    g = np.zeros(n, dtype=np.int64)
    b = np.zeros(n, dtype=np.int64)
    nir = np.zeros(n, dtype=np.int64)
    cur = [0x1234, 0x1234, 0x1234, 0x5678]
    for i in range(n):
        mode = rng.integers(0, 9)
        if mode == 0:
            cur[0] = (cur[0] & 0xFF00) | int(rng.integers(0, 256))
        elif mode == 1:
            cur[0] = (cur[0] & 0x00FF) | (int(rng.integers(0, 256)) << 8)
        elif mode == 2:
            cur[1] = (cur[1] & 0xFF00) | int(rng.integers(0, 256))
        elif mode == 3:
            cur[1] = (cur[1] & 0x00FF) | (int(rng.integers(0, 256)) << 8)
        elif mode == 4:
            cur[2] = (cur[2] & 0xFF00) | int(rng.integers(0, 256))
        elif mode == 5:
            cur[2] = (cur[2] & 0x00FF) | (int(rng.integers(0, 256)) << 8)
        elif mode == 6:
            v = int(rng.integers(0, 65536))
            cur[0] = cur[1] = cur[2] = v  # grey
        elif mode == 7:
            cur[3] = int(rng.integers(0, 65536))
        r[i], g[i], b[i], nir[i] = cur
    if has_rgb(fmt):
        f["red"], f["green"], f["blue"] = r, g, b
    if has_nir(fmt):
        f["nir"] = nir
    return f


def gps_sequences(fmt, n, rng):
    """GPS times that alternate between time lines, repeat, step backwards and
    jump by more than 32 bits' worth, which the GPS time coder keeps contexts
    for."""
    f = survey(fmt, n, rng)
    lines = [1.0e8, 2.0e8, 3.0e8, 4.0e8]
    time = np.zeros(n)
    j = 0
    for i in range(n):
        mode = rng.integers(0, 14)
        if mode < 7:
            lines[j] += 1e-5
        elif mode < 9:
            pass
        elif mode == 9:
            j = int(rng.integers(0, 4))
        elif mode == 10:
            lines[j] += float(rng.uniform(1.0, 1e6))
        elif mode == 11:
            lines[j] -= float(rng.uniform(0.0, 1.0))
        elif mode == 12:
            lines[j] = float(rng.uniform(-1e12, 1e12))
        else:
            lines[j] += 2e-5
        time[i] = lines[j]
    f["gps_time"] = time
    return f


def terrain(fmt, n, rng):
    """Points scattered over a surface with trees on it, for octrees: unlike a
    flight line in file order, they fill a volume."""
    f = survey(fmt, n, rng)
    x = rng.uniform(0, 20000, n)
    y = rng.uniform(0, 20000, n)
    ground = 1500 * np.sin(x / 3000) * np.cos(y / 2500)
    tree = (rng.random(n) < 0.3) * rng.uniform(0, 2500, n)
    f["X"] = (x + 100000).astype(np.int64)
    f["Y"] = (y + 200000).astype(np.int64)
    f["Z"] = (ground + tree + 150000).astype(np.int64)
    f["classification"] = np.where(tree > 0, 5, 2)
    return f


PROFILES = {"survey": survey, "uniform": uniform, "constant": constant, "colors": colors, "gps": gps_sequences,
            "terrain": terrain}


# ---------------------------------------------------------------------------
# Writing


def new_header(version, fmt, name, extra=None, scale=0.01, offset=(1000.0, 2000.0, 100.0)):
    """A header with nothing that changes between runs."""
    h = laspy.LasHeader(version=version, point_format=fmt)
    h.creation_date = CORPUS_DATE
    h.generating_software = SOFTWARE
    h.system_identifier = "copc-go"
    h.file_source_id = 17
    h.uuid = uuid.UUID(int=seed_of(name))
    h.scales = np.array([scale, scale, scale])
    h.offsets = np.array(offset)
    if version == "1.4" or fmt >= 6:
        h.global_encoding.gps_time_type = laspy.header.GpsTimeType.STANDARD
    for p in extra or []:
        h.add_extra_dim(p)
    return h


def build(name, version, fmt, n, profile="survey", extra=None, vlrs=(), evlrs=(), wkt_bit=False):
    """A LasData holding the case's points."""
    # laspy has no 1.0 writer; write 1.1, the same layout, and patch the version.
    h = new_header("1.1" if version == "1.0" else version, fmt, name, extra)
    rng = np.random.default_rng(seed_of(name))
    record = laspy.ScaleAwarePointRecord.zeros(n, header=h)
    if n:
        for dim, values in PROFILES[profile](fmt, n, rng).items():
            record[dim] = values
    for p in extra or []:
        dt = np.dtype(p.type)
        base, shape = dt.subdtype if dt.subdtype else (dt, ())
        size = (n, *shape)
        if n:
            if base.kind == "f":
                values = rng.uniform(-1e5, 1e5, size)
            else:
                info = np.iinfo(base)
                values = rng.integers(info.min, info.max, size, dtype=base, endpoint=True)
            record.array[p.name] = values.astype(base)
    las = laspy.LasData(h)
    las.points = record
    for v in vlrs:
        las.vlrs.append(v)
    if evlrs:
        las.evlrs = laspy.vlrs.vlrlist.VLRList()
        for v in evlrs:
            las.evlrs.append(v)
    if wkt_bit:
        h.global_encoding.wkt = True
    return las


def patch_las10(path):
    """Makes a LAS 1.1 file into 1.0: the version, and for uncompressed files
    the two-byte start signature the 1.0 specification puts before the points."""
    with open(path, "rb") as fh:
        data = bytearray(fh.read())
    data[25] = 0
    if not path.endswith(".laz"):
        offset = struct.unpack_from("<I", data, 96)[0]
        data[offset:offset] = b"\xdd\xcc"
        struct.pack_into("<I", data, 96, offset + 2)
    with open(path, "wb") as fh:
        fh.write(data)


def write_case(out, name, las, version, backends=("laszip", "lazrs")):
    """Writes the case with each backend; returns the files written."""
    files = []
    las_path = os.path.join(out, name + ".las")
    las.write(las_path, do_compress=False)
    files.append(las_path)
    be = {"laszip": LazBackend.Laszip, "lazrs": LazBackend.Lazrs}
    for b in backends:
        path = os.path.join(out, f"{name}.{b}.laz")
        try:
            las.write(path, do_compress=True, laz_backend=be[b])
        except Exception as e:  # the case records that the backend can't write it
            print(f"{name}: {b} refuses to write: {e}", file=sys.stderr)
            if os.path.exists(path):
                os.remove(path)
            continue
        files.append(path)
    if version == "1.0":
        for f in files:
            patch_las10(f)
    return files


def split_las(data):
    """The parts of an uncompressed LAS file: header, VLRs, records, the rest."""
    header_size = struct.unpack_from("<H", data, 94)[0]
    offset = struct.unpack_from("<I", data, 96)[0]
    fmt = data[HEADER_POINT_FORMAT_OFFSET] & 0x3F
    size = struct.unpack_from("<H", data, 105)[0]
    count = struct.unpack_from("<I", data, 107)[0]
    if data[25] >= 4:
        count = struct.unpack_from("<Q", data, 247)[0]
    end = offset + count * size
    return bytes(data[:header_size]), bytes(data[header_size:offset]), bytes(data[offset:end]), bytes(data[end:]), fmt, size, count


def laszip_vlr_bytes(record):
    return struct.pack("<H16sHH32s", 0, LASZIP_USER_ID, LASZIP_RECORD_ID, len(record), b"http://laszip.org") + record


def assemble_lazrs(las_path, out_path, vlr, write_points):
    """A LAZ file holding the header and VLRs of las_path, whatever write_points
    (given a seekable destination) compresses, and the original tail."""
    with open(las_path, "rb") as fh:
        data = fh.read()
    header, vlrs, records, rest, fmt, size, count = split_las(data)
    record = vlr.record_data()
    head = bytearray(header)
    head[HEADER_POINT_FORMAT_OFFSET] = fmt | 0x80
    struct.pack_into("<I", head, 96, len(header) + len(vlrs) + 54 + len(record))
    n_vlrs = struct.unpack_from("<I", head, 100)[0]
    struct.pack_into("<I", head, 100, n_vlrs + 1)
    buf = io.BytesIO()
    buf.write(bytes(head))
    buf.write(vlrs)
    buf.write(laszip_vlr_bytes(record))
    write_points(buf, records, size)
    tail = buf.tell()
    buf.write(rest)
    out = bytearray(buf.getvalue())
    if rest and data[25] >= 4:
        struct.pack_into("<Q", out, 235, tail)
    with open(out_path, "wb") as fh:
        fh.write(out)


def lazrs_fixed(las_path, out_path, chunk_size):
    """Compresses with lazrs at a fixed chunk size, which laspy can't ask for:
    the size is a field of the LASzip record."""
    with open(las_path, "rb") as fh:
        data = fh.read()
    _, _, _, _, fmt, size, _ = split_las(data)
    base = laspy.PointFormat(fmt).size
    rec = bytearray(lazrs.LazVlr.new_for_compression(fmt, size - base).record_data())
    struct.pack_into("<I", rec, 12, chunk_size)
    vlr = lazrs.LazVlr(bytes(rec))

    def write(dest, records, _):
        c = lazrs.LasZipCompressor(dest, vlr)
        c.compress_many(records)
        c.done()

    assemble_lazrs(las_path, out_path, vlr, write)


def lazrs_variable(las_path, out_path, chunks, empty_last=False):
    """Compresses with lazrs at explicit chunk boundaries (formats 6 to 10); the
    chunk sizes must add up to the file's points. With empty_last, the compressor
    also closes a chunk at the very end, which leaves an entry of no points and no
    bytes in the chunk table: LASzip rejects those, lazrs reads them."""
    with open(las_path, "rb") as fh:
        data = fh.read()
    _, _, _, _, fmt, size, count = split_las(data)
    assert sum(chunks) == count
    base = laspy.PointFormat(fmt).size
    vlr = lazrs.LazVlr.new_for_compression(fmt, size - base, use_variable_size_chunks=True)

    def write(dest, records, record_size):
        c = lazrs.LasZipCompressor(dest, vlr)
        start = 0
        for i, n in enumerate(chunks):
            c.compress_many(records[start * record_size:(start + n) * record_size])
            if empty_last or i < len(chunks) - 1:
                c.finish_current_chunk()
            start += n
        c.done()

    assemble_lazrs(las_path, out_path, vlr, write)


def laszip_fixed(cli, las_path, out_path, chunk_size):
    """Compresses with the system LASzip at a fixed chunk size."""
    subprocess.run([cli, "compress", las_path, out_path, str(chunk_size)], check=True, capture_output=True)


# ---------------------------------------------------------------------------
# Answers: what the reference tools read


def parse_vlr_headers(data, count, offset, extended=False):
    """The (E)VLRs in file bytes, as laspy would not show them: laspy hides the
    LASzip record and keeps some payloads parsed."""
    out = []
    for _ in range(count):
        if extended:
            reserved, user, rid, length, desc = struct.unpack_from("<H16sHQ32s", data, offset)
            size = 60
        else:
            reserved, user, rid, length, desc = struct.unpack_from("<H16sHH32s", data, offset)
            size = 54
        payload = data[offset + size:offset + size + length]
        out.append({
            "user_id": user.split(b"\0")[0].decode("latin1"),
            "record_id": rid,
            "description": desc.split(b"\0")[0].decode("latin1"),
            "size": length,
            "sha": sha(payload),
        })
        offset += size + length
    return out


def laszip_record(data, count, offset):
    """The fields of the LASzip record in file bytes, or None."""
    for _ in range(count):
        _, user, rid, length, _ = struct.unpack_from("<H16sHH32s", data, offset)
        if user.split(b"\0")[0] == LASZIP_USER_ID and rid == LASZIP_RECORD_ID:
            r = data[offset + 54:offset + 54 + length]
            compressor, coder, vmaj, vmin, vrev, options, chunk, evlr_n, evlr_off, n = struct.unpack_from("<HHBBHIIqqH", r, 0)
            items = [list(struct.unpack_from("<HHH", r, 34 + 6 * i)) for i in range(n)]
            return {
                "compressor": compressor, "coder": coder, "version": [vmaj, vmin, vrev], "options": options,
                "chunk_size": chunk, "num_special_evlrs": evlr_n, "offset_special_evlrs": evlr_off, "items": items,
            }
        offset += 54 + length
    return None


def header_answer(path):
    """The public header block, read straight from the file bytes."""
    with open(path, "rb") as fh:
        data = fh.read()
    a = {"size": len(data), "sha": sha(data)}
    a["signature"] = data[:4].decode("latin1")
    if len(data) < 227 or data[:4] != b"LASF":
        return a, data
    (file_source, encoding) = struct.unpack_from("<HH", data, 4)
    (vmaj, vmin) = struct.unpack_from("<BB", data, 24)
    hsize, offset, nvlrs, pf, rec, legacy = struct.unpack_from("<HIIBHI", data, 94)
    by_return = list(struct.unpack_from("<5I", data, 111))
    scale = list(struct.unpack_from("<3d", data, 131))
    offs = list(struct.unpack_from("<3d", data, 155))
    mm = struct.unpack_from("<6d", data, 179)
    a.update({
        "file_source_id": file_source, "global_encoding": encoding, "guid": data[8:24].hex(),
        "version": [vmaj, vmin],
        "system_id": data[26:58].split(b"\0")[0].decode("latin1"),
        "software": data[58:90].split(b"\0")[0].decode("latin1"),
        "creation_day": struct.unpack_from("<H", data, 90)[0],
        "creation_year": struct.unpack_from("<H", data, 92)[0],
        "header_size": hsize, "offset_to_points": offset, "vlr_count": nvlrs,
        "point_format_byte": pf, "record_length": rec, "legacy_count": legacy,
        "legacy_by_return": by_return, "scale": [repr(x) for x in scale], "offset": [repr(x) for x in offs],
        "max": [repr(mm[0]), repr(mm[2]), repr(mm[4])], "min": [repr(mm[1]), repr(mm[3]), repr(mm[5])],
    })
    if vmin >= 3 and hsize >= 235:
        a["waveform_start"] = struct.unpack_from("<Q", data, 227)[0]
    a["point_count"] = legacy
    a["by_return"] = by_return
    a["evlr_count"] = 0
    if vmin >= 4 and hsize >= 375:
        a["evlr_start"], a["evlr_count"], a["point_count"] = struct.unpack_from("<QIQ", data, 235)
        a["by_return"] = list(struct.unpack_from("<15Q", data, 255))
        # LAS 1.4 says to prefer a nonzero legacy field if the extended field
        # disagrees, for legacy point record formats.
        if pf & 0x3F < 6:
            if legacy:
                a["point_count"] = legacy
            for i, count in enumerate(by_return):
                if count:
                    a["by_return"][i] = count
    try:
        a["vlrs"] = parse_vlr_headers(data, nvlrs, hsize)
        a["laszip"] = laszip_record(data, nvlrs, hsize)
        if a["evlr_count"]:
            a["evlrs"] = parse_vlr_headers(data, a["evlr_count"], a["evlr_start"], extended=True)
    except struct.error as e:
        a["vlrs_error"] = str(e)
    return a, data


BIT_FIELDS = {"return_number", "number_of_returns", "scan_direction_flag", "edge_of_flight_line", "classification",
              "synthetic", "key_point", "withheld", "overlap", "scanner_channel"}


def fields(las):
    """Digests of every field's raw values, in the little-endian bytes of its
    natural type (bit fields as uint8). Extra dimensions come raw, unscaled."""
    out = {}
    pts = las.points
    extra = set(pts.point_format.extra_dimension_names)
    for name in pts.point_format.dimension_names:
        if name in extra:
            values = np.asarray(pts.array[name])
        else:
            values = np.asarray(pts[name])
        if name in BIT_FIELDS:
            values = values.astype(np.uint8)
        out[name] = sha(values.astype(values.dtype.newbyteorder("<")).tobytes())
    return out


def read_answer(path, backend):
    """What laspy reads from a file with one backend."""
    try:
        with laspy.open(path, laz_backend=backend) as rd:
            las = rd.read()
            count = rd.header.point_count
    except Exception as e:
        return {"error": f"{type(e).__name__}: {e}"}
    if len(las.points) != count:
        return {"error": f"read {len(las.points)} of {count} points"}
    return {
        "points": int(count),
        "records": sha(las.points.array.tobytes()),
        "fields": fields(las),
        "extra_dims": list(las.points.point_format.extra_dimension_names),
    }


def _read_to_pipe(conn, path, backend):
    conn.send(read_answer(path, backend))
    conn.close()


def read_isolated(path, backend, timeout=60):
    """read_answer in a child process: damaged files can crash or hang the native
    code of the references, and that counts as refusing them."""
    ctx = multiprocessing.get_context("fork")
    parent, child = ctx.Pipe(duplex=False)
    proc = ctx.Process(target=_read_to_pipe, args=(child, path, backend))
    proc.start()
    child.close()
    result = None
    if parent.poll(timeout):
        try:
            result = parent.recv()
        except EOFError:
            pass
    if result is None:
        if proc.is_alive():
            proc.kill()
            result = {"error": f"hung for {timeout} s"}
        proc.join()
        if result is None:
            result = {"error": f"crashed: exit code {proc.exitcode}"}
    proc.join()
    return result


def answer(path):
    """Everything the corpus records about one file."""
    a, _ = header_answer(path)
    a["file"] = os.path.basename(path)
    if a["signature"] != "LASF":
        a["laszip_read"] = {"error": "not a LAS file"}
        a["lazrs_read"] = {"error": "not a LAS file"}
        return a
    read = read_isolated if a["file"].startswith("trap_") else read_answer
    a["laszip_read"] = read(path, LazBackend.Laszip)
    a["lazrs_read"] = read(path, LazBackend.Lazrs)
    return a


# ---------------------------------------------------------------------------
# The cases


def extra_params(kinds):
    return [ExtraBytesParams(name=f"e_{k}", type=k, description=f"{k} values") for k in kinds]


def geokey_vlrs():
    """GeoTIFF key records: NAD83 / UTM zone 10N with a double and a string."""
    d = laspy.VLR(user_id="LASF_Projection", record_id=34735, description="GeoTIFF GeoKeyDirectoryTag",
                  record_data=struct.pack("<16H", 1, 1, 0, 3, 1024, 0, 1, 1, 3072, 0, 1, 26910, 3076, 34736, 1, 0))
    p = laspy.VLR(user_id="LASF_Projection", record_id=34736, description="GeoTIFF GeoDoubleParamsTag",
                  record_data=struct.pack("<d", 1.0))
    a = laspy.VLR(user_id="LASF_Projection", record_id=34737, description="GeoTIFF GeoAsciiParamsTag",
                  record_data=b"NAD83 / UTM zone 10N|\0")
    return [d, p, a]


WKT = ('PROJCS["NAD83 / UTM zone 10N",GEOGCS["NAD83",DATUM["North_American_Datum_1983",'
       'SPHEROID["GRS 1980",6378137,298.257222101]],PRIMEM["Greenwich",0],UNIT["degree",0.0174532925199433]],'
       'PROJECTION["Transverse_Mercator"],PARAMETER["latitude_of_origin",0],PARAMETER["central_meridian",-123],'
       'PARAMETER["scale_factor",0.9996],PARAMETER["false_easting",500000],PARAMETER["false_northing",0],'
       'UNIT["metre",1],AUTHORITY["EPSG","26910"]]')


def wkt_vlr():
    return laspy.VLR(user_id="LASF_Projection", record_id=2112, description="OGC WKT", record_data=WKT.encode() + b"\0")


def queries(rng, info, count=24):
    """Random queries inside and around a COPC file's cube: boxes of every size,
    2D ones, and resolutions around each level's spacing."""
    out = []
    side = 2 * info["halfsize"]
    lo = [c - info["halfsize"] for c in info["center"]]
    for i in range(count):
        q = {}
        if i % 6 != 0:
            size = side * rng.uniform(0.02, 0.8, 3)
            start = [lo[k] + rng.uniform(-0.1, 1.0) * side for k in range(3)]
            b = [start[0], start[1], start[2], start[0] + size[0], start[1] + size[1], start[2] + size[2]]
            if i % 3 == 0:
                b[2], b[5] = -1e9, 1e9
            q["bounds"] = [float(v) for v in b]
        if i % 2 == 1:
            q["resolution"] = float(info["spacing"] * 2.0 ** rng.uniform(-6, 1))
        out.append(q)
    return out


def generate(out, cli=None, small=False):
    """Writes the corpus into out and returns every file written."""
    os.makedirs(out, exist_ok=True)
    files = []

    def case(name, version, fmt, n, profile="survey", backends=("laszip", "lazrs"), **kw):
        las = build(name, version, fmt, n, profile, **kw)
        written = write_case(out, name, las, version, backends)
        files.extend(written)
        return written

    # Every point format in every version that allows it.
    for version, formats in VERSIONS.items():
        for fmt in formats:
            case(f"v{version.replace('.', '')}_pf{fmt}_survey", version, fmt, 400)

    # Every format with random values, constant values, and the coder's corners.
    for fmt in range(11):
        v = MIN_VERSION[fmt]
        case(f"pf{fmt}_uniform", v, fmt, 400, "uniform")
        case(f"pf{fmt}_constant", v, fmt, 200, "constant")
        if has_rgb(fmt):
            case(f"pf{fmt}_colors", v, fmt, 600, "colors")
        if has_gps(fmt):
            case(f"pf{fmt}_gps", v, fmt, 600, "gps")

    # Every extra-byte type, in a pointwise and a layered format, with and
    # without values for the coder to find; and undescribed extra bytes.
    for fmt in (3, 7):
        v = MIN_VERSION[fmt]
        case(f"pf{fmt}_extra_all", v, fmt, 300, extra=extra_params(EXTRA_TYPES))
        for k in EXTRA_TYPES:
            case(f"pf{fmt}_extra_{k}", v, fmt, 100, extra=extra_params([k]))
        case(f"pf{fmt}_extra_scaled", v, fmt, 100, extra=[
            ExtraBytesParams(name="scaled", type="int32", description="scaled", scales=[0.5], offsets=[10.0], no_data=[-1]),
            ExtraBytesParams(name="plain", type="float64", description="plain"),
        ])
        # Tuples, data types 11 to 30, which the LAS 1.4 specification has since removed.
        case(f"pf{fmt}_extra_tuples", v, fmt, 100, extra=[
            ExtraBytesParams(name="pair", type="2u2", description="pair"),
            ExtraBytesParams(name="triple", type="3f8", description="triple"),
        ])

    # Extra bytes no record describes.
    for fmt in (3, 7):
        name = f"pf{fmt}_extra_undescribed"
        source = f"{name}_src"
        las = build(source, MIN_VERSION[fmt], fmt, 100, extra=extra_params(["uint32", "uint8"]))
        src_path = os.path.join(out, source + ".tmp.las")
        las.write(src_path, do_compress=False)
        with open(src_path, "rb") as fh:
            data = bytearray(fh.read())
        os.remove(src_path)
        header_size = struct.unpack_from("<H", data, 94)[0]
        offset = struct.unpack_from("<I", data, 96)[0]
        del data[header_size:offset]
        struct.pack_into("<I", data, 96, header_size)
        struct.pack_into("<I", data, 100, 0)
        path = os.path.join(out, name + ".las")
        with open(path, "wb") as fh:
            fh.write(data)
        files.append(path)
        again = laspy.read(path)
        for b, backend in (("laszip", LazBackend.Laszip), ("lazrs", LazBackend.Lazrs)):
            p = os.path.join(out, f"{name}.{b}.laz")
            again.write(p, do_compress=True, laz_backend=backend)
            files.append(p)

    # CRS records.
    case("pf1_geokeys", "1.2", 1, 50, vlrs=geokey_vlrs())
    case("pf1_wkt_v14", "1.4", 1, 50, vlrs=[wkt_vlr()], wkt_bit=True)
    case("pf6_wkt", "1.4", 6, 50, vlrs=[wkt_vlr()], wkt_bit=True)
    case("pf7_user_vlrs", "1.4", 7, 50, vlrs=[
        laspy.VLR(user_id="copc-go", record_id=7, description="empty", record_data=b""),
        laspy.VLR(user_id="copc-go", record_id=8, description="some bytes", record_data=bytes(range(200))),
    ])

    # EVLRs.
    case("pf6_evlrs", "1.4", 6, 100, vlrs=[wkt_vlr()], wkt_bit=True, evlrs=[
        laspy.VLR(user_id="copc-go", record_id=70, description="first evlr", record_data=b"\x01" * 70000),
        laspy.VLR(user_id="copc-go", record_id=71, description="second evlr", record_data=b"second"),
    ])
    case("pf1_evlrs_v14", "1.4", 1, 100, evlrs=[
        laspy.VLR(user_id="copc-go", record_id=72, description="evlr", record_data=b"\x02" * 10),
    ])

    # No points, one point.
    for fmt in (0, 3, 5, 6, 8, 10):
        v = MIN_VERSION[fmt]
        case(f"pf{fmt}_empty", v, fmt, 0)
        case(f"pf{fmt}_one", v, fmt, 1)

    # Chunk boundaries: fixed chunks of 100 for 1000 points (the last chunk
    # exactly full), one point less and one more, and the default size of 50000.
    for fmt in range(11):
        v = MIN_VERSION[fmt]
        name = f"pf{fmt}_chunked"
        las = build(name, v, fmt, 1000, "survey")
        las_path = os.path.join(out, name + ".las")
        las.write(las_path, do_compress=False)
        files.append(las_path)
        for n, suffix in ((1000, "full"), (999, "short"), (1001, "over")):
            if n != 1000:
                sub = build(f"{name}_{suffix}", v, fmt, n, "survey")
                src = os.path.join(out, f"{name}_{suffix}.las")
                sub.write(src, do_compress=False)
                files.append(src)
            else:
                src = las_path
            base = f"{name}_{suffix}" if n != 1000 else name
            p = os.path.join(out, f"{base}.c100.lazrs.laz")
            try:
                lazrs_fixed(src, p, 100)
                files.append(p)
            except Exception as e:
                print(f"{base}: lazrs refuses chunks of 100: {e}", file=sys.stderr)
            if cli:
                p = os.path.join(out, f"{base}.c100.laszip344.laz")
                laszip_fixed(cli, src, p, 100)
                files.append(p)
        if is_layered(fmt):
            p = os.path.join(out, f"{name}.var.lazrs.laz")
            lazrs_variable(las_path, p, [137, 1, 500, 300, 62])
            files.append(p)
            p = os.path.join(out, f"{name}.var_empty_last.lazrs.laz")
            lazrs_variable(las_path, p, [137, 1, 500, 300, 62], empty_last=True)
            files.append(p)
        if cli:
            # Chunks of one point, of a few, and one chunk larger than the file.
            tiny = f"pf{fmt}_tiny"
            sub = build(tiny, v, fmt, 60, "survey")
            tiny_path = os.path.join(out, tiny + ".las")
            sub.write(tiny_path, do_compress=False)
            files.append(tiny_path)
            for size in (1, 7, 5000):
                p = os.path.join(out, f"{tiny}.c{size}.laszip344.laz")
                laszip_fixed(cli, tiny_path, p, size)
                files.append(p)

    # LAS 1.4 with old point formats, compressed by LASzip itself: laspy leaves the
    # legacy counts at 0, and LASzip fills them in.
    if cli:
        for fmt in (0, 3, 5):
            name = f"v14_pf{fmt}_survey"
            p = os.path.join(out, f"{name}.c100.laszip344.laz")
            laszip_fixed(cli, os.path.join(out, name + ".las"), p, 100)
            files.append(p)

    if not small:
        # Exactly one and two default chunks, and one point more: these write
        # with laspy's backends and show the default chunking of each.
        for fmt in (1, 7):
            v = MIN_VERSION[fmt]
            for n, suffix in ((50000, "c50k"), (50001, "c50k_over")):
                written = case(f"pf{fmt}_{suffix}", v, fmt, n)
                # The uncompressed twin is megabytes and adds nothing: both LAZ
                # files decode to it, and the test encodes from what it decodes.
                os.remove(written[0])
                files.remove(written[0])

    files.extend(pdal_cases(out))
    files.extend(copc_cases(out))
    files.extend(imported_cases(out))
    files.extend(trap_cases(out, cli))
    return files


def run_pdal(pipeline):
    """Runs a PDAL pipeline in its own interpreter. Importing python-pdal here would
    break forking: a fork handler of one of its libraries crashes the child, which
    the readers of trap files and the calls to laszipcli need."""
    code = "import sys, pdal; pdal.Pipeline(sys.argv[1]).execute()"
    subprocess.run([sys.executable, "-I", "-c", code, json.dumps(pipeline)], check=True, capture_output=True)


def pdal_cases(out):
    """Files PDAL wrote, through lazperf: a third encoder of the same format."""
    files = []
    for fmt, minor in ((0, 2), (1, 2), (2, 2), (3, 2), (6, 4), (7, 4), (8, 4)):
        name = f"pf{fmt}_chunked"
        src = os.path.join(out, name + ".las")
        path = os.path.join(out, f"{name}.pdal.laz")
        pipeline = [src, {"type": "writers.las", "filename": path, "compression": True, "minor_version": minor,
                          "dataformat_id": fmt, "forward": "all", "software_id": SOFTWARE,
                          "creation_doy": CORPUS_DATE.timetuple().tm_yday, "creation_year": CORPUS_DATE.year}]
        run_pdal(pipeline)
        files.append(path)
    return files


def copc_cases(out):
    """COPC files PDAL wrote, for queries; an uncompressed twin of each goes in the
    corpus for the tests that build COPC files from the same points."""
    files = []
    for fmt, n, extra in ((6, 20000, None), (7, 40000, None), (8, 20000, None), (6, 8000, extra_params(["float32", "uint16"]))):
        name = f"terrain_pf{fmt}" + ("_extra" if extra else "")
        las = build(name, "1.4", fmt, n, "terrain", extra=extra, vlrs=[wkt_vlr()], wkt_bit=True)
        src = os.path.join(out, name + ".las")
        las.write(src, do_compress=False)
        files.append(src)
        path = os.path.join(out, name + ".copc.laz")
        run_pdal([src, {"type": "writers.copc", "filename": path, "forward": "all", "extra_dims": "all",
                        "scale_x": 0.01, "scale_y": 0.01, "scale_z": 0.01,
                        "offset_x": 1000.0, "offset_y": 2000.0, "offset_z": 100.0}])
        files.append(path)
    return files


# Old files no current writer makes, generated with LASzip's C++ classes by golaz's
# scripts/fixturegen (Apache-2.0; see testdata/imported/README.md): item version 1,
# the unchunked compressor, LAS 1.0 and 1.1, and multichannel items of versions 3
# and 4.
IMPORTED = [
    "las10_10pts.las", "las10_10pts.laz", "las11_10pts.las", "las11_10pts.laz",
    "las12_pf3_1000pts_with_extrabytes_v1.laz", "las12_pf3_1000pts_with_extrabytes_v1pw.laz",
    "las14_pf7_v3_multichannel_1000pts.las", "las14_pf7_v3_multichannel_1000pts.laz",
    "las14_pf8_v4_multichannel_1000pts.las", "las14_pf8_v4_multichannel_1000pts.laz",
]


def imported_cases(out):
    source = os.path.join(os.path.dirname(os.path.abspath(__file__)), "testdata", "imported")
    files = []
    for name in IMPORTED:
        path = os.path.join(out, name)
        shutil.copyfile(os.path.join(source, name), path)
        files.append(path)
    return files


def trap_cases(out, cli):
    """Damaged and unusual files, built from the corpus by editing bytes."""
    files = []
    src = os.path.join(out, "pf6_chunked.c100.lazrs.laz")
    src_fixed = os.path.join(out, "pf1_chunked.c100.lazrs.laz")
    if not (os.path.exists(src) and os.path.exists(src_fixed)):
        return files

    def edit(name, source, fn):
        with open(source, "rb") as fh:
            data = bytearray(fh.read())
        result = fn(data)
        if result is not None:
            data = result
        p = os.path.join(out, name + ".laz")
        with open(p, "wb") as fh:
            fh.write(data)
        files.append(p)

    def point_start(data):
        return struct.unpack_from("<I", data, 96)[0]

    def table_at_end(data):
        # The compressor could not seek back: -1, with the real offset last.
        start = point_start(data)
        table = struct.unpack_from("<q", data, start)[0]
        struct.pack_into("<q", data, start, -1)
        data.extend(struct.pack("<q", table))

    def no_table(data):
        # Interrupted before the chunk table: the pointer still holds its own
        # position, and the file ends with the last chunk.
        start = point_start(data)
        table = struct.unpack_from("<q", data, start)[0]
        struct.pack_into("<q", data, start, start)
        return data[:table]

    def cut_table(data):
        start = point_start(data)
        table = struct.unpack_from("<q", data, start)[0]
        return data[:table + 3]

    for label, source in (("layered", src), ("pointwise", src_fixed)):
        edit(f"trap_{label}_table_at_end", source, table_at_end)
        edit(f"trap_{label}_no_table", source, no_table)
        edit(f"trap_{label}_cut_table", source, cut_table)
        edit(f"trap_{label}_truncated_mid_chunk", source, lambda d: d[:point_start(d) + 700])

    def set_byte(off, v):
        def fn(d):
            d[off] = v
        return fn

    edit("trap_bad_signature", src_fixed, set_byte(0, ord("X")))
    edit("trap_bad_version", src_fixed, set_byte(25, 9))
    edit("trap_point_format_byte_plain", src_fixed, set_byte(HEADER_POINT_FORMAT_OFFSET, 1))
    edit("trap_truncated_header", src_fixed, lambda d: d[:100])
    edit("trap_truncated_vlrs", src_fixed, lambda d: d[:240])
    for name, off in (("record_length_short", 105), ("record_length_long", 105)):
        def patch(d, name=name):
            struct.pack_into("<H", d, 105, 5 if name.endswith("short") else struct.unpack_from("<H", d, 105)[0] + 1)
        edit(f"trap_{name}", src_fixed, patch)
    edit("trap_point_format_unknown", src_fixed, set_byte(HEADER_POINT_FORMAT_OFFSET, 0x80 | 11))
    edit("trap_header_size_short", src_fixed, lambda d: struct.pack_into("<H", d, 94, 100))
    edit("trap_offset_inside_vlrs", src_fixed, lambda d: struct.pack_into("<I", d, 96, 240))
    edit("trap_vlr_count_too_many", src_fixed, lambda d: struct.pack_into("<I", d, 100, 1000))
    edit("trap_no_laszip_vlr", os.path.join(out, "pf1_chunked.las"), set_byte(HEADER_POINT_FORMAT_OFFSET, 0x81))

    # What the chunk table's pointer can say.
    def table_bad_version(data):
        table = struct.unpack_from("<q", data, point_start(data))[0]
        struct.pack_into("<I", data, table, 1)

    def table_zeros(data):
        table = struct.unpack_from("<q", data, point_start(data))[0]
        data[table + 8:] = b"\0" * (len(data) - table - 8)

    def pointer_past_end(data):
        struct.pack_into("<q", data, point_start(data), len(data) + 1000)

    def pointer_zero(data):
        struct.pack_into("<q", data, point_start(data), 0)

    def pointer_into_chunks(data):
        struct.pack_into("<q", data, point_start(data), point_start(data) + 100)

    def pointer_negative(data):
        struct.pack_into("<q", data, point_start(data), -2)

    for label, source in (("layered", src), ("pointwise", src_fixed)):
        edit(f"trap_{label}_table_bad_version", source, table_bad_version)
        edit(f"trap_{label}_table_zeros", source, table_zeros)
        edit(f"trap_{label}_pointer_past_end", source, pointer_past_end)
        edit(f"trap_{label}_pointer_zero", source, pointer_zero)
        edit(f"trap_{label}_pointer_into_chunks", source, pointer_into_chunks)
        edit(f"trap_{label}_pointer_negative", source, pointer_negative)
    variable = os.path.join(out, "pf6_chunked.var.lazrs.laz")
    edit("trap_variable_no_table", variable, no_table)
    edit("trap_variable_pointer_past_end", variable, pointer_past_end)
    edit("trap_variable_table_at_end", variable, table_at_end)

    # A layer's size that passes the end of its chunk, and a chunk with flipped bytes.
    def flip(off):
        def fn(d):
            start = point_start(d)
            d[start + off] ^= 0xFF
            d[start + off + 1] ^= 0xFF
        return fn

    edit("trap_layered_flipped_first_point", src, flip(10))
    edit("trap_layered_flipped_layer_sizes", src, flip(50))
    edit("trap_layered_flipped_layer", src, flip(200))
    edit("trap_pointwise_flipped_first_point", src_fixed, flip(10))
    edit("trap_pointwise_flipped_stream", src_fixed, flip(200))

    # The LASzip record: versions, compressors and items LASzip refuses.
    def laszip_field(off, fmt_str, value):
        def fn(d):
            header_size = struct.unpack_from("<H", d, 94)[0]
            struct.pack_into(fmt_str, d, header_size + 54 + off, value)
        return fn

    edit("trap_laszip_compressor_unknown", src_fixed, laszip_field(0, "<H", 7))
    edit("trap_laszip_coder_unknown", src_fixed, laszip_field(2, "<H", 1))
    edit("trap_laszip_item_type_unknown", src_fixed, laszip_field(34, "<H", 99))
    edit("trap_laszip_item_size_wrong", src_fixed, laszip_field(36, "<H", 21))
    edit("trap_laszip_item_version_future", src_fixed, laszip_field(38, "<H", 9))
    edit("trap_laszip_compressor_none", src_fixed, laszip_field(0, "<H", 0))
    edit("trap_laszip_compressor_pointwise_on_chunked", src_fixed, laszip_field(0, "<H", 1))
    edit("trap_laszip_layered_on_pointwise_items", src_fixed, laszip_field(0, "<H", 3))
    edit("trap_laszip_pointwise_on_layered_items", src, laszip_field(0, "<H", 2))

    # EVLRs: truncated and pointing past the end.
    evlrs = os.path.join(out, "pf6_evlrs.lazrs.laz")
    if os.path.exists(evlrs):
        with open(evlrs, "rb") as fh:
            raw = fh.read()
        start = struct.unpack_from("<Q", raw, 235)[0]
        edit("trap_evlr_cut", evlrs, lambda d: d[:start + 100])
        edit("trap_evlr_start_past_end", evlrs, lambda d: struct.pack_into("<Q", d, 235, len(d) + 10))
        edit("trap_evlr_count_too_many", evlrs, lambda d: struct.pack_into("<I", d, 243, 50))
        edit("trap_evlr_no_table_after", evlrs, lambda d: d[:start])

    # Uncompressed files cut short.
    plain = os.path.join(out, "pf1_chunked.las")
    edit_las = [("trap_las_truncated_points", plain, lambda d: d[:len(d) - 7])]
    for name, source, fn in edit_las:
        with open(source, "rb") as fh:
            data = bytearray(fh.read())
        data = fn(data)
        p = os.path.join(out, name + ".las")
        with open(p, "wb") as fh:
            fh.write(data)
        files.append(p)

    return files


def record_queries(out, names):
    """Records what readers.copc returns for random queries on the COPC files, in
    its own process: it needs python-pdal, through the oracle."""
    oracle = os.path.join(os.path.dirname(os.path.abspath(__file__)), "oracle.py")
    proc = subprocess.Popen([sys.executable, "-I", oracle], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)

    def call(op, **kw):
        proc.stdin.write(json.dumps({"op": op, **kw}) + "\n")
        proc.stdin.flush()
        r = json.loads(proc.stdout.readline())
        if "error" in r:
            raise RuntimeError(r["error"])
        return r["ok"]

    recorded = {}
    for name in names:
        path = os.path.join(out, name)
        info = call("copc_levels", path=path)
        rng = np.random.default_rng(seed_of(name))
        cases = queries(rng, info)
        for q in cases:
            q.update(call("copc_query", path=path, **q))
        recorded[name] = {"levels": info["levels"], "queries": cases}
    call("exit")
    proc.wait()
    with open(os.path.join(out, "copc_answers.json"), "w") as fh:
        json.dump(recorded, fh, indent=0, sort_keys=True)
        fh.write("\n")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("out")
    ap.add_argument("--laszipcli", help="path to a built laszipcli; without it, the chunk cases use lazrs only")
    ap.add_argument("--small", action="store_true", help="skip the default-chunk cases (50000 points each)")
    ap.add_argument("--seed", type=int, default=0, help="other points, in a corpus of the same shape")
    args = ap.parse_args()
    global SEED
    SEED = args.seed
    if os.path.isdir(args.out):
        shutil.rmtree(args.out)
    files = generate(args.out, args.laszipcli, args.small)
    answers = {}
    for f in sorted(set(files)):
        answers[os.path.basename(f)] = answer(f)
    with open(os.path.join(args.out, "answers.json"), "w") as fh:
        json.dump(answers, fh, indent=0, sort_keys=True)
        fh.write("\n")
    copc = sorted(f for f in answers if f.endswith(".copc.laz"))
    record_queries(args.out, copc)
    total = sum(a["size"] for a in answers.values())
    print(f"{len(answers)} files, {total / 1e6:.1f} MB")


if __name__ == "__main__":
    main()
