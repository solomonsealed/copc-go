package copc

import (
	"context"
	"fmt"
	"math"
	"slices"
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
// cube and are in order of GPS time: as many nodes at once as Options.Concurrency and
// MaxDecodedBytes allow. An error says the check itself could not go on. If ctx ends, that
// is its error, and there is no report. A store that fails to give the chunk table or a
// node counts as an error of the file.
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
	if err := ctx.Err(); err != nil {
		return nil, err // the file is not to blame
	}
	if !deep {
		return r, nil
	}
	// Each goroutine holds the points of a node. The limit on decoded memory has to hold
	// for all of them together, whichever nodes they have.
	var largest uint64
	for _, e := range entries {
		largest = max(largest, uint64(e.PointCount))
	}
	workers := uint64(max(min(f.opts.Concurrency, len(entries)), 1))
	for workers > 1 && f.reader.checkMemory(checkedFields, workers*largest, workers*largest, workers) != nil {
		workers--
	}
	// What the nodes show is put together in the order of the file, and a few at a time, as
	// there can be millions of them.
	var all extent
	first := true
	for nodes := range slices.Chunk(entries, int(64*workers)) {
		checks := make([]nodeCheck, len(nodes))
		err := parallel(ctx, len(nodes), int(workers), func() (struct{}, error) { return struct{}{}, nil }, func(ctx context.Context, _ struct{}, i int) error {
			checks[i] = f.checkNode(ctx, nodes[i])
			return ctx.Err() // a node's own error is for the report
		})
		if err != nil {
			return nil, err
		}
		for i, c := range checks {
			e := nodes[i]
			if c.err != nil {
				r.errorf("node %s: %v", e.Key, c.err)
				continue
			}
			if first {
				all.min, all.max, first = c.first, c.first, false
			}
			all.add(c.min, c.max)
			if c.outside > 0 {
				r.errorf("node %s: %d of %d points outside its cube", e.Key, c.outside, e.PointCount)
			}
			if c.unordered > 0 {
				r.warnf("node %s: points not in order of GPS time", e.Key)
			}
		}
	}
	if !first {
		b := h.Bounds()
		if all.min[0] != b.MinX || all.min[1] != b.MinY || all.min[2] != b.MinZ || all.max[0] != b.MaxX || all.max[1] != b.MaxY || all.max[2] != b.MaxZ {
			r.warnf("the header's bounds %+v are not the points' (%v, %v, %v) to (%v, %v, %v)", b, all.min[0], all.min[1], all.min[2], all.max[0], all.max[1], all.max[2])
		}
		if all.min[3] != info.GPSTimeMin || all.max[3] != info.GPSTimeMax {
			r.warnf("the info record's GPS times %v to %v are not the points' %v to %v", info.GPSTimeMin, info.GPSTimeMax, all.min[3], all.max[3])
		}
	}
	return r, nil
}

// checkedFields are the fields that Validate checks.
const checkedFields = las.XYZ | las.GPSTime

// extent is the range of some points' x, y, z and GPS time.
type extent struct {
	min, max [4]float64
}

// add grows the extent to hold a range. A NaN in it changes nothing.
func (e *extent) add(min, max [4]float64) {
	for i := range e.min {
		if min[i] < e.min[i] {
			e.min[i] = min[i]
		}
		if max[i] > e.max[i] {
			e.max[i] = max[i]
		}
	}
}

// nodeCheck is what the points of a node show.
type nodeCheck struct {
	extent
	// first is the first point's x, y, z and GPS time. The file's extent starts from its
	// first point, so a NaN there stays, and one anywhere else doesn't count.
	first              [4]float64
	outside, unordered int
	err                error
}

func (f *File) checkNode(ctx context.Context, e Entry) (c nodeCheck) {
	p, err := f.ReadNode(ctx, e, checkedFields)
	if err != nil {
		c.err = err
		return c
	}
	cube := f.info.Cube(e.Key)
	for i := range c.min {
		c.min[i], c.max[i] = math.Inf(1), math.Inf(-1)
	}
	for i := range p.Len() {
		v := [4]float64{p.RealX(i), p.RealY(i), p.RealZ(i), p.GPSTime[i]}
		if i == 0 {
			c.first = v
		} else if v[3] < p.GPSTime[i-1] {
			c.unordered++
		}
		if !cube.Contains(v[0], v[1], v[2]) {
			c.outside++
		}
		c.add(v, v)
	}
	return c
}

func (k Key) String() string { return fmt.Sprintf("%d-%d-%d-%d", k.Level, k.X, k.Y, k.Z) }
