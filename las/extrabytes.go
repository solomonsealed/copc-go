package las

import (
	"encoding/binary"
	"fmt"
	"math"
)

// The VLR that describes extra bytes.
const (
	SpecUserID          = "LASF_Spec"
	ExtraBytesRecordID  = 4
	extraDescriptorSize = 192
)

// ExtraType is the data type of an extra-byte dimension, as the descriptor
// stores it.
type ExtraType uint8

// The data types of extra-byte dimensions. Types 11 to 20 are pairs of these, and
// 21 to 30 triples: LAS 1.4 has since removed them, and files still have them.
const (
	ExtraUndocumented ExtraType = iota // Options holds its size in bytes
	ExtraUint8
	ExtraInt8
	ExtraUint16
	ExtraInt16
	ExtraUint32
	ExtraInt32
	ExtraUint64
	ExtraInt64
	ExtraFloat32
	ExtraFloat64
)

// elements returns how many values a type has: 2 for a pair and 3 for a triple.
func (t ExtraType) elements() int { return (int(t)-1)/10 + 1 }

// Size returns the size of a value in bytes, tuples included, or 0 for undocumented
// bytes, whose descriptor knows their size, and for unknown types.
func (t ExtraType) Size() int {
	if t == ExtraUndocumented || t > 30 {
		return 0
	}
	elements := t.elements()
	switch (t-1)%10 + 1 {
	case ExtraUint8, ExtraInt8:
		return elements
	case ExtraUint16, ExtraInt16:
		return 2 * elements
	case ExtraUint32, ExtraInt32, ExtraFloat32:
		return 4 * elements
	}
	return 8 * elements
}

// Bits of ExtraDim.Options.
const (
	ExtraOptionNoData uint8 = 1 << iota
	ExtraOptionMin
	ExtraOptionMax
	ExtraOptionScale
	ExtraOptionOffset
)

// ExtraDim describes one dimension of the extra bytes.
type ExtraDim struct {
	Type ExtraType
	// Options holds the ExtraOption bits, or the size of undocumented bytes.
	Options     uint8
	Name        string
	Description string
	// NoData, Min and Max hold the raw bytes of a value of the type: they are
	// integers or floats by the type, in eight little-endian bytes. In a pair or a
	// triple, they, Scale and Offset are the first value's.
	NoData, Min, Max [8]byte
	Scale, Offset    float64
	// Rest holds the same for the second and third values of a pair or a triple.
	Rest [2]ExtraElement
	// Start is the dimension's byte offset in a point's extra bytes, and Size
	// its length.
	Start, Size int
}

// ExtraElement describes the second or third value of a pair or a triple, as the fields
// of the same names in ExtraDim describe the first.
type ExtraElement struct {
	NoData, Min, Max [8]byte
	Scale, Offset    float64
}

// ParseExtraBytes parses the record that describes extra bytes.
func ParseExtraBytes(data []byte) ([]ExtraDim, error) {
	if len(data)%extraDescriptorSize != 0 {
		return nil, fmt.Errorf("las: extra bytes record of %d bytes, not a multiple of %d", len(data), extraDescriptorSize)
	}
	dims := make([]ExtraDim, 0, len(data)/extraDescriptorSize)
	start := 0
	for i := 0; i+extraDescriptorSize <= len(data); i += extraDescriptorSize {
		d := data[i : i+extraDescriptorSize]
		e := ExtraDim{
			Type:        ExtraType(d[2]),
			Options:     d[3],
			Name:        cString(d[4:36]),
			Description: cString(d[160:192]),
			Start:       start,
		}
		copy(e.NoData[:], d[40:48])
		copy(e.Min[:], d[64:72])
		copy(e.Max[:], d[88:96])
		e.Scale = math.Float64frombits(binary.LittleEndian.Uint64(d[112:]))
		e.Offset = math.Float64frombits(binary.LittleEndian.Uint64(d[136:]))
		if e.Type == ExtraUndocumented {
			e.Size = int(e.Options)
		} else if e.Size = e.Type.Size(); e.Size == 0 {
			return nil, fmt.Errorf("las: extra bytes %q have unknown data type %d", e.Name, d[2])
		}
		for k := range e.Type.elements() - 1 {
			r, at := &e.Rest[k], 8*(k+1)
			copy(r.NoData[:], d[40+at:])
			copy(r.Min[:], d[64+at:])
			copy(r.Max[:], d[88+at:])
			r.Scale = math.Float64frombits(binary.LittleEndian.Uint64(d[112+at:]))
			r.Offset = math.Float64frombits(binary.LittleEndian.Uint64(d[136+at:]))
		}
		start += e.Size
		dims = append(dims, e)
	}
	return dims, nil
}

// MarshalExtraBytes returns the record that describes extra bytes.
func MarshalExtraBytes(dims []ExtraDim) []byte {
	data := make([]byte, 0, len(dims)*extraDescriptorSize)
	for _, e := range dims {
		d := make([]byte, extraDescriptorSize)
		d[2] = byte(e.Type)
		d[3] = e.Options
		copy(d[4:36], e.Name)
		copy(d[40:48], e.NoData[:])
		copy(d[64:72], e.Min[:])
		copy(d[88:96], e.Max[:])
		binary.LittleEndian.PutUint64(d[112:], math.Float64bits(e.Scale))
		binary.LittleEndian.PutUint64(d[136:], math.Float64bits(e.Offset))
		for k, r := range e.Rest {
			at := 8 * (k + 1)
			copy(d[40+at:], r.NoData[:])
			copy(d[64+at:], r.Min[:])
			copy(d[88+at:], r.Max[:])
			binary.LittleEndian.PutUint64(d[112+at:], math.Float64bits(r.Scale))
			binary.LittleEndian.PutUint64(d[136+at:], math.Float64bits(r.Offset))
		}
		copy(d[160:192], e.Description)
		data = append(data, d...)
	}
	return data
}

// ExtraDimsOf returns the dimensions the records of a file describe, or nil if
// they describe none. Like laspy, it ignores a description of more bytes than the
// records have.
func ExtraDimsOf(vlrs []VLR, extraSize int) ([]ExtraDim, error) {
	for i := range vlrs {
		if !vlrs[i].Is(SpecUserID, ExtraBytesRecordID) {
			continue
		}
		if extraSize == 0 {
			return nil, nil
		}
		dims, err := ParseExtraBytes(vlrs[i].Data)
		if err != nil {
			return nil, err
		}
		if n := len(dims); n > 0 && dims[n-1].Start+dims[n-1].Size > extraSize {
			return nil, fmt.Errorf("las: extra bytes record describes %d bytes of %d", dims[n-1].Start+dims[n-1].Size, extraSize)
		}
		return dims, nil
	}
	return nil, nil
}

// ExtraValues returns the raw bytes of an extra-byte dimension, n×Size of them,
// in point order.
func (p *Points) ExtraValues(d ExtraDim) []byte {
	out := make([]byte, 0, p.n*d.Size)
	for i := range p.n {
		start := i*p.ExtraSize + d.Start
		out = append(out, p.Extra[start:start+d.Size]...)
	}
	return out
}
