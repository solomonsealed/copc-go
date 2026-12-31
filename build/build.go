// Package build writes COPC files from LAS and LAZ inputs larger than memory.
//
// Run reads the headers of its inputs and makes their bounding box cubic. It streams
// every point once into buckets of the octree at a level chosen for the memory it may
// use, in a temporary store, and builds each bucket's subtree in memory: a node keeps
// the first points it sees in each cell of a grid at its level's spacing, and hands
// the rest to its children. Nodes above the buckets are then filled from samples of
// their children, up to the root. Each node goes to the output as one LAZ chunk.
//
// Spacing and cells follow what PDAL's writers.copc shows on the same inputs, so that
// resolution queries behave much the same on both: a side of 147 cells, one point per
// cell in the root, and about two per cell below it. See DECISIONS.md, and
// consistency/README.md for how closely the levels agree. No code comes from untwine,
// which is GPL.
package build

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

const (
	// CellsPerAxis is the size of each node's grid: a level's spacing is its nodes'
	// side divided by this, as in the files PDAL 2.8 writes.
	CellsPerAxis = 147

	// DefaultMaxMemory is the memory a build plans to use unless told otherwise.
	DefaultMaxMemory = 2 << 30

	// DefaultLeafPoints is the most points a node with no children may hold.
	DefaultLeafPoints = 64 << 10

	// rootPerCell and nodePerCell are how many points a cell keeps: PDAL's roots hold
	// one per cell at their spacing, and its other nodes two on average.
	rootPerCell = 1
	nodePerCell = 2

	// maxLevel is as deep as the octree goes, whatever the points: identical
	// points can't be told apart by any level.
	maxLevel = 24

	// flushBytes is the size of the parts a bucket's buffer goes out in.
	flushBytes = 8 << 20

	// plannedBuckets is how many buckets the memory for building them is planned
	// for, whatever the number that run at once: the size of buckets decides which
	// points the upper levels keep, and a file must not depend on the machine.
	plannedBuckets = 8
)

// Options are what Run needs. Inputs is required.
type Options struct {
	// Inputs are the LAS and LAZ files to read. They must agree on their
	// coordinate reference system, on their extra bytes, and on their GPS times:
	// week time or adjusted standard time, as the first input with points and
	// times has them. Points of a format without GPS time get a time of 0, and
	// their inputs, like empty ones, have no say in which kind of time the output
	// holds. The minimum and maximum that the inputs record for an extra-byte
	// dimension may differ, and the output then records none.
	Inputs []copc.Input
	// Temp holds the buckets while the build runs: any writable store, on disk, in
	// memory or remote. A build that fits in memory does not touch it. It gets keys
	// under a prefix of "copc-build-" and a random name, so builds can share a store,
	// and deletes them at the end, also when the build fails or its context ends. By
	// default a memory store.
	Temp zarr.WritableStore
	// Format is the output's point format, 6, 7 or 8. By default it is the smallest
	// that holds the inputs' fields: 8 with near infrared, 7 with colour, else 6.
	// Wave packets are not kept: COPC's formats have none.
	Format uint8
	// Scale and Offset are the output's. By default the first input's: its points
	// keep their raw coordinates, and other inputs' points are rounded to these.
	Scale, Offset *[3]float64
	// WKT is the coordinate reference system, which COPC requires. By default the
	// first input's; an input with GeoTIFF keys only needs this set.
	WKT string
	// MaxMemory limits what the build plans to hold in memory, in bytes: half of it for
	// points on their way to buckets, and half for the buckets being built. It is a
	// plan, not a promise: garbage in Go's heap comes on top, so a program may want to
	// set debug.SetMemoryLimit too. More points than this at one spot, which the octree
	// can't tell apart, make the build fail. DefaultMaxMemory if 0. The file depends
	// on it: it sets the size of the buckets.
	MaxMemory int64
	// Concurrency is the most buckets built at once, as their sizes allow.
	// GOMAXPROCS if 0. The file does not depend on it.
	Concurrency int
	// LeafPoints is the most points a node without children may hold.
	// DefaultLeafPoints if 0.
	LeafPoints int
	// PageEntries is the largest hierarchy page; see copc.WriterOptions.
	PageEntries int
	// ScanBounds reads every point once to find the bounds, rather than trusting
	// the inputs' headers.
	ScanBounds bool
	// DropExtraBytes leaves out extra bytes, as inputs that disagree on them need.
	DropExtraBytes bool
	// ReadOptions are the limits to read inputs with. MaxPoints, by default, does not
	// apply: inputs are read a chunk at a time.
	ReadOptions *copc.Options
	// SystemID and Software go in the header. Software is "copc-go" by default.
	SystemID, Software string
	// CreationDay and CreationYear go in the header: a build reads no clock, so the
	// same inputs always give the same file.
	CreationDay, CreationYear uint16
	// Log, if not nil, hears about the build's progress.
	Log func(format string, args ...any)
}

// ErrOutsideBounds is returned for a point outside what the headers said. Set
// Options.ScanBounds for inputs whose headers can't be trusted.
var ErrOutsideBounds = errors.New("build: a point lies outside the inputs' bounds")

// ErrMixedGPSTime is returned for inputs whose GPS times are of different kinds,
// week time in one and adjusted standard time in another: one file can't say
// what both mean.
var ErrMixedGPSTime = errors.New("build: the inputs have GPS times of different kinds")

// input is one opened input.
type input struct {
	r    *copc.Reader
	h    *las.Header
	same bool // raw coordinates need no change
}

type builder struct {
	opts    Options
	inputs  []input
	format  uint8
	extra   int
	gpsStd  bool // the output's GPS times are adjusted standard time
	dims    []las.ExtraDim
	dropEB  bool
	size    int // record length
	scale   [3]float64
	offset  [3]float64
	total   uint64
	info    copc.Info
	lo      [3]float64 // the cube's lowest corner
	side    float64
	sides   [maxLevel + 1]float64 // of each level's nodes, as copc.Info.Cube computes them
	depth   int32                 // the level where cells can no longer tell raw coordinates apart
	limit   int64                 // the most bytes of records to hold for one bucket
	leaf    int
	workers chan *worker
	prefix  string          // of temporary keys
	keys    map[string]bool // temporary keys in use
	spilled bool            // whether there ever were any
	keysMu  sync.Mutex
}

// Run writes a COPC file to out from the options' inputs.
func Run(ctx context.Context, opts Options, out las.Output) (err error) {
	b := &builder{opts: opts, keys: map[string]bool{}}
	if b.opts.Temp == nil {
		b.opts.Temp = zarr.NewMemoryStore()
	}
	if b.opts.MaxMemory <= 0 {
		b.opts.MaxMemory = DefaultMaxMemory
	}
	if b.opts.Concurrency <= 0 {
		b.opts.Concurrency = runtime.GOMAXPROCS(0)
	}
	if b.opts.LeafPoints <= 0 {
		b.opts.LeafPoints = DefaultLeafPoints
	}
	b.leaf = b.opts.LeafPoints
	var name [8]byte
	if _, err := rand.Read(name[:]); err != nil {
		return err
	}
	b.prefix = fmt.Sprintf("copc-build-%x", name)
	defer func() {
		if cerr := b.cleanup(context.WithoutCancel(ctx)); cerr != nil && err == nil {
			err = cerr
		}
	}()
	if err := b.scan(ctx); err != nil {
		return err
	}
	w, err := b.newWriter(out)
	if err != nil {
		return err
	}
	b.workers = make(chan *worker, b.opts.Concurrency)
	for range b.opts.Concurrency {
		enc, err := copc.NewChunkEncoder(b.format, b.extra)
		if err != nil {
			return err
		}
		b.workers <- &worker{enc: enc, cells: make([]uint64, (2*CellsPerAxis*CellsPerAxis*CellsPerAxis+63)/64)}
	}
	buckets, err := b.bucket(ctx)
	if err != nil {
		return err
	}
	pending, err := b.buildBuckets(ctx, buckets, w)
	if err != nil {
		return err
	}
	if err := b.buildUpper(ctx, pending, w); err != nil {
		return err
	}
	return w.Close()
}

func (b *builder) log(format string, args ...any) {
	if b.opts.Log != nil {
		b.opts.Log(format, args...)
	}
}

// scan opens the inputs and decides everything about the output's points.
func (b *builder) scan(ctx context.Context) error {
	if len(b.opts.Inputs) == 0 {
		return errors.New("build: no inputs")
	}
	wantRGB, wantNIR := false, false
	var bounds las.Bounds
	var pad [3]float64 // how far the bounds grow, in each axis: see cubeOf
	wkt := b.opts.WKT
	first := true
	timesFrom := "" // the first input with points and GPS times
	for i, in := range b.opts.Inputs {
		r, err := copc.OpenLAZ(ctx, in.Store, in.Key, b.opts.ReadOptions)
		if err != nil {
			return err
		}
		h := r.Header()
		if i == 0 {
			b.scale, b.offset = h.Scale, h.Offset
			if b.opts.Scale != nil {
				b.scale = *b.opts.Scale
			}
			if b.opts.Offset != nil {
				b.offset = *b.opts.Offset
			}
			b.extra = h.ExtraBytes()
			// Kept when no input has times: the output's are all 0 then.
			b.gpsStd = h.GlobalEncoding&las.EncodingGPSStandard != 0
			b.dims = slices.Clone(r.ExtraDims())
		}
		if !b.opts.DropExtraBytes && (h.ExtraBytes() != b.extra || !mergeDims(b.dims, r.ExtraDims())) {
			return fmt.Errorf("build: %s has other extra bytes than %s: set DropExtraBytes to leave them out", in.Key, b.opts.Inputs[0].Key)
		}
		if b.opts.WKT == "" {
			own, err := wktOf(ctx, r)
			if err != nil {
				return err
			}
			if i == 0 {
				wkt = own
			}
			if own != wkt {
				return fmt.Errorf("build: %s and %s have different coordinate reference systems: set WKT if they are the same", in.Key, b.opts.Inputs[0].Key)
			}
		}
		if h.PointCount > 0 && las.HasGPSTime(h.Format) {
			std := h.GlobalEncoding&las.EncodingGPSStandard != 0
			switch {
			case timesFrom == "":
				timesFrom, b.gpsStd = in.Key, std
			case std != b.gpsStd:
				return fmt.Errorf("%w: %s has %s, %s has %s", ErrMixedGPSTime, timesFrom, gpsKind(b.gpsStd), in.Key, gpsKind(std))
			}
		}
		wantRGB = wantRGB || las.HasRGB(h.Format)
		wantNIR = wantNIR || las.HasNIR(h.Format)
		b.inputs = append(b.inputs, input{r: r, h: h, same: h.Scale == b.scale && h.Offset == b.offset})
		b.total += h.PointCount
		if h.PointCount == 0 {
			continue
		}
		box := h.Bounds()
		if b.opts.ScanBounds {
			if box, err = scanBounds(ctx, r); err != nil {
				return err
			}
		} else {
			// Where a scale is negative, LASzip and laspy put the raw minimum's
			// coordinate in the header's maximum: order each axis.
			box.MinX, box.MaxX = min(box.MinX, box.MaxX), max(box.MinX, box.MaxX)
			box.MinY, box.MaxY = min(box.MinY, box.MaxY), max(box.MinY, box.MaxY)
			box.MinZ, box.MaxZ = min(box.MinZ, box.MaxZ), max(box.MinZ, box.MaxZ)
			// A header's bounds may be off by a raw unit of its own scale.
			for axis := range 3 {
				pad[axis] = max(pad[axis], math.Abs(h.Scale[axis]))
			}
		}
		if first {
			bounds, first = box, false
			continue
		}
		bounds.MinX, bounds.MaxX = min(bounds.MinX, box.MinX), max(bounds.MaxX, box.MaxX)
		bounds.MinY, bounds.MaxY = min(bounds.MinY, box.MinY), max(bounds.MaxY, box.MaxY)
		bounds.MinZ, bounds.MaxZ = min(bounds.MinZ, box.MinZ), max(bounds.MaxZ, box.MaxZ)
	}
	if b.total == 0 {
		return errors.New("build: the inputs have no points")
	}
	if wkt == "" {
		return errors.New("build: the first input has no WKT record, and COPC requires one: set WKT")
	}
	b.opts.WKT = wkt
	if b.opts.DropExtraBytes {
		b.dropEB, b.extra, b.dims = true, 0, nil
	}
	switch {
	case b.opts.Format == 0 && wantNIR:
		b.format = 8
	case b.opts.Format == 0 && wantRGB:
		b.format = 7
	case b.opts.Format == 0:
		b.format = 6
	case b.opts.Format >= 6 && b.opts.Format <= 8:
		b.format = b.opts.Format
	default:
		return fmt.Errorf("build: point format %d: COPC has 6, 7 and 8", b.opts.Format)
	}
	b.size = las.MinRecordLength(b.format) + b.extra

	// Negative scales reverse an axis, but the size of a raw unit stays positive.
	unit := [3]float64{math.Abs(b.scale[0]), math.Abs(b.scale[1]), math.Abs(b.scale[2])}
	for axis := range 3 {
		pad[axis] = max(pad[axis], unit[axis])
	}
	center, half := cubeOf(bounds, pad)
	b.side = 2 * half
	b.lo = [3]float64{center[0] - half, center[1] - half, center[2] - half}
	b.info = copc.Info{
		CenterX: center[0], CenterY: center[1], CenterZ: center[2],
		HalfSize: half, Spacing: b.side / CellsPerAxis,
	}
	for level := range b.sides {
		b.sides[level] = 2 * half / math.Pow(2, float64(level))
	}
	finest := min(unit[0], unit[1], unit[2])
	// Past the level whose cells are smaller than a raw unit, points that share a cell
	// share coordinates, and no deeper level can tell them apart.
	b.depth = 0
	for b.depth < maxLevel && b.info.Spacing/math.Pow(2, float64(b.depth)) > finest {
		b.depth++
	}
	b.limit = min(b.opts.MaxMemory/(2*plannedBuckets), math.MaxUint32*int64(b.size))
	b.log("%d inputs, %d points, format %d; cube of side %.3f, spacing %.3f, at most %d MB a bucket", len(b.inputs), b.total, b.format, b.side, b.info.Spacing, b.limit>>20)
	return nil
}

// mergeDims reports whether two inputs describe the same extra bytes. The minimum and the
// maximum of a dimension describe one input's points and not what the bytes mean, so tiles
// rarely share them. Where they differ, dims loses them: neither input's hold for both.
func mergeDims(dims, others []las.ExtraDim) bool {
	same := func(a, b las.ExtraDim) bool {
		return slices.Equal(las.MarshalExtraBytes([]las.ExtraDim{a}), las.MarshalExtraBytes([]las.ExtraDim{b}))
	}
	if len(dims) != len(others) {
		return false
	}
	for i, d := range dims {
		if same(d, others[i]) {
			continue
		}
		dims[i] = withoutLimits(d)
		if !same(dims[i], withoutLimits(others[i])) {
			return false
		}
	}
	return true
}

// withoutLimits returns a dimension without its minimum and maximum. LAS 1.4 wants zeros
// in place of what a record doesn't say.
func withoutLimits(d las.ExtraDim) las.ExtraDim {
	if d.Type != las.ExtraUndocumented { // whose Options is a size
		d.Options &^= las.ExtraOptionMin | las.ExtraOptionMax
	}
	d.Min, d.Max = [8]byte{}, [8]byte{}
	for k := range d.Rest {
		d.Rest[k].Min, d.Rest[k].Max = [8]byte{}, [8]byte{}
	}
	return d
}

func gpsKind(std bool) string {
	if std {
		return "adjusted standard GPS time"
	}
	return "GPS week time"
}

// cubeOf returns the cube for some bounds: anchored at their lowest corner, as in PDAL's
// files, with half the largest extent. Headers round their bounds differently from
// points, by up to a raw unit in files from the reference tools, so the bounds grow by
// pad: a raw unit of the output, or of an input whose header gave its bounds if that is
// larger. Readers compute a cube's corners as the centre plus or minus the half-size,
// and that rounds: this nudges them until the corners hold the bounds, so that a point
// on the edge isn't outside by the last bit.
func cubeOf(b las.Bounds, pad [3]float64) (center [3]float64, half float64) {
	lo := [3]float64{b.MinX - pad[0], b.MinY - pad[1], b.MinZ - pad[2]}
	hi := [3]float64{b.MaxX + pad[0], b.MaxY + pad[1], b.MaxZ + pad[2]}
	side := max(hi[0]-lo[0], hi[1]-lo[1], hi[2]-lo[2])
	half = side / 2
	for {
		holds := true
		for axis := range 3 {
			c := lo[axis] + half
			for c-half > lo[axis] {
				c = math.Nextafter(c, math.Inf(-1))
			}
			center[axis] = c
			if (c-half)+2*half < hi[axis] {
				holds = false
			}
		}
		if holds {
			return center, half
		}
		half = math.Nextafter(half, math.Inf(1))
	}
}

// wktOf returns an input's WKT, under the usual user ID or the one liblas wrote, from its
// VLRs or else its EVLRs.
func wktOf(ctx context.Context, r *copc.Reader) (string, error) {
	if w := r.CRS(); w != "" {
		return w, nil
	}
	for _, v := range r.VLRs() {
		if v.RecordID == las.WKTRecordID {
			copyOf := v
			copyOf.UserID = las.ProjectionUserID
			return las.WKT([]las.VLR{copyOf}), nil
		}
	}
	w, err := r.WKT(ctx)
	if err != nil {
		return "", fmt.Errorf("build: can't look for a WKT record: %w: set WKT", err)
	}
	return w, nil
}

// scanBounds reads all of an input's coordinates for its real bounds.
func scanBounds(ctx context.Context, r *copc.Reader) (las.Bounds, error) {
	b := las.Bounds{MinX: math.Inf(1), MinY: math.Inf(1), MinZ: math.Inf(1), MaxX: math.Inf(-1), MaxY: math.Inf(-1), MaxZ: math.Inf(-1)}
	for p, err := range r.Chunks(ctx, las.XYZ) {
		if err = cmp.Or(err, ctx.Err()); err != nil {
			return b, err
		}
		for i := range p.Len() {
			x, y, z := p.RealX(i), p.RealY(i), p.RealZ(i)
			b.MinX, b.MaxX = min(b.MinX, x), max(b.MaxX, x)
			b.MinY, b.MaxY = min(b.MinY, y), max(b.MaxY, y)
			b.MinZ, b.MaxZ = min(b.MinZ, z), max(b.MaxZ, z)
		}
	}
	return b, nil
}

func (b *builder) newWriter(out las.Output) (*copc.Writer, error) {
	encoding := las.EncodingWKT
	if b.gpsStd {
		encoding |= las.EncodingGPSStandard
	}
	h := &las.Header{
		VersionMajor: 1, VersionMinor: 4,
		FileSourceID:   b.inputs[0].h.FileSourceID,
		GlobalEncoding: encoding,
		SystemID:       b.opts.SystemID,
		Software:       cmp.Or(b.opts.Software, "copc-go"),
		CreationDay:    b.opts.CreationDay,
		CreationYear:   b.opts.CreationYear,
		Format:         b.format,
		RecordLength:   uint16(b.size),
		Scale:          b.scale,
		Offset:         b.offset,
	}
	vlrs := []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Description: "OGC WKT", Data: append([]byte(b.opts.WKT), 0)}}
	if len(b.dims) > 0 {
		vlrs = append(vlrs, las.VLR{UserID: las.SpecUserID, RecordID: las.ExtraBytesRecordID, Description: "Extra Bytes", Data: las.MarshalExtraBytes(b.dims)})
	}
	return copc.NewWriter(out, h, b.info, &copc.WriterOptions{VLRs: vlrs, PageEntries: b.opts.PageEntries})
}

// indexOf returns which of a level's 2^level nodes along an axis holds a coordinate: a
// point on the edge between two belongs to the upper one. It agrees with
// copc.Info.Cube's ends, whatever rounding the division does.
func (b *builder) indexOf(v float64, axis int, level int32) int32 {
	lo := b.lo[axis]
	side := b.sides[level]
	limit := int32(1) << level
	i := int32(math.Floor((v - lo) / side))
	i = max(min(i, limit-1), 0)
	for i > 0 && v < lo+float64(i)*side {
		i--
	}
	for i < limit-1 && v >= lo+float64(i+1)*side {
		i++
	}
	return i
}

// keyOf returns the node of a level that holds a point.
func (b *builder) keyOf(x, y, z float64, level int32) copc.Key {
	return copc.Key{Level: level, X: b.indexOf(x, 0, level), Y: b.indexOf(y, 1, level), Z: b.indexOf(z, 2, level)}
}

// inside reports whether a point is in the cube.
func (b *builder) inside(x, y, z float64) bool {
	return x >= b.lo[0] && x <= b.lo[0]+b.side && y >= b.lo[1] && y <= b.lo[1]+b.side && z >= b.lo[2] && z <= b.lo[2]+b.side
}

// convert turns an input's points into the output's format and coordinates, in place.
func (b *builder) convert(p *las.Points, in *input) error {
	if !las.IsExtended(p.Format) && p.ScanAngle != nil {
		// Whole degrees become units of 0.006 degrees.
		for i, v := range p.ScanAngle {
			p.ScanAngle[i] = int16(math.Round(float64(v) / 0.006))
		}
	}
	if !in.same {
		for axis, col := range [][]int32{p.X, p.Y, p.Z} {
			for i, raw := range col {
				real := las.Real(raw, p.Scale[axis], p.Offset[axis])
				v := math.Round((real - b.offset[axis]) / b.scale[axis])
				if v < math.MinInt32 || v > math.MaxInt32 {
					return fmt.Errorf("build: coordinate %v does not fit a scale of %v and an offset of %v", real, b.scale[axis], b.offset[axis])
				}
				col[i] = int32(v)
			}
		}
	}
	p.Format = b.format
	p.Scale, p.Offset = b.scale, b.offset
	p.Fields &= las.Available(b.format, b.extra)
	if b.dropEB {
		p.ExtraSize, p.Extra = 0, nil
	}
	return nil
}

// bucketSet holds the buckets of the first pass.
type bucketSet struct {
	b     *builder
	level int32
	bufs  map[copc.Key][]byte
	parts map[copc.Key]int
	sizes map[copc.Key]int64
	used  int64
}

func (b *builder) partKey(k copc.Key, part int) string {
	return fmt.Sprintf("%s/bucket/%d-%d-%d-%d/%d", b.prefix, k.Level, k.X, k.Y, k.Z, part)
}

func (b *builder) setTemp(ctx context.Context, key string, data []byte) error {
	b.keysMu.Lock()
	b.keys[key], b.spilled = true, true
	b.keysMu.Unlock()
	return b.opts.Temp.Set(ctx, key, data)
}

func (b *builder) deleteTemp(ctx context.Context, key string) error {
	if err := b.opts.Temp.Delete(ctx, key); err != nil {
		return fmt.Errorf("build: temporary store: %w", err)
	}
	b.keysMu.Lock()
	delete(b.keys, key)
	b.keysMu.Unlock()
	return nil
}

func (b *builder) getTemp(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, ok, err := b.opts.Temp.Get(ctx, key, zarr.ByteRange{})
	if err != nil {
		return nil, fmt.Errorf("build: temporary store: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("build: temporary store lost %s", key)
	}
	return data, nil
}

// cleanup deletes the temporary keys left, after a failure as well.
func (b *builder) cleanup(ctx context.Context) error {
	b.keysMu.Lock()
	defer b.keysMu.Unlock()
	var first error
	for key := range b.keys {
		if err := b.opts.Temp.Delete(ctx, key); err != nil && first == nil {
			first = err
		}
	}
	if b.spilled {
		// A LocalStore kept the keys in directories, and removes those with this. Other
		// stores have no such key. If it fails, only empty directories stay.
		b.opts.Temp.Delete(ctx, b.prefix)
	}
	return first
}

// add appends a record to a bucket's buffer, flushing when memory runs short.
func (s *bucketSet) add(ctx context.Context, k copc.Key, record []byte) error {
	s.bufs[k] = append(s.bufs[k], record...)
	s.sizes[k] += int64(len(record))
	s.used += int64(len(record))
	if s.used > s.b.opts.MaxMemory/2 {
		return s.flush(ctx)
	}
	return nil
}

// flush writes out the largest buffers, until half the memory they hold is free.
func (s *bucketSet) flush(ctx context.Context) error {
	keys := make([]copc.Key, 0, len(s.bufs))
	for k, buf := range s.bufs {
		if len(buf) > 0 {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, c copc.Key) int {
		if d := len(s.bufs[c]) - len(s.bufs[a]); d != 0 {
			return d
		}
		return compareKeys(a, c)
	})
	goal := s.used / 2
	for _, k := range keys {
		if s.used <= goal {
			break
		}
		if err := s.flushBucket(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

func (s *bucketSet) flushBucket(ctx context.Context, k copc.Key) error {
	buf := s.bufs[k]
	for start := 0; start < len(buf); {
		end := min(start+flushBytes/s.b.size*s.b.size, len(buf))
		if err := s.b.setTemp(ctx, s.b.partKey(k, s.parts[k]), buf[start:end]); err != nil {
			return fmt.Errorf("build: temporary store: %w", err)
		}
		s.parts[k]++
		start = end
	}
	s.used -= int64(len(buf))
	delete(s.bufs, k) // its capacity would still be memory in use
	return nil
}

// refs returns the buckets, with what is still in memory. With flush set they go to the
// temporary store first: the buckets of a larger build may wait a long time for their
// turn, and memory is for those being built.
func (s *bucketSet) refs(ctx context.Context, flush bool) ([]*bucketRef, error) {
	var out []*bucketRef
	for k, size := range s.sizes {
		if flush {
			if err := s.flushBucket(ctx, k); err != nil {
				return nil, err
			}
		}
		out = append(out, &bucketRef{key: k, mem: s.bufs[k], parts: s.parts[k], size: size})
	}
	sortBuckets(out)
	return out, nil
}

// bucketRef is a bucket: part of it in memory, the rest in the temporary store.
type bucketRef struct {
	key   copc.Key
	mem   []byte
	parts int
	size  int64
}

// startLevel returns the bucket level for the inputs' bytes. Points mostly lie on
// surfaces, so a level has about 4^level occupied nodes, not 8^level.
func (b *builder) startLevel() int32 {
	bytes := float64(b.total) * float64(b.size)
	if bytes <= float64(b.limit) {
		return 0
	}
	level := int32(0)
	for level < b.depth && bytes/math.Pow(4, float64(level)) > float64(b.limit)/2 {
		level++
	}
	return level
}

// bucket streams every point once into buckets.
func (b *builder) bucket(ctx context.Context) ([]*bucketRef, error) {
	s := &bucketSet{b: b, level: b.startLevel(), bufs: map[copc.Key][]byte{}, parts: map[copc.Key]int{}, sizes: map[copc.Key]int64{}}
	b.log("buckets at level %d", s.level)
	var records []byte
	var seen uint64
	for i := range b.inputs {
		in := &b.inputs[i]
		for p, err := range in.r.Chunks(ctx, las.All) {
			if err = cmp.Or(err, ctx.Err()); err != nil { // a LocalStore doesn't look at ctx
				return nil, err
			}
			if err := b.convert(p, in); err != nil {
				return nil, err
			}
			if records, err = p.Pack(records[:0], 0, p.Len()); err != nil {
				return nil, err
			}
			for j := range p.Len() {
				x, y, z := p.RealX(j), p.RealY(j), p.RealZ(j)
				if !b.inside(x, y, z) {
					return nil, fmt.Errorf("%w: (%v, %v, %v) in %s", ErrOutsideBounds, x, y, z, b.opts.Inputs[i].Key)
				}
				k := b.keyOf(x, y, z, s.level)
				if err := s.add(ctx, k, records[j*b.size:(j+1)*b.size]); err != nil {
					return nil, err
				}
			}
			seen += uint64(p.Len())
		}
	}
	if seen != b.total {
		return nil, fmt.Errorf("build: read %d points of the %d the headers promised", seen, b.total)
	}
	// One bucket that fits in memory is a build that needs no temporary store.
	return s.refs(ctx, s.level > 0)
}

func sortBuckets(b []*bucketRef) {
	slices.SortFunc(b, func(a, c *bucketRef) int { return compareKeys(a.key, c.key) })
}

func compareKeys(a, b copc.Key) int {
	return cmp.Or(cmp.Compare(a.Level, b.Level), cmp.Compare(a.X, b.X), cmp.Compare(a.Y, b.Y), cmp.Compare(a.Z, b.Z))
}

// load returns all of a bucket's records, and frees what it held.
func (b *builder) load(ctx context.Context, r *bucketRef) ([]byte, error) {
	data := make([]byte, 0, r.size)
	for part := range r.parts {
		key := b.partKey(r.key, part)
		chunk, err := b.getTemp(ctx, key)
		if err != nil {
			return nil, err
		}
		data = append(data, chunk...)
		if err := b.deleteTemp(ctx, key); err != nil {
			return nil, err
		}
	}
	data = append(data, r.mem...)
	r.mem = nil
	return data, nil
}

// split divides a bucket too large for memory among its children, a part at a time.
func (b *builder) split(ctx context.Context, r *bucketRef) ([]*bucketRef, error) {
	s := &bucketSet{b: b, level: r.key.Level + 1, bufs: map[copc.Key][]byte{}, parts: map[copc.Key]int{}, sizes: map[copc.Key]int64{}}
	addAll := func(data []byte) error {
		for i := 0; i+b.size <= len(data); i += b.size {
			x, y, z := b.realOf(data[i:])
			if err := s.add(ctx, b.keyOf(x, y, z, s.level), data[i:i+b.size]); err != nil {
				return err
			}
		}
		return nil
	}
	for part := range r.parts {
		key := b.partKey(r.key, part)
		data, err := b.getTemp(ctx, key)
		if err != nil {
			return nil, err
		}
		if err := addAll(data); err != nil {
			return nil, err
		}
		if err := b.deleteTemp(ctx, key); err != nil {
			return nil, err
		}
	}
	if err := addAll(r.mem); err != nil {
		return nil, err
	}
	r.mem = nil
	return s.refs(ctx, true)
}

// realOf returns the real coordinates of a record.
func (b *builder) realOf(r []byte) (x, y, z float64) {
	return las.Real(recordInt32(r), b.scale[0], b.offset[0]),
		las.Real(recordInt32(r[4:]), b.scale[1], b.offset[1]),
		las.Real(recordInt32(r[8:]), b.scale[2], b.offset[2])
}

func recordInt32(r []byte) int32 {
	return int32(uint32(r[0]) | uint32(r[1])<<8 | uint32(r[2])<<16 | uint32(r[3])<<24)
}

// worker is the state of one goroutine of a build.
type worker struct {
	enc   *laz.Encoder
	cells []uint64 // two bits per cell of a node's grid: how many points it has
	buf   []byte
	times []timed
}

// timed is a point to sort by its GPS time.
type timed struct {
	gps float64
	at  uint32 // the point's place among those to sort, which ties keep
	i   uint32 // its record
}

// nodeOut is an encoded node, waiting for its turn to go out.
type nodeOut struct {
	key   copc.Key
	chunk []byte
	inv   las.Inventory
}

// inParallel runs fn(i) for i in [0, n), with a worker each, on at most Concurrency
// goroutines at once, and returns the first error.
func (b *builder) inParallel(ctx context.Context, n int, fn func(ctx context.Context, w *worker, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg   sync.WaitGroup
		once sync.Once
		ferr error
	)
	for i := range n {
		var w *worker
		select {
		case w = <-b.workers:
		case <-ctx.Done():
			wg.Wait()
			if ferr != nil {
				return ferr
			}
			return ctx.Err()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { b.workers <- w }()
			if ctx.Err() != nil {
				return
			}
			if err := fn(ctx, w, i); err != nil {
				once.Do(func() {
					ferr = err
					cancel()
				})
			}
		}()
	}
	wg.Wait()
	if ferr != nil {
		return ferr
	}
	return ctx.Err()
}

// pendingNode is the kept points of a node that will give some to its parent.
type pendingNode struct {
	key  copc.Key
	mem  []byte
	temp string
	size int64
}

func (b *builder) putPending(ctx context.Context, k copc.Key, records []byte) (*pendingNode, error) {
	p := &pendingNode{key: k, size: int64(len(records))}
	if k.Level == 0 {
		p.mem = records
		return p, nil
	}
	p.temp = fmt.Sprintf("%s/pending/%d-%d-%d-%d", b.prefix, k.Level, k.X, k.Y, k.Z)
	if err := b.setTemp(ctx, p.temp, records); err != nil {
		return nil, fmt.Errorf("build: temporary store: %w", err)
	}
	return p, nil
}

func (b *builder) getPending(ctx context.Context, p *pendingNode) ([]byte, error) {
	if p.temp == "" {
		return p.mem, nil
	}
	data, err := b.getTemp(ctx, p.temp)
	if err != nil {
		return nil, err
	}
	return data, b.deleteTemp(ctx, p.temp)
}

// batchOf returns how many of n items to work on at once: as many as there are workers,
// while the bytes they will load fit half of the memory, and always one.
func (b *builder) batchOf(n int, size func(i int) int64) int {
	var total int64
	for i := range min(n, b.opts.Concurrency) {
		total += size(i)
		if i > 0 && total > b.opts.MaxMemory/2 {
			return i
		}
	}
	return min(n, b.opts.Concurrency)
}

// buildBuckets builds the subtree of each bucket, in batches: a batch runs in parallel
// and its nodes go out in order, so the file does not depend on who finished first.
func (b *builder) buildBuckets(ctx context.Context, buckets []*bucketRef, w *copc.Writer) ([]*pendingNode, error) {
	var pending []*pendingNode
	queue := buckets
	for len(queue) > 0 {
		// Whatever is too large for memory is split first, one after another, as each
		// split needs its share of memory.
		var ready, next []*bucketRef
		for _, r := range queue {
			if r.size > b.limit && r.key.Level < b.depth {
				children, err := b.split(ctx, r)
				if err != nil {
					return nil, err
				}
				next = append(next, children...)
				continue
			}
			if r.size > b.opts.MaxMemory || r.size/int64(b.size) > math.MaxUint32 {
				return nil, fmt.Errorf("build: %d bytes of points in node %v, too close together for the octree to divide, and more than MaxMemory", r.size, r.key)
			}
			ready = append(ready, r)
		}
		sortBuckets(ready)
		for len(ready) > 0 {
			n := b.batchOf(len(ready), func(i int) int64 { return ready[i].size })
			batch := ready[:n]
			ready = ready[n:]
			outs := make([][]nodeOut, n)
			pend := make([]*pendingNode, n)
			err := b.inParallel(ctx, n, func(ctx context.Context, wk *worker, i int) error {
				var err error
				outs[i], pend[i], err = b.buildBucket(ctx, wk, batch[i])
				return err
			})
			if err != nil {
				return nil, err
			}
			for i := range batch {
				for _, o := range outs[i] {
					if err := w.WriteChunk(o.key, o.chunk, &o.inv); err != nil {
						return nil, err
					}
				}
				pending = append(pending, pend[i])
			}
		}
		sortBuckets(next)
		queue = next
	}
	return pending, nil
}

// buildBucket builds a bucket's subtree. Nodes below the bucket are encoded; the
// bucket's own node may yet give points to its parent, so it stays as records.
func (b *builder) buildBucket(ctx context.Context, wk *worker, r *bucketRef) ([]nodeOut, *pendingNode, error) {
	data, err := b.load(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	n := len(data) / b.size
	idx := make([]uint32, n)
	for i := range idx {
		idx[i] = uint32(i)
	}
	var outs []nodeOut
	kept, err := b.subtree(ctx, wk, data, r.key, idx, &outs)
	if err != nil {
		return nil, nil, err
	}
	records := make([]byte, 0, len(kept)*b.size)
	for _, i := range kept {
		records = append(records, data[int(i)*b.size:(int(i)+1)*b.size]...)
	}
	p, err := b.putPending(ctx, r.key, records)
	return outs, p, err
}

// subtree fills a node from the points in idx and sends the rest down, encoding the
// nodes below; it returns the points the node keeps.
func (b *builder) subtree(ctx context.Context, wk *worker, data []byte, k copc.Key, idx []uint32, outs *[]nodeOut) ([]uint32, error) {
	// The root always samples, even if a leaf could hold all the points: its density
	// is what a coarse query gets.
	if (len(idx) <= b.leaf && k.Level > 0) || k.Level >= b.depth {
		return idx, nil
	}
	kept, rest := b.sample(wk, data, k, idx)
	var children [8][]uint32
	for _, i := range rest {
		x, y, z := b.realOf(data[int(i)*b.size:])
		c := b.childOf(k, x, y, z)
		children[c] = append(children[c], i)
	}
	for c, list := range children {
		if len(list) == 0 {
			continue
		}
		child := k.Child(c)
		childKept, err := b.subtree(ctx, wk, data, child, list, outs)
		if err != nil {
			return nil, err
		}
		o, err := b.encode(ctx, wk, data, child, childKept)
		if err != nil {
			return nil, err
		}
		*outs = append(*outs, o)
	}
	return kept, nil
}

// childOf returns which child of a node holds a point.
func (b *builder) childOf(k copc.Key, x, y, z float64) int {
	c := b.keyOf(x, y, z, k.Level+1)
	return int(c.X-2*k.X) | int(c.Y-2*k.Y)<<1 | int(c.Z-2*k.Z)<<2
}

// stride returns a step through n items that visits them all in a scattered order,
// so that a cell's point is not always the first flight line's.
func stride(n int) int {
	if n < 3 {
		return 1
	}
	s := max(int(float64(n)*0.618033988749895), 1)
	for gcd(s, n) != 1 {
		s++
	}
	return s
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// sample keeps a node's share of points in each cell of its grid, and returns the
// others too.
func (b *builder) sample(wk *worker, data []byte, k copc.Key, idx []uint32) (kept, rest []uint32) {
	clear(wk.cells)
	side := b.sides[k.Level]
	cell := side / CellsPerAxis
	lo := [3]float64{b.lo[0] + float64(k.X)*side, b.lo[1] + float64(k.Y)*side, b.lo[2] + float64(k.Z)*side}
	share := uint64(nodePerCell)
	if k.Level == 0 {
		share = rootPerCell
	}
	step := stride(len(idx))
	kept = make([]uint32, 0, min(len(idx), 1<<16))
	rest = make([]uint32, 0, len(idx))
	at := 0
	for range idx {
		i := idx[at]
		at += step
		if at >= len(idx) {
			at %= len(idx)
		}
		x, y, z := b.realOf(data[int(i)*b.size:])
		cx := min(max(int((x-lo[0])/cell), 0), CellsPerAxis-1)
		cy := min(max(int((y-lo[1])/cell), 0), CellsPerAxis-1)
		cz := min(max(int((z-lo[2])/cell), 0), CellsPerAxis-1)
		c := 2 * ((cz*CellsPerAxis+cy)*CellsPerAxis + cx)
		word, shift := c>>6, uint(c&63)
		if have := wk.cells[word] >> shift & 3; have < share {
			wk.cells[word] += 1 << shift
			kept = append(kept, i)
		} else {
			rest = append(rest, i)
		}
	}
	return kept, rest
}

// encode makes a node's chunk: its points in order of GPS time, which copc-validator
// wants, and ties in the order they arrived. A bucket's nodes can take many seconds
// together, so it asks ctx first.
func (b *builder) encode(ctx context.Context, wk *worker, data []byte, k copc.Key, idx []uint32) (nodeOut, error) {
	if err := ctx.Err(); err != nil {
		return nodeOut{}, err
	}
	// The records lie scattered over data. Reading their times first, and once, makes the
	// sort several times faster than looking them up for each comparison.
	wk.times = wk.times[:0]
	for at, i := range idx {
		wk.times = append(wk.times, timed{gpsOf(data[int(i)*b.size:]), uint32(at), i})
	}
	slices.SortFunc(wk.times, func(p, q timed) int {
		return cmp.Or(cmp.Compare(p.gps, q.gps), cmp.Compare(p.at, q.at))
	})
	wk.buf = wk.buf[:0]
	for _, p := range wk.times {
		wk.buf = append(wk.buf, data[int(p.i)*b.size:(int(p.i)+1)*b.size]...)
	}
	chunk, err := wk.enc.EncodeRecords(nil, wk.buf, len(idx))
	if err != nil {
		return nodeOut{}, err
	}
	o := nodeOut{key: k, chunk: chunk, inv: las.Inventory{Format: b.format}}
	o.inv.AddRecords(wk.buf, len(idx), b.size)
	return o, nil
}

// gpsOf returns the GPS time of a record of format 6 to 8.
func gpsOf(r []byte) float64 {
	var v uint64
	for i := range 8 {
		v |= uint64(r[22+i]) << (8 * i)
	}
	return math.Float64frombits(v)
}

// buildUpper fills the nodes above the buckets from samples of their children, level
// by level up to the root. A child that gave up its samples is finished.
func (b *builder) buildUpper(ctx context.Context, pending []*pendingNode, w *copc.Writer) error {
	byLevel := map[int32][]*pendingNode{}
	top := int32(0)
	for _, p := range pending {
		byLevel[p.key.Level] = append(byLevel[p.key.Level], p)
		top = max(top, p.key.Level)
	}
	for level := top; level > 0; level-- {
		parents := map[copc.Key][]*pendingNode{}
		for _, p := range byLevel[level] {
			parents[p.key.Parent()] = append(parents[p.key.Parent()], p)
		}
		keys := make([]copc.Key, 0, len(parents))
		for k := range parents {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, compareKeys)
		for len(keys) > 0 {
			n := b.batchOf(len(keys), func(i int) int64 {
				var total int64
				for _, c := range parents[keys[i]] {
					total += c.size
				}
				return total
			})
			batch := keys[:n]
			keys = keys[n:]
			outs := make([][]nodeOut, n)
			made := make([]*pendingNode, n)
			err := b.inParallel(ctx, n, func(ctx context.Context, wk *worker, i int) error {
				var err error
				outs[i], made[i], err = b.sampleParent(ctx, wk, batch[i], parents[batch[i]])
				return err
			})
			if err != nil {
				return err
			}
			for i := range batch {
				for _, o := range outs[i] {
					if err := w.WriteChunk(o.key, o.chunk, &o.inv); err != nil {
						return err
					}
				}
				byLevel[level-1] = append(byLevel[level-1], made[i])
			}
		}
		delete(byLevel, level)
	}
	// What remains is the root: a build with one bucket has only this.
	for _, p := range byLevel[0] {
		data, err := b.getPending(ctx, p)
		if err != nil {
			return err
		}
		wk := <-b.workers
		idx := make([]uint32, len(data)/b.size)
		for i := range idx {
			idx[i] = uint32(i)
		}
		o, err := b.encode(ctx, wk, data, copc.RootKey, idx)
		b.workers <- wk
		if err != nil {
			return err
		}
		if err := w.WriteChunk(o.key, o.chunk, &o.inv); err != nil {
			return err
		}
	}
	return nil
}

// sampleParent makes a node from samples of its children's points. The children are
// finished by this, and come back encoded.
func (b *builder) sampleParent(ctx context.Context, wk *worker, k copc.Key, children []*pendingNode) ([]nodeOut, *pendingNode, error) {
	slices.SortFunc(children, func(a, c *pendingNode) int { return compareKeys(a.key, c.key) })
	var pool []byte
	owner := make([]int32, 0)
	for ci, c := range children {
		data, err := b.getPending(ctx, c)
		if err != nil {
			return nil, nil, err
		}
		pool = append(pool, data...)
		for range len(data) / b.size {
			owner = append(owner, int32(ci))
		}
	}
	idx := make([]uint32, len(pool)/b.size)
	for i := range idx {
		idx[i] = uint32(i)
	}
	kept, rest := b.sample(wk, pool, k, idx)
	lists := make([][]uint32, len(children))
	for _, i := range rest {
		lists[owner[i]] = append(lists[owner[i]], i)
	}
	var outs []nodeOut
	for ci, list := range lists {
		if len(list) == 0 {
			continue
		}
		slices.Sort(list) // the order they arrived in
		o, err := b.encode(ctx, wk, pool, children[ci].key, list)
		if err != nil {
			return nil, nil, err
		}
		outs = append(outs, o)
	}
	slices.Sort(kept)
	records := make([]byte, 0, len(kept)*b.size)
	for _, i := range kept {
		records = append(records, pool[int(i)*b.size:(int(i)+1)*b.size]...)
	}
	p, err := b.putPending(ctx, k, records)
	return outs, p, err
}
