package copc

import (
	"context"
	"fmt"
	"sort"

	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// Report is what Validate found.
type Report struct {
	// Nodes and Points count what the hierarchy holds.
	Nodes  int
	Points uint64
	// Errors are ways the file breaks the COPC specification; Warnings are what
	// copc-validator warns about.
	Errors, Warnings []string
}

func (r *Report) errorf(format string, args ...any) {
	if len(r.Errors) < 100 {
		r.Errors = append(r.Errors, fmt.Sprintf(format, args...))
	}
}

func (r *Report) warnf(format string, args ...any) {
	if len(r.Warnings) < 100 {
		r.Warnings = append(r.Warnings, fmt.Sprintf(format, args...))
	}
}

// Validate checks what the COPC specification and copc-validator ask of a file: the
// records, the chunks and the hierarchy, whose entries must lead to all the points and
// no others. With deep, it decodes every node too, to check that its points lie in its
// cube and are in order of GPS time. An error says the check itself could not go on.
func (f *File) Validate(ctx context.Context, deep bool) (*Report, error) {
	r := &Report{}
	h := f.Header()
	if h.GlobalEncoding&las.EncodingWKT == 0 {
		r.errorf("the header's global encoding has no WKT bit")
	}
	if h.HeaderSize != las.HeaderSize14 {
		r.errorf("a header of %d bytes", h.HeaderSize)
	}
	evlrs, err := f.EVLRs(ctx)
	if err != nil {
		return nil, err
	}
	if f.CRS() == "" && las.WKT(evlrs) == "" {
		r.errorf("no WKT record")
	}
	v := f.reader.lazVLR
	if v != nil && !v.Variable() {
		r.errorf("fixed chunks of %d points: COPC needs variable chunks", v.ChunkSize)
	}
	vlrs := f.VLRs()
	if len(vlrs) < 2 || !vlrs[1].Is(laz.UserID, laz.RecordID) {
		r.warnf("the LASzip record does not follow the info record")
	}
	info := f.Info()
	if info.HalfSize <= 0 || info.Spacing <= 0 {
		r.errorf("an octree of half-size %v and spacing %v", info.HalfSize, info.Spacing)
	}
	if b := h.Bounds(); h.PointCount > 0 && !f.info.Cube(RootKey).Overlaps(b) {
		r.errorf("the header's bounds %+v are outside the root's cube", b)
	}

	hierarchy := false
	for _, e := range evlrs {
		hierarchy = hierarchy || e.Is(InfoUserID, HierarchyRecordID)
	}
	if !hierarchy {
		r.errorf("no hierarchy EVLR")
	}

	var entries []Entry
	if err := f.Walk(ctx, func(e Entry) error {
		if e.PointCount > 0 {
			entries = append(entries, e)
			r.Nodes++
			r.Points += uint64(e.PointCount)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if r.Points != h.PointCount {
		r.errorf("the hierarchy holds %d points, and the header says %d", r.Points, h.PointCount)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Offset < entries[j].Offset })
	for i, e := range entries {
		if e.Offset < uint64(h.OffsetToPoints)+8 {
			r.errorf("node %s at byte %d, before the points", e.Key, e.Offset)
		}
		if i > 0 && entries[i-1].Offset+uint64(entries[i-1].Size) > e.Offset {
			r.errorf("nodes %s and %s overlap", entries[i-1].Key, e.Key)
		}
	}
	// The chunk table lists every node, in file order, for a reader that reads the file
	// as LAZ.
	if chunks, err := f.reader.ChunkTable(ctx); err != nil {
		r.errorf("chunk table: %v", err)
	} else if len(chunks) != len(entries) {
		r.errorf("%d chunks in the table, and %d nodes", len(chunks), len(entries))
	} else {
		for i, c := range chunks {
			e := entries[i]
			if uint64(c.Offset) != e.Offset || c.Size != int64(e.Size) || c.Points != uint64(e.PointCount) {
				r.errorf("chunk %d (%d bytes at %d, %d points) is not node %s (%d bytes at %d, %d points)", i, c.Size, c.Offset, c.Points, e.Key, e.Size, e.Offset, e.PointCount)
			}
		}
	}
	if !deep {
		return r, nil
	}
	const fields = las.XYZ | las.GPSTime
	min, max := las.Bounds{}, las.Bounds{}
	first := true
	gpsMin, gpsMax := 0.0, 0.0
	for _, e := range entries {
		p, err := f.ReadNode(ctx, e, fields)
		if err != nil {
			r.errorf("node %s: %v", e.Key, err)
			continue
		}
		cube := f.info.Cube(e.Key)
		outside, unordered := 0, 0
		for i := range p.Len() {
			x, y, z := p.RealX(i), p.RealY(i), p.RealZ(i)
			if !cube.Contains(x, y, z) {
				outside++
			}
			if i > 0 && p.GPSTime[i] < p.GPSTime[i-1] {
				unordered++
			}
			if first {
				min, max = las.Bounds{MinX: x, MinY: y, MinZ: z}, las.Bounds{MaxX: x, MaxY: y, MaxZ: z}
				gpsMin, gpsMax, first = p.GPSTime[i], p.GPSTime[i], false
			}
			min.MinX, min.MinY, min.MinZ = minF(min.MinX, x), minF(min.MinY, y), minF(min.MinZ, z)
			max.MaxX, max.MaxY, max.MaxZ = maxF(max.MaxX, x), maxF(max.MaxY, y), maxF(max.MaxZ, z)
			gpsMin, gpsMax = minF(gpsMin, p.GPSTime[i]), maxF(gpsMax, p.GPSTime[i])
		}
		if outside > 0 {
			r.errorf("node %s: %d of %d points outside its cube", e.Key, outside, p.Len())
		}
		if unordered > 0 {
			r.warnf("node %s: points not in order of GPS time", e.Key)
		}
	}
	if !first {
		b := h.Bounds()
		if min.MinX != b.MinX || min.MinY != b.MinY || min.MinZ != b.MinZ || max.MaxX != b.MaxX || max.MaxY != b.MaxY || max.MaxZ != b.MaxZ {
			r.warnf("the header's bounds %+v are not the points' (%v, %v, %v) to (%v, %v, %v)", b, min.MinX, min.MinY, min.MinZ, max.MaxX, max.MaxY, max.MaxZ)
		}
		if gpsMin != info.GPSTimeMin || gpsMax != info.GPSTimeMax {
			r.warnf("the info record's GPS times %v to %v are not the points' %v to %v", info.GPSTimeMin, info.GPSTimeMax, gpsMin, gpsMax)
		}
	}
	return r, nil
}

func minF(a, b float64) float64 {
	if b < a {
		return b
	}
	return a
}

func maxF(a, b float64) float64 {
	if b > a {
		return b
	}
	return a
}

func (k Key) String() string { return fmt.Sprintf("%d-%d-%d-%d", k.Level, k.X, k.Y, k.Z) }
