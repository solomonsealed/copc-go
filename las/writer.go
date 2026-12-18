package las

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

// Output is where a writer puts a file. It takes the bytes front to back, and
// PatchStart then overwrites the beginning, which is how the header gets its
// counts: a file output seeks back, and a multipart upload sends its first part
// last.
type Output interface {
	io.Writer
	// PatchStart overwrites the first len(p) bytes, which were already written.
	PatchStart(p []byte) error
}

// FileOutput writes to a file, from its start.
type FileOutput struct {
	File *os.File
}

func (o FileOutput) Write(p []byte) (int, error) { return o.File.Write(p) }

// PatchStart overwrites the start of the file, leaving its position alone.
func (o FileOutput) PatchStart(p []byte) error {
	_, err := o.File.WriteAt(p, 0)
	return err
}

// MemoryOutput collects a file in memory.
type MemoryOutput struct {
	Data []byte
}

func (o *MemoryOutput) Write(p []byte) (int, error) {
	o.Data = append(o.Data, p...)
	return len(p), nil
}

// PatchStart overwrites the start of the data.
func (o *MemoryOutput) PatchStart(p []byte) error {
	if len(p) > len(o.Data) {
		return fmt.Errorf("las: patching %d bytes of %d", len(p), len(o.Data))
	}
	copy(o.Data, p)
	return nil
}

// Inventory adds up what a file's header says about its points: their count, how
// many have each return number, and their raw bounds. It keeps the range of GPS
// times too, which COPC's info record wants.
type Inventory struct {
	Format uint8
	Count  uint64
	// ByReturn counts points by return number, the first element for return 1.
	// Return 0 counts towards nothing.
	ByReturn [15]uint64
	Min, Max [3]int32
	// GPSMin and GPSMax are the range of GPS times, if the format has them.
	GPSMin, GPSMax float64
	hasBounds      bool
}

// AddRecords adds n records of a format, of recordLength bytes.
func (inv *Inventory) AddRecords(records []byte, n, recordLength int) {
	mask := byte(7)
	gpsAt := 20
	if IsExtended(inv.Format) {
		mask = 15
		gpsAt = 22
	}
	hasGPS := HasGPSTime(inv.Format)
	le := binary.LittleEndian
	for i := range n {
		r := records[i*recordLength:]
		x, y, z := int32(le.Uint32(r)), int32(le.Uint32(r[4:])), int32(le.Uint32(r[8:]))
		if ret := r[14] & mask; ret > 0 {
			inv.ByReturn[ret-1]++
		}
		var gps float64
		if hasGPS {
			gps = math.Float64frombits(le.Uint64(r[gpsAt:]))
		}
		if !inv.hasBounds {
			inv.Min, inv.Max, inv.hasBounds = [3]int32{x, y, z}, [3]int32{x, y, z}, true
			inv.GPSMin, inv.GPSMax = gps, gps
			continue
		}
		inv.Min[0], inv.Max[0] = min(inv.Min[0], x), max(inv.Max[0], x)
		inv.Min[1], inv.Max[1] = min(inv.Min[1], y), max(inv.Max[1], y)
		inv.Min[2], inv.Max[2] = min(inv.Min[2], z), max(inv.Max[2], z)
		inv.GPSMin, inv.GPSMax = min(inv.GPSMin, gps), max(inv.GPSMax, gps)
	}
	inv.Count += uint64(n)
}

// Merge adds another inventory of the same format.
func (inv *Inventory) Merge(o *Inventory) {
	inv.Count += o.Count
	for i, n := range o.ByReturn {
		inv.ByReturn[i] += n
	}
	if !o.hasBounds {
		return
	}
	if !inv.hasBounds {
		inv.Min, inv.Max, inv.hasBounds = o.Min, o.Max, true
		inv.GPSMin, inv.GPSMax = o.GPSMin, o.GPSMax
		return
	}
	for i := range 3 {
		inv.Min[i], inv.Max[i] = min(inv.Min[i], o.Min[i]), max(inv.Max[i], o.Max[i])
	}
	inv.GPSMin, inv.GPSMax = min(inv.GPSMin, o.GPSMin), max(inv.GPSMax, o.GPSMax)
}

// Apply writes the inventory into a header: counts always, and bounds if there are
// points, as LASzip does. Where a scale is negative, the bounds are ordered after
// scaling, which LASzip's and laspy's are not: see DECISIONS.md.
func (inv *Inventory) Apply(h *Header) {
	h.SetCounts(inv.Count, inv.ByReturn)
	if !inv.hasBounds {
		return
	}
	for i := range 3 {
		// Negative scales reverse the raw extrema, not the header's bounds.
		a := Real(inv.Min[i], h.Scale[i], h.Offset[i])
		b := Real(inv.Max[i], h.Scale[i], h.Offset[i])
		h.Min[i], h.Max[i] = min(a, b), max(a, b)
	}
}

// ErrClosed is returned by a writer used after Close.
var ErrClosed = errors.New("las: writer is closed")

// CheckCount refuses more points than a header's version can say: before LAS 1.4, its only
// count has 32 bits, and a count that doesn't fit would read as no points at all.
func (h *Header) CheckCount(count uint64) error {
	if h.VersionMinor < 4 && count > math.MaxUint32 {
		return fmt.Errorf("las: %d points in a LAS 1.%d file, which holds at most %d", count, h.VersionMinor, uint64(math.MaxUint32))
	}
	return nil
}

// CheckPoints refuses points that do not belong in records of this header: of another
// format, or with other scales and offsets, whose raw coordinates mean something else.
// Points without any scale or offset are taken to be in the header's.
func (h *Header) CheckPoints(p *Points) error {
	if p.Format != h.Format || MinRecordLength(p.Format)+p.ExtraSize != int(h.RecordLength) {
		return fmt.Errorf("las: points of format %d with %d extra bytes in records of format %d and %d bytes", p.Format, p.ExtraSize, h.Format, h.RecordLength)
	}
	if !p.hasScale() {
		return nil
	}
	if p.Scale != h.Scale || p.Offset != h.Offset {
		return fmt.Errorf("las: points with scale %v and offset %v in a file with scale %v and offset %v", p.Scale, p.Offset, h.Scale, h.Offset)
	}
	return nil
}

// Writer writes an uncompressed LAS file.
type Writer struct {
	out    Output
	h      Header
	evlrs  []VLR
	inv    Inventory
	closed bool
}

// NewWriter starts a LAS file with a header and VLRs. The header's offsets, VLR
// count, counts and bounds are filled in; RecordLength must hold the format's
// fields and any extra bytes. EVLRs follow the points, in LAS 1.4 only.
func NewWriter(out Output, h *Header, vlrs, evlrs []VLR) (*Writer, error) {
	w := &Writer{out: out, h: *h, evlrs: evlrs}
	w.h.Compressed = false
	if len(evlrs) > 0 && w.h.VersionMinor < 4 {
		return nil, fmt.Errorf("las: EVLRs in a LAS 1.%d file", w.h.VersionMinor)
	}
	if err := w.h.Prepare(vlrs); err != nil {
		return nil, err
	}
	var section []byte
	for _, v := range vlrs {
		var err error
		if section, err = AppendVLR(section, v); err != nil {
			return nil, err
		}
	}
	if w.h.VersionMinor == 0 {
		// LAS 1.0 has a signature between the VLRs and the points.
		section = append(section, 0xDD, 0xCC)
		w.h.OffsetToPoints += 2
	}
	w.inv.Format = w.h.Format
	if _, err := out.Write(w.h.Marshal()); err != nil {
		return nil, err
	}
	if _, err := out.Write(section); err != nil {
		return nil, err
	}
	return w, nil
}

// Prepare checks a header about to be written, and sets its size, offset to points and
// VLR count for these VLRs. What it says of things after the points is cleared: a header
// copied from another file must not point at that file's EVLRs and waveform data.
func (h *Header) Prepare(vlrs []VLR) error {
	h.EVLRStart, h.EVLRCount, h.WaveformStart = 0, 0, 0
	if h.VersionMajor != 1 || h.VersionMinor > 4 {
		return fmt.Errorf("las: writing version %d.%d", h.VersionMajor, h.VersionMinor)
	}
	min := MinRecordLength(h.Format)
	if min == 0 {
		return fmt.Errorf("las: unknown point format %d", h.Format)
	}
	if int(h.RecordLength) < min {
		return fmt.Errorf("las: records of %d bytes in point format %d, which needs %d", h.RecordLength, h.Format, min)
	}
	needs := uint8(0)
	switch {
	case IsExtended(h.Format):
		needs = 4
	case HasWavePacket(h.Format):
		needs = 3
	case HasRGB(h.Format):
		needs = 2
	}
	if h.VersionMinor < needs {
		return fmt.Errorf("las: point format %d in a LAS 1.%d file", h.Format, h.VersionMinor)
	}
	size := VersionHeaderSize(h.VersionMinor) + len(h.UserHeaderData)
	if size > math.MaxUint16 {
		return fmt.Errorf("las: header of %d bytes", size)
	}
	total := int64(size)
	for i := range vlrs {
		if len(vlrs[i].Data) > math.MaxUint16 {
			return fmt.Errorf("las: VLR %q, %d of %d bytes: only an EVLR holds more than 65535", vlrs[i].UserID, vlrs[i].RecordID, len(vlrs[i].Data))
		}
		total += VLRHeaderSize + int64(len(vlrs[i].Data))
	}
	if total > math.MaxUint32 {
		return fmt.Errorf("las: %d bytes of header and VLRs", total)
	}
	h.HeaderSize = uint16(size)
	h.OffsetToPoints = uint32(total)
	h.VLRCount = uint32(len(vlrs))
	return nil
}

// WriteRecords writes n records.
func (w *Writer) WriteRecords(records []byte, n int) error {
	if w.closed {
		return ErrClosed
	}
	size := int(w.h.RecordLength)
	if len(records) < n*size {
		return fmt.Errorf("las: %d records of %d bytes in %d bytes", n, size, len(records))
	}
	if err := w.h.CheckCount(w.inv.Count + uint64(n)); err != nil {
		return err
	}
	w.inv.AddRecords(records, n, size)
	_, err := w.out.Write(records[:n*size])
	return err
}

// WritePoints writes points, packing their columns into records.
func (w *Writer) WritePoints(p *Points) error {
	if err := w.h.CheckPoints(p); err != nil {
		return err
	}
	records, err := p.Pack(nil, 0, p.Len())
	if err != nil {
		return err
	}
	return w.WriteRecords(records, p.Len())
}

// Close writes the EVLRs and patches the header with the counts and bounds of the
// points written. It does not close the output.
func (w *Writer) Close() error {
	if w.closed {
		return ErrClosed
	}
	w.closed = true
	if len(w.evlrs) > 0 {
		var data []byte
		for _, v := range w.evlrs {
			data = AppendEVLR(data, v)
		}
		w.h.EVLRStart = uint64(w.h.OffsetToPoints) + w.inv.Count*uint64(w.h.RecordLength)
		w.h.EVLRCount = uint32(len(w.evlrs))
		if _, err := w.out.Write(data); err != nil {
			return err
		}
	}
	w.inv.Apply(&w.h)
	return w.out.PatchStart(w.h.Marshal())
}
