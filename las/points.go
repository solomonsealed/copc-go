package las

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
)

// Bits of Points.Flags.
const (
	FlagSynthetic uint8 = 1 << iota
	FlagKeyPoint
	FlagWithheld
	FlagOverlap
	FlagScanDirection
	FlagEdgeOfFlightLine
)

// Points holds points in columns, one slice per field, with only the requested
// fields allocated: a million points with XYZ and classification take 13 MB.
//
// Coordinates stay raw: the real X of point i is X[i]*Scale[0]+Offset[0], which
// RealX returns. All slices that are not nil have Len elements, except Extra,
// which has Len*ExtraSize.
type Points struct {
	// Format is the point format the columns came from or will go to.
	Format uint8
	// Scale and Offset turn raw coordinates into real ones.
	Scale, Offset [3]float64
	// Fields says which columns are present.
	Fields Field
	// ExtraSize is the number of extra bytes per point (in Extra, when selected).
	ExtraSize int
	// ExtraDims describes Extra, if the file does.
	ExtraDims []ExtraDim

	n int

	X, Y, Z   []int32
	Intensity []uint16
	// ReturnNumber and NumberOfReturns take 3 bits in formats 0 to 5, and 4 after.
	ReturnNumber, NumberOfReturns []uint8
	// Flags holds the Flag bits. FlagOverlap exists in formats 6 to 10 only.
	Flags []uint8
	// Classification takes 5 bits in formats 0 to 5, and 8 after.
	Classification []uint8
	// ScanAngle is raw: whole degrees in formats 0 to 5 (a signed byte on disk),
	// and units of 0.006 degrees after. ScanAngleDegrees converts it.
	ScanAngle     []int16
	UserData      []uint8
	PointSourceID []uint16
	GPSTime       []float64
	Red           []uint16
	Green         []uint16
	Blue          []uint16
	NIR           []uint16
	// ScannerChannel is in formats 6 to 10 only.
	ScannerChannel []uint8

	WavePacketIndex []uint8
	WaveOffset      []uint64
	WaveSize        []uint32
	WaveLocation    []float32
	WaveXT          []float32
	WaveYT          []float32
	WaveZT          []float32

	// Extra holds each point's extra bytes, ExtraSize bytes per point.
	Extra []byte
}

// NewPoints returns n points of a format with zero values, allocating the
// columns of fields that the format has.
func NewPoints(format uint8, extraSize int, fields Field, n int) *Points {
	p := &Points{Format: format, ExtraSize: extraSize, Fields: fields & Available(format, extraSize)}
	p.Resize(n)
	return p
}

// hasScale reports whether the points say what their raw coordinates mean.
func (p *Points) hasScale() bool { return p.Scale != [3]float64{} || p.Offset != [3]float64{} }

// Len returns the number of points.
func (p *Points) Len() int { return p.n }

// Resize sets the number of points, keeping the values that stay and setting new
// ones to zero.
func (p *Points) Resize(n int) {
	f := p.Fields
	if f&XYZ != 0 {
		p.X = resize(p.X, n)
		p.Y = resize(p.Y, n)
		p.Z = resize(p.Z, n)
	}
	if f&Intensity != 0 {
		p.Intensity = resize(p.Intensity, n)
	}
	if f&Returns != 0 {
		p.ReturnNumber = resize(p.ReturnNumber, n)
		p.NumberOfReturns = resize(p.NumberOfReturns, n)
	}
	if f&Flags != 0 {
		p.Flags = resize(p.Flags, n)
	}
	if f&Classification != 0 {
		p.Classification = resize(p.Classification, n)
	}
	if f&ScanAngle != 0 {
		p.ScanAngle = resize(p.ScanAngle, n)
	}
	if f&UserData != 0 {
		p.UserData = resize(p.UserData, n)
	}
	if f&PointSourceID != 0 {
		p.PointSourceID = resize(p.PointSourceID, n)
	}
	if f&GPSTime != 0 {
		p.GPSTime = resize(p.GPSTime, n)
	}
	if f&RGB != 0 {
		p.Red = resize(p.Red, n)
		p.Green = resize(p.Green, n)
		p.Blue = resize(p.Blue, n)
	}
	if f&NIR != 0 {
		p.NIR = resize(p.NIR, n)
	}
	if f&ScannerChannel != 0 {
		p.ScannerChannel = resize(p.ScannerChannel, n)
	}
	if f&WavePacket != 0 {
		p.WavePacketIndex = resize(p.WavePacketIndex, n)
		p.WaveOffset = resize(p.WaveOffset, n)
		p.WaveSize = resize(p.WaveSize, n)
		p.WaveLocation = resize(p.WaveLocation, n)
		p.WaveXT = resize(p.WaveXT, n)
		p.WaveYT = resize(p.WaveYT, n)
		p.WaveZT = resize(p.WaveZT, n)
	}
	if f&ExtraBytes != 0 {
		p.Extra = resize(p.Extra, n*p.ExtraSize)
	}
	p.n = n
}

// resize returns s with n elements, growing it once to the size asked for.
func resize[T any](s []T, n int) []T {
	if n <= len(s) {
		return s[:n]
	}
	if n <= cap(s) {
		old := len(s)
		s = s[:n]
		clear(s[old:])
		return s
	}
	return append(s, make([]T, n-len(s))...)
}

// Real returns the real coordinate of a raw one. The conversion keeps the compiler
// from fusing the multiplication and the addition, which it does only on some
// platforms, so the result is the same on all of them.
func Real(raw int32, scale, offset float64) float64 {
	return float64(float64(raw)*scale) + offset
}

// RealX returns the real X of point i.
func (p *Points) RealX(i int) float64 { return Real(p.X[i], p.Scale[0], p.Offset[0]) }

// RealY returns the real Y of point i.
func (p *Points) RealY(i int) float64 { return Real(p.Y[i], p.Scale[1], p.Offset[1]) }

// RealZ returns the real Z of point i.
func (p *Points) RealZ(i int) float64 { return Real(p.Z[i], p.Scale[2], p.Offset[2]) }

// ScanAngleDegrees returns the scan angle of point i in degrees.
func (p *Points) ScanAngleDegrees(i int) float64 {
	if IsExtended(p.Format) {
		return float64(p.ScanAngle[i]) * 0.006
	}
	return float64(p.ScanAngle[i])
}

// Unpack writes n records into the columns from point at on, which must fit.
// recordLength includes extra bytes.
func (p *Points) Unpack(at int, records []byte, n, recordLength int) error {
	if len(records) < n*recordLength {
		return fmt.Errorf("las: %d records of %d bytes in %d bytes", n, recordLength, len(records))
	}
	if at+n > p.n || at < 0 {
		return fmt.Errorf("las: %d records at point %d of %d", n, at, p.n)
	}
	if min := MinRecordLength(p.Format); recordLength < min+p.ExtraSize {
		return fmt.Errorf("las: records of %d bytes in point format %d with %d extra bytes", recordLength, p.Format, p.ExtraSize)
	}
	if IsExtended(p.Format) {
		p.unpackExtended(at, records, n, recordLength)
	} else {
		p.unpackLegacy(at, records, n, recordLength)
	}
	le := binary.LittleEndian
	f := p.Fields
	if f&(RGB|NIR|WavePacket|ExtraBytes) == 0 {
		return nil
	}
	rgb, nir, wave := colorOffsets(p.Format)
	min := MinRecordLength(p.Format)
	for i := range n {
		r := records[i*recordLength:]
		j := at + i
		if f&RGB != 0 {
			p.Red[j] = le.Uint16(r[rgb:])
			p.Green[j] = le.Uint16(r[rgb+2:])
			p.Blue[j] = le.Uint16(r[rgb+4:])
		}
		if f&NIR != 0 {
			p.NIR[j] = le.Uint16(r[nir:])
		}
		if f&WavePacket != 0 {
			w := r[wave:]
			p.WavePacketIndex[j] = w[0]
			p.WaveOffset[j] = le.Uint64(w[1:])
			p.WaveSize[j] = le.Uint32(w[9:])
			p.WaveLocation[j] = math.Float32frombits(le.Uint32(w[13:]))
			p.WaveXT[j] = math.Float32frombits(le.Uint32(w[17:]))
			p.WaveYT[j] = math.Float32frombits(le.Uint32(w[21:]))
			p.WaveZT[j] = math.Float32frombits(le.Uint32(w[25:]))
		}
		if f&ExtraBytes != 0 {
			copy(p.Extra[j*p.ExtraSize:(j+1)*p.ExtraSize], r[min:])
		}
	}
	return nil
}

// colorOffsets returns where colour, near infrared and the wave packet are in a
// format's records, whichever exist.
func colorOffsets(format uint8) (rgb, nir, wave int) {
	switch format {
	case 2:
		rgb = 20
	case 3:
		rgb = 28
	case 4:
		wave = 28
	case 5:
		rgb, wave = 28, 34
	case 7:
		rgb = 30
	case 8:
		rgb, nir = 30, 36
	case 9:
		wave = 30
	case 10:
		rgb, nir, wave = 30, 36, 38
	}
	return rgb, nir, wave
}

func (p *Points) unpackLegacy(at int, records []byte, n, size int) {
	le := binary.LittleEndian
	f := p.Fields
	for i := range n {
		r := records[i*size:]
		j := at + i
		if f&XYZ != 0 {
			p.X[j] = int32(le.Uint32(r))
			p.Y[j] = int32(le.Uint32(r[4:]))
			p.Z[j] = int32(le.Uint32(r[8:]))
		}
		if f&Intensity != 0 {
			p.Intensity[j] = le.Uint16(r[12:])
		}
		if f&Returns != 0 {
			p.ReturnNumber[j] = r[14] & 7
			p.NumberOfReturns[j] = r[14] >> 3 & 7
		}
		if f&Flags != 0 {
			p.Flags[j] = r[15]>>5 | r[14]>>6<<4
		}
		if f&Classification != 0 {
			p.Classification[j] = r[15] & 31
		}
		if f&ScanAngle != 0 {
			p.ScanAngle[j] = int16(int8(r[16]))
		}
		if f&UserData != 0 {
			p.UserData[j] = r[17]
		}
		if f&PointSourceID != 0 {
			p.PointSourceID[j] = le.Uint16(r[18:])
		}
		if f&GPSTime != 0 {
			p.GPSTime[j] = math.Float64frombits(le.Uint64(r[20:]))
		}
	}
}

func (p *Points) unpackExtended(at int, records []byte, n, size int) {
	le := binary.LittleEndian
	f := p.Fields
	for i := range n {
		r := records[i*size:]
		j := at + i
		if f&XYZ != 0 {
			p.X[j] = int32(le.Uint32(r))
			p.Y[j] = int32(le.Uint32(r[4:]))
			p.Z[j] = int32(le.Uint32(r[8:]))
		}
		if f&Intensity != 0 {
			p.Intensity[j] = le.Uint16(r[12:])
		}
		if f&Returns != 0 {
			p.ReturnNumber[j] = r[14] & 15
			p.NumberOfReturns[j] = r[14] >> 4
		}
		if f&Flags != 0 {
			p.Flags[j] = r[15]&15 | r[15]>>6<<4
		}
		if f&ScannerChannel != 0 {
			p.ScannerChannel[j] = r[15] >> 4 & 3
		}
		if f&Classification != 0 {
			p.Classification[j] = r[16]
		}
		if f&UserData != 0 {
			p.UserData[j] = r[17]
		}
		if f&ScanAngle != 0 {
			p.ScanAngle[j] = int16(le.Uint16(r[18:]))
		}
		if f&PointSourceID != 0 {
			p.PointSourceID[j] = le.Uint16(r[20:])
		}
		if f&GPSTime != 0 {
			p.GPSTime[j] = math.Float64frombits(le.Uint64(r[22:]))
		}
	}
}

// Pack appends the records of points [from, to) to dst. Columns that are not
// present are written as zero. It refuses values that don't fit the format, such
// as a return number above 7 in format 1.
func (p *Points) Pack(dst []byte, from, to int) ([]byte, error) {
	if from < 0 || to > p.n || from > to {
		return nil, fmt.Errorf("las: points %d to %d of %d", from, to, p.n)
	}
	min := MinRecordLength(p.Format)
	if min == 0 {
		return nil, fmt.Errorf("las: unknown point format %d", p.Format)
	}
	size := min + p.ExtraSize
	start := len(dst)
	dst = slices.Grow(dst, (to-from)*size)[:start+(to-from)*size]
	clear(dst[start:])
	le := binary.LittleEndian
	f := p.Fields
	ext := IsExtended(p.Format)
	rgb, nir, wave := colorOffsets(p.Format)
	maxReturn := uint8(7)
	if ext {
		maxReturn = 15
	}
	for j := from; j < to; j++ {
		r := dst[start+(j-from)*size:]
		if f&XYZ != 0 {
			le.PutUint32(r, uint32(p.X[j]))
			le.PutUint32(r[4:], uint32(p.Y[j]))
			le.PutUint32(r[8:], uint32(p.Z[j]))
		}
		if f&Intensity != 0 {
			le.PutUint16(r[12:], p.Intensity[j])
		}
		if f&Returns != 0 {
			if p.ReturnNumber[j] > maxReturn || p.NumberOfReturns[j] > maxReturn {
				return nil, fmt.Errorf("las: point %d has return %d of %d in format %d", j, p.ReturnNumber[j], p.NumberOfReturns[j], p.Format)
			}
		}
		if ext {
			if f&Returns != 0 {
				r[14] = p.ReturnNumber[j] | p.NumberOfReturns[j]<<4
			}
			if f&Flags != 0 {
				r[15] = p.Flags[j]&15 | (p.Flags[j]>>4&3)<<6
			}
			if f&ScannerChannel != 0 {
				if p.ScannerChannel[j] > 3 {
					return nil, fmt.Errorf("las: point %d has scanner channel %d", j, p.ScannerChannel[j])
				}
				r[15] |= p.ScannerChannel[j] << 4
			}
			if f&Classification != 0 {
				r[16] = p.Classification[j]
			}
			if f&UserData != 0 {
				r[17] = p.UserData[j]
			}
			if f&ScanAngle != 0 {
				le.PutUint16(r[18:], uint16(p.ScanAngle[j]))
			}
			if f&PointSourceID != 0 {
				le.PutUint16(r[20:], p.PointSourceID[j])
			}
			if f&GPSTime != 0 {
				le.PutUint64(r[22:], math.Float64bits(p.GPSTime[j]))
			}
		} else {
			if f&Returns != 0 {
				r[14] = p.ReturnNumber[j] | p.NumberOfReturns[j]<<3
			}
			if f&Flags != 0 {
				r[14] |= (p.Flags[j] >> 4 & 3) << 6
				r[15] = (p.Flags[j] & 7) << 5
			}
			if f&Classification != 0 {
				if p.Classification[j] > 31 {
					return nil, fmt.Errorf("las: point %d has class %d in format %d", j, p.Classification[j], p.Format)
				}
				r[15] |= p.Classification[j]
			}
			if f&ScanAngle != 0 {
				if p.ScanAngle[j] < -128 || p.ScanAngle[j] > 127 {
					return nil, fmt.Errorf("las: point %d has scan angle %d in format %d", j, p.ScanAngle[j], p.Format)
				}
				r[16] = byte(int8(p.ScanAngle[j]))
			}
			if f&UserData != 0 {
				r[17] = p.UserData[j]
			}
			if f&PointSourceID != 0 {
				le.PutUint16(r[18:], p.PointSourceID[j])
			}
			if f&GPSTime != 0 {
				le.PutUint64(r[20:], math.Float64bits(p.GPSTime[j]))
			}
		}
		if f&RGB != 0 {
			le.PutUint16(r[rgb:], p.Red[j])
			le.PutUint16(r[rgb+2:], p.Green[j])
			le.PutUint16(r[rgb+4:], p.Blue[j])
		}
		if f&NIR != 0 {
			le.PutUint16(r[nir:], p.NIR[j])
		}
		if f&WavePacket != 0 {
			w := r[wave:]
			w[0] = p.WavePacketIndex[j]
			le.PutUint64(w[1:], p.WaveOffset[j])
			le.PutUint32(w[9:], p.WaveSize[j])
			le.PutUint32(w[13:], math.Float32bits(p.WaveLocation[j]))
			le.PutUint32(w[17:], math.Float32bits(p.WaveXT[j]))
			le.PutUint32(w[21:], math.Float32bits(p.WaveYT[j]))
			le.PutUint32(w[25:], math.Float32bits(p.WaveZT[j]))
		}
		if f&ExtraBytes != 0 {
			copy(r[min:size], p.Extra[j*p.ExtraSize:(j+1)*p.ExtraSize])
		}
	}
	return dst, nil
}

// Keep moves the points whose mask is true to the front, in order, and drops the
// others. It keeps the columns' capacity.
func (p *Points) Keep(mask []bool) {
	n := 0
	f := p.Fields
	for i, keep := range mask {
		if !keep {
			continue
		}
		if i != n {
			p.copyPoint(n, p, i, f)
		}
		n++
	}
	p.Resize(n)
}

// AppendPoints appends o's points. Both must have the same format, scale and offset,
// and the columns p has and o lacks get zeros.
func (p *Points) AppendPoints(o *Points) error {
	if o.Format != p.Format || o.ExtraSize != p.ExtraSize {
		return fmt.Errorf("las: appending points of format %d with %d extra bytes to format %d with %d", o.Format, o.ExtraSize, p.Format, p.ExtraSize)
	}
	if p.hasScale() && o.hasScale() && (p.Scale != o.Scale || p.Offset != o.Offset) {
		return fmt.Errorf("las: appending points with scale %v and offset %v to points with scale %v and offset %v", o.Scale, o.Offset, p.Scale, p.Offset)
	}
	if !p.hasScale() {
		p.Scale, p.Offset = o.Scale, o.Offset
	}
	start := p.n
	p.Resize(start + o.n)
	f := p.Fields & o.Fields
	put(f&XYZ, p.X, start, o.X)
	put(f&XYZ, p.Y, start, o.Y)
	put(f&XYZ, p.Z, start, o.Z)
	put(f&Intensity, p.Intensity, start, o.Intensity)
	put(f&Returns, p.ReturnNumber, start, o.ReturnNumber)
	put(f&Returns, p.NumberOfReturns, start, o.NumberOfReturns)
	put(f&Flags, p.Flags, start, o.Flags)
	put(f&Classification, p.Classification, start, o.Classification)
	put(f&ScanAngle, p.ScanAngle, start, o.ScanAngle)
	put(f&UserData, p.UserData, start, o.UserData)
	put(f&PointSourceID, p.PointSourceID, start, o.PointSourceID)
	put(f&GPSTime, p.GPSTime, start, o.GPSTime)
	put(f&RGB, p.Red, start, o.Red)
	put(f&RGB, p.Green, start, o.Green)
	put(f&RGB, p.Blue, start, o.Blue)
	put(f&NIR, p.NIR, start, o.NIR)
	put(f&ScannerChannel, p.ScannerChannel, start, o.ScannerChannel)
	put(f&WavePacket, p.WavePacketIndex, start, o.WavePacketIndex)
	put(f&WavePacket, p.WaveOffset, start, o.WaveOffset)
	put(f&WavePacket, p.WaveSize, start, o.WaveSize)
	put(f&WavePacket, p.WaveLocation, start, o.WaveLocation)
	put(f&WavePacket, p.WaveXT, start, o.WaveXT)
	put(f&WavePacket, p.WaveYT, start, o.WaveYT)
	put(f&WavePacket, p.WaveZT, start, o.WaveZT)
	put(f&ExtraBytes, p.Extra, start*p.ExtraSize, o.Extra)
	return nil
}

// put copies a column to another from element at on, if both Points have its field.
func put[T any](field Field, dst []T, at int, src []T) {
	if field != 0 {
		copy(dst[at:], src)
	}
}

// copyPoint sets point i from point j of o, for the columns in f.
func (p *Points) copyPoint(i int, o *Points, j int, f Field) {
	if f&XYZ != 0 {
		p.X[i], p.Y[i], p.Z[i] = o.X[j], o.Y[j], o.Z[j]
	}
	if f&Intensity != 0 {
		p.Intensity[i] = o.Intensity[j]
	}
	if f&Returns != 0 {
		p.ReturnNumber[i], p.NumberOfReturns[i] = o.ReturnNumber[j], o.NumberOfReturns[j]
	}
	if f&Flags != 0 {
		p.Flags[i] = o.Flags[j]
	}
	if f&Classification != 0 {
		p.Classification[i] = o.Classification[j]
	}
	if f&ScanAngle != 0 {
		p.ScanAngle[i] = o.ScanAngle[j]
	}
	if f&UserData != 0 {
		p.UserData[i] = o.UserData[j]
	}
	if f&PointSourceID != 0 {
		p.PointSourceID[i] = o.PointSourceID[j]
	}
	if f&GPSTime != 0 {
		p.GPSTime[i] = o.GPSTime[j]
	}
	if f&RGB != 0 {
		p.Red[i], p.Green[i], p.Blue[i] = o.Red[j], o.Green[j], o.Blue[j]
	}
	if f&NIR != 0 {
		p.NIR[i] = o.NIR[j]
	}
	if f&ScannerChannel != 0 {
		p.ScannerChannel[i] = o.ScannerChannel[j]
	}
	if f&WavePacket != 0 {
		p.WavePacketIndex[i] = o.WavePacketIndex[j]
		p.WaveOffset[i] = o.WaveOffset[j]
		p.WaveSize[i] = o.WaveSize[j]
		p.WaveLocation[i] = o.WaveLocation[j]
		p.WaveXT[i], p.WaveYT[i], p.WaveZT[i] = o.WaveXT[j], o.WaveYT[j], o.WaveZT[j]
	}
	if f&ExtraBytes != 0 {
		copy(p.Extra[i*p.ExtraSize:(i+1)*p.ExtraSize], o.Extra[j*o.ExtraSize:(j+1)*o.ExtraSize])
	}
}
