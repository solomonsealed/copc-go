package las

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Sizes of the public header block by version.
const (
	// HeaderSize12 is the size of the header of LAS 1.0, 1.1 and 1.2.
	HeaderSize12 = 227
	// HeaderSize13 is the size of the header of LAS 1.3.
	HeaderSize13 = 235
	// HeaderSize14 is the size of the header of LAS 1.4.
	HeaderSize14 = 375
)

// Bits of Header.GlobalEncoding.
const (
	// EncodingGPSStandard says GPS times are adjusted standard GPS time, not GPS week time.
	EncodingGPSStandard uint16 = 1 << 0
	// EncodingWaveformInternal says waveform data packets are in the file.
	EncodingWaveformInternal uint16 = 1 << 1
	// EncodingWaveformExternal says waveform data packets are in a separate file.
	EncodingWaveformExternal uint16 = 1 << 2
	// EncodingSyntheticReturns says return numbers were made up.
	EncodingSyntheticReturns uint16 = 1 << 3
	// EncodingWKT says the coordinate reference system is OGC WKT, not GeoTIFF keys.
	EncodingWKT uint16 = 1 << 4
)

// ErrNotLAS is returned for data that does not start with a LAS signature.
var ErrNotLAS = errors.New("las: not a LAS file")

// Header is the public header block of a LAS file. Counts are the real ones
// whatever the version. PointCount and PointsByReturn hold the effective counts.
// LAS 1.4 legacy formats prefer nonzero legacy fields when they disagree with
// the extended fields, as the specification directs. Legacy fields are kept separately.
type Header struct {
	FileSourceID   uint16
	GlobalEncoding uint16
	GUID           [16]byte
	VersionMajor   uint8
	VersionMinor   uint8
	SystemID       string
	Software       string
	CreationDay    uint16
	CreationYear   uint16
	// HeaderSize is the size of the header on disk, which can exceed its
	// version's size; UserHeaderData holds the difference.
	HeaderSize uint16
	// OffsetToPoints is where the point records start.
	OffsetToPoints uint32
	VLRCount       uint32
	// Format is the point data record format, without the bits compressors set.
	Format uint8
	// Compressed says the format byte has the bit LAZ files set.
	Compressed bool
	// RecordLength is the size of a record, extra bytes included.
	RecordLength uint16
	// PointCount is the number of points.
	PointCount uint64
	// PointsByReturn counts points by return number, the first element holding
	// return 1. Before LAS 1.4 only 5 elements are stored.
	PointsByReturn [15]uint64
	// LegacyPointCount and LegacyPointsByReturn are the 32-bit counts. In LAS
	// 1.4 they are 0 for formats 6 to 10 and for files they can't describe.
	LegacyPointCount     uint32
	LegacyPointsByReturn [5]uint32
	Scale                [3]float64
	Offset               [3]float64
	Min                  [3]float64
	Max                  [3]float64
	// WaveformStart is where waveform data packets start (LAS 1.3 and later).
	WaveformStart uint64
	// EVLRStart and EVLRCount locate the extended VLRs (LAS 1.4).
	EVLRStart uint64
	EVLRCount uint32
	// UserHeaderData is whatever follows the header's fields, up to HeaderSize.
	UserHeaderData []byte
}

// VersionHeaderSize returns the size of the header of a LAS 1.x file.
func VersionHeaderSize(minor uint8) int {
	switch {
	case minor >= 4:
		return HeaderSize14
	case minor == 3:
		return HeaderSize13
	}
	return HeaderSize12
}

// ExtraBytes returns the number of extra bytes in each record.
func (h *Header) ExtraBytes() int {
	return int(h.RecordLength) - MinRecordLength(h.Format)
}

// ParseHeader parses the public header block at the start of data. If data is
// too short it returns a nil header and the size it needs, so the caller can read
// more, and need stays 0 once the header is complete.
func ParseHeader(data []byte) (h *Header, need int, err error) {
	if len(data) < 4 {
		return nil, HeaderSize12, nil
	}
	if string(data[:4]) != "LASF" {
		return nil, 0, ErrNotLAS
	}
	if len(data) < HeaderSize12 {
		return nil, HeaderSize12, nil
	}
	le := binary.LittleEndian
	h = &Header{
		FileSourceID:   le.Uint16(data[4:]),
		GlobalEncoding: le.Uint16(data[6:]),
		VersionMajor:   data[24],
		VersionMinor:   data[25],
		SystemID:       cString(data[26:58]),
		Software:       cString(data[58:90]),
		CreationDay:    le.Uint16(data[90:]),
		CreationYear:   le.Uint16(data[92:]),
		HeaderSize:     le.Uint16(data[94:]),
		OffsetToPoints: le.Uint32(data[96:]),
		VLRCount:       le.Uint32(data[100:]),
		RecordLength:   le.Uint16(data[105:]),
	}
	copy(h.GUID[:], data[8:24])
	if h.VersionMajor != 1 || h.VersionMinor > 4 {
		return nil, 0, fmt.Errorf("las: version %d.%d is not supported", h.VersionMajor, h.VersionMinor)
	}
	natural := VersionHeaderSize(h.VersionMinor)
	if int(h.HeaderSize) < natural {
		return nil, 0, fmt.Errorf("las: header of %d bytes in a LAS %d.%d file, which needs %d", h.HeaderSize, h.VersionMajor, h.VersionMinor, natural)
	}
	if len(data) < int(h.HeaderSize) {
		return nil, int(h.HeaderSize), nil
	}

	formatByte := data[104]
	h.Compressed = formatByte&0x80 != 0
	h.Format = formatByte & 0x3F
	min := MinRecordLength(h.Format)
	if min == 0 {
		return nil, 0, fmt.Errorf("las: unknown point format %d", h.Format)
	}
	if int(h.RecordLength) < min {
		return nil, 0, fmt.Errorf("las: records of %d bytes in point format %d, which needs %d", h.RecordLength, h.Format, min)
	}

	h.LegacyPointCount = le.Uint32(data[107:])
	for i := range h.LegacyPointsByReturn {
		h.LegacyPointsByReturn[i] = le.Uint32(data[111+4*i:])
	}
	for i := range 3 {
		h.Scale[i] = math.Float64frombits(le.Uint64(data[131+8*i:]))
		h.Offset[i] = math.Float64frombits(le.Uint64(data[155+8*i:]))
		h.Max[i] = math.Float64frombits(le.Uint64(data[179+16*i:]))
		h.Min[i] = math.Float64frombits(le.Uint64(data[187+16*i:]))
	}
	h.PointCount = uint64(h.LegacyPointCount)
	for i, n := range h.LegacyPointsByReturn {
		h.PointsByReturn[i] = uint64(n)
	}
	if h.VersionMinor >= 3 {
		h.WaveformStart = le.Uint64(data[227:])
	}
	if h.VersionMinor >= 4 {
		h.EVLRStart = le.Uint64(data[235:])
		h.EVLRCount = le.Uint32(data[243:])
		h.PointCount = le.Uint64(data[247:])
		for i := range h.PointsByReturn {
			h.PointsByReturn[i] = le.Uint64(data[255+8*i:])
		}
		if h.Format < 6 {
			if h.LegacyPointCount != 0 {
				h.PointCount = uint64(h.LegacyPointCount)
			}
			for i, n := range h.LegacyPointsByReturn {
				if n != 0 {
					h.PointsByReturn[i] = uint64(n)
				}
			}
		}
	}
	if int(h.HeaderSize) > natural {
		h.UserHeaderData = append([]byte(nil), data[natural:h.HeaderSize]...)
	}
	return h, 0, nil
}

// Marshal returns the header's bytes: its version's fields, then UserHeaderData.
// It sets the bits of the format byte from Compressed.
func (h *Header) Marshal() []byte {
	natural := VersionHeaderSize(h.VersionMinor)
	size := natural + len(h.UserHeaderData)
	data := make([]byte, size)
	le := binary.LittleEndian
	copy(data, "LASF")
	le.PutUint16(data[4:], h.FileSourceID)
	le.PutUint16(data[6:], h.GlobalEncoding)
	copy(data[8:24], h.GUID[:])
	data[24] = h.VersionMajor
	data[25] = h.VersionMinor
	copy(data[26:58], h.SystemID)
	copy(data[58:90], h.Software)
	le.PutUint16(data[90:], h.CreationDay)
	le.PutUint16(data[92:], h.CreationYear)
	le.PutUint16(data[94:], uint16(size))
	le.PutUint32(data[96:], h.OffsetToPoints)
	le.PutUint32(data[100:], h.VLRCount)
	data[104] = h.Format
	if h.Compressed {
		data[104] |= 0x80
	}
	le.PutUint16(data[105:], h.RecordLength)
	le.PutUint32(data[107:], h.LegacyPointCount)
	for i, n := range h.LegacyPointsByReturn {
		le.PutUint32(data[111+4*i:], n)
	}
	for i := range 3 {
		le.PutUint64(data[131+8*i:], math.Float64bits(h.Scale[i]))
		le.PutUint64(data[155+8*i:], math.Float64bits(h.Offset[i]))
		le.PutUint64(data[179+16*i:], math.Float64bits(h.Max[i]))
		le.PutUint64(data[187+16*i:], math.Float64bits(h.Min[i]))
	}
	if h.VersionMinor >= 3 {
		le.PutUint64(data[227:], h.WaveformStart)
	}
	if h.VersionMinor >= 4 {
		le.PutUint64(data[235:], h.EVLRStart)
		le.PutUint32(data[243:], h.EVLRCount)
		le.PutUint64(data[247:], h.PointCount)
		for i, n := range h.PointsByReturn {
			le.PutUint64(data[255+8*i:], n)
		}
	}
	copy(data[natural:], h.UserHeaderData)
	return data
}

// SetCounts sets the point counts as a writer stores them, legacy fields
// included: LAS 1.4 keeps them at 0 for formats 6 to 10 and for counts that
// don't fit, and earlier versions have nothing else. byReturn is indexed by
// return number minus one.
func (h *Header) SetCounts(count uint64, byReturn [15]uint64) {
	h.PointCount = count
	h.PointsByReturn = byReturn
	h.LegacyPointCount = 0
	h.LegacyPointsByReturn = [5]uint32{}
	if h.Format >= 6 || count > math.MaxUint32 {
		return
	}
	h.LegacyPointCount = uint32(count)
	for i := range h.LegacyPointsByReturn {
		if byReturn[i] > math.MaxUint32 {
			h.LegacyPointCount = 0
			h.LegacyPointsByReturn = [5]uint32{}
			return
		}
		h.LegacyPointsByReturn[i] = uint32(byReturn[i])
	}
}

// Bounds returns the bounding box the header records.
func (h *Header) Bounds() Bounds {
	return Bounds{
		MinX: h.Min[0], MinY: h.Min[1], MinZ: h.Min[2],
		MaxX: h.Max[0], MaxY: h.Max[1], MaxZ: h.Max[2],
	}
}

// cString returns the text before the first NUL.
func cString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// Bounds is an axis-aligned box in scaled coordinates. Both ends are inclusive.
type Bounds struct {
	MinX, MinY, MinZ float64
	MaxX, MaxY, MaxZ float64
}

// Contains reports whether a point is in the box.
func (b Bounds) Contains(x, y, z float64) bool {
	return x >= b.MinX && x <= b.MaxX && y >= b.MinY && y <= b.MaxY && z >= b.MinZ && z <= b.MaxZ
}

// Overlaps reports whether two boxes share at least a point.
func (b Bounds) Overlaps(o Bounds) bool {
	return b.MinX <= o.MaxX && b.MaxX >= o.MinX && b.MinY <= o.MaxY && b.MaxY >= o.MinY && b.MinZ <= o.MaxZ && b.MaxZ >= o.MinZ
}
