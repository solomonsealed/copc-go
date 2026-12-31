// Package grid rasterises points into grids: digital elevation, surface and canopy
// height models, or any statistic of a dimension in cells. It works as PDAL's
// writers.gdal does, so the two give the same cells: a point counts towards every cell
// whose centre is closer than a radius.
//
// A Grid writes to Zarr and Icechunk through geozarr-go, as a dataset rioxarray and
// xarray open with its coordinate reference system and transform.
package grid

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"slices"

	geozarr "github.com/solomonsealed/geozarr-go"
	zarr "github.com/solomonsealed/zarr-go"

	"github.com/solomonsealed/copc-go/las"
)

// Stat is a statistic of the points in a cell.
type Stat uint8

// The statistics.
const (
	Min Stat = iota
	Max
	Mean
	Count
)

// AllStats is what a Spec without Stats computes.
var AllStats = []Stat{Min, Max, Mean, Count}

// Name returns the statistic's name, which is its variable's in a dataset.
func (s Stat) Name() string {
	switch s {
	case Min:
		return "min"
	case Max:
		return "max"
	case Mean:
		return "mean"
	case Count:
		return "count"
	}
	return fmt.Sprintf("stat%d", uint8(s))
}

// Spec says how to build a grid.
type Spec struct {
	// Resolution is the side of a cell.
	Resolution float64
	// Radius is how far a point reaches: it counts towards every cell whose centre is
	// closer. By default Resolution times the square root of 2, as in writers.gdal.
	Radius float64
	// Bin counts a point in the one cell it falls in, ignoring Radius, as
	// writers.gdal's binmode does.
	Bin bool
	// Stats are the statistics to compute: AllStats if empty.
	Stats []Stat
	// Value gives the value of point i: its real Z by default.
	Value func(p *las.Points, i int) float64
	// Position gives the place of point i in the grid's coordinate reference system:
	// its real X and Y by default. It places points moved into another system, by a
	// datum shift say, without rounding them to the scale of raw coordinates, as PDAL
	// keeps doubles from filters.reprojection to writers.gdal.
	Position func(p *las.Points, i int) (x, y float64)
	// Keep, if not nil, picks the points to count.
	Keep func(p *las.Points, i int) bool
	// Frame fixes the grid's place and size. By default, the grid covers the points
	// given to Build, starting at their lowest corner.
	Frame *Frame
	// MaxBytes limits the memory a grid's cells take: DefaultMaxBytes if 0 or less.
	// Count takes 4 bytes a cell, and Min, Max and Mean 8 each; Terrain's three models
	// take 32 between them. A frame found from points covers them all, so one point far
	// from the rest can ask for terabytes, and Go can't recover from failing to
	// allocate them. New, Build, Terrain and NewTerrain refuse a larger grid with
	// ErrTooLarge, before allocating it.
	MaxBytes int64
}

// DefaultMaxBytes is the memory a grid's cells take at most unless Spec.MaxBytes says
// otherwise: 4 GiB, about 150 million cells of every statistic.
const DefaultMaxBytes int64 = 4 << 30

// ErrTooLarge is the error, wrapped with the grid's frame, for a grid whose cells would
// take more memory than Spec.MaxBytes allows.
var ErrTooLarge = errors.New("grid: over the memory limit")

// Frame is where a grid lies. Rows run from north to south.
type Frame struct {
	// OriginX and OriginY are the grid's lowest corner.
	OriginX, OriginY float64
	Resolution       float64
	Width, Height    int
}

// Transform returns the affine transform from a cell's column and row to its corner, in
// GDAL's order of a, b, c, d, e, f as rasterio prints it: x = a*col + b*row + c.
func (f Frame) Transform() geozarr.Affine {
	return geozarr.Affine{f.Resolution, 0, f.OriginX, 0, -f.Resolution, f.OriginY + f.Resolution*float64(f.Height)}
}

// Grid is a grid of statistics. Each slice holds Width*Height values, rows from north
// to south; a cell without points holds NaN, and 0 in Count. Before Finish, the slices hold
// only the part of the frame around the points so far.
type Grid struct {
	Frame
	Min, Max, Mean []float64
	Count          []uint32
	// CRS is the coordinate reference system, as WKT, for those who set it.
	CRS string

	spec   Spec
	radius float64
	reach  float64 // how many columns and rows from a point's cell to look for others
	stats  map[Stat]bool
	means  []float64 // running means, before cells without points become NaN
	done   bool

	// The columns and rows, from the south, that the slices hold, and those around points.
	held, reached    image.Rectangle
	centerX, centerY []float64 // of the held columns and rows
}

// New returns an empty grid for spec, which must have a Frame.
func New(spec Spec) (*Grid, error) {
	if spec.Frame == nil {
		return nil, errors.New("grid: New needs a Frame: Build finds one from its points")
	}
	f := *spec.Frame
	f.Resolution = spec.Resolution
	return newGrid(spec, f)
}

func newGrid(spec Spec, f Frame) (*Grid, error) {
	if !(spec.Resolution > 0) || math.IsInf(spec.Resolution, 0) {
		return nil, fmt.Errorf("grid: resolution %v", spec.Resolution)
	}
	if f.Width <= 0 || f.Height <= 0 {
		return nil, fmt.Errorf("grid: %d by %d cells", f.Width, f.Height)
	}
	g := &Grid{Frame: f, spec: spec, radius: spec.Radius, stats: map[Stat]bool{}}
	if g.radius == 0 {
		g.radius = spec.Resolution * math.Sqrt2
	}
	if !(g.radius > 0) {
		return nil, fmt.Errorf("grid: radius %v", g.radius)
	}
	g.reach = math.Ceil(g.radius/f.Resolution) + 1
	stats := spec.Stats
	if len(stats) == 0 {
		stats = AllStats
	}
	perCell := int64(4) // Count
	var seen [Count + 1]bool
	for _, s := range stats {
		if s > Count {
			return nil, fmt.Errorf("grid: unknown statistic %d", s)
		}
		if s != Count && !seen[s] {
			perCell += 8
		}
		seen[s] = true
	}
	if err := checkSize(spec, f, perCell, 1); err != nil {
		return nil, err
	}
	if int64(f.Width)*int64(f.Height) > 1<<40 {
		return nil, fmt.Errorf("grid: %d by %d cells is too many", f.Width, f.Height)
	}
	// The slices are empty until there are points: see hold.
	g.Count = []uint32{}
	for _, s := range stats {
		if g.stats[s] {
			continue
		}
		g.stats[s] = true
		switch s {
		case Min:
			g.Min = []float64{}
		case Max:
			g.Max = []float64{}
		case Mean:
			g.means = []float64{}
		}
	}
	return g, nil
}

// checkSize refuses a frame if grids on it take more memory than spec.MaxBytes allows:
// perCell bytes a cell, and unless they bin, the centres of the rows and columns that
// each of the grids keeps.
func checkSize(spec Spec, f Frame, perCell, grids int64) error {
	if f.Width <= 0 || f.Height <= 0 {
		return nil // New refuses these
	}
	limit := spec.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxBytes
	}
	cells := int64(f.Width) * int64(f.Height) // under 1<<62, from two positive ints
	var centres int64
	if !spec.Bin {
		centres = grids * 8 * (int64(f.Width) + int64(f.Height))
	}
	// cells*perCell + centres > limit, without overflowing.
	if cells <= (limit-centres)/perCell && centres <= limit {
		return nil
	}
	need := float64(cells)*float64(perCell) + float64(centres)
	return fmt.Errorf("%w: %d by %d cells of %v from (%v, %v) to (%v, %v) would take %s, and the limit is %s",
		ErrTooLarge, f.Width, f.Height, f.Resolution, f.OriginX, f.OriginY,
		f.OriginX+float64(f.Width)*f.Resolution, f.OriginY+float64(f.Height)*f.Resolution,
		byteSize(need), byteSize(float64(limit)))
}

// byteSize formats a number of bytes for an error.
func byteSize(n float64) string {
	if n < 1<<10 {
		return fmt.Sprintf("%.0f bytes", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	n /= 1 << 10
	i := 0
	for n >= 1<<10 && i < len(units)-1 {
		n /= 1 << 10
		i++
	}
	return fmt.Sprintf("%.1f %s", n, units[i])
}

// real returns a real coordinate, correctly rounded and the same on every platform. A
// point exactly as far from a cell's centre as the radius counts or not by the last
// bit, so this has to be what PDAL computes, which fuses this multiply-add on arm64 and
// on others that can. On those that can't, writers.gdal can differ in such a cell.
func real(raw int32, p *las.Points, axis int) float64 {
	return math.FMA(float64(raw), p.Scale[axis], p.Offset[axis])
}

// Build returns the grid of some points.
func Build(ctx context.Context, p *las.Points, spec Spec) (*Grid, error) {
	var g *Grid
	var err error
	if spec.Frame != nil {
		g, err = New(spec)
	} else {
		var f Frame
		if f, err = frameOf(p, spec); err != nil {
			return nil, err
		}
		g, err = newGrid(spec, f)
	}
	if err != nil {
		return nil, err
	}
	if err := g.Add(ctx, p); err != nil {
		return nil, err
	}
	g.Finish()
	return g, nil
}

// frameOf returns the frame Build makes for some points.
func frameOf(p *las.Points, spec Spec) (Frame, error) {
	e := NewExtent(spec)
	if err := e.Add(p); err != nil {
		return Frame{}, err
	}
	return e.Frame()
}

// Extent finds the frame Build makes for points given in batches, for points too many
// to hold at once: a first pass finds the frame, and a second adds them to a grid on
// it.
type Extent struct {
	spec                   Spec
	points                 bool
	minX, minY, maxX, maxY float64
}

// NewExtent returns an empty extent, of the points that spec.Keep picks, at the places
// spec.Position gives.
func NewExtent(spec Spec) *Extent {
	return &Extent{spec: spec, minX: math.Inf(1), minY: math.Inf(1), maxX: math.Inf(-1), maxY: math.Inf(-1)}
}

// Add widens the extent to some points.
func (e *Extent) Add(p *las.Points) error {
	if p.Len() == 0 {
		return nil
	}
	if e.spec.Position == nil && p.Fields&las.XYZ == 0 {
		return errors.New("grid: the points have no coordinates")
	}
	e.points = true
	for i := range p.Len() {
		if e.spec.Keep != nil && !e.spec.Keep(p, i) {
			continue
		}
		x, y := position(p, i, e.spec.Position)
		e.minX, e.maxX = min(e.minX, x), max(e.maxX, x)
		e.minY, e.maxY = min(e.minY, y), max(e.maxY, y)
	}
	return nil
}

// Frame returns the frame writers.gdal makes for the points: starting at their lowest
// corner, one cell more than their extent holds.
func (e *Extent) Frame() (Frame, error) {
	if !e.points {
		return Frame{}, errors.New("grid: no points, and no Frame to say where the grid is")
	}
	if e.minX > e.maxX {
		return Frame{}, errors.New("grid: Keep kept no points, and no Frame says where the grid is")
	}
	res := e.spec.Resolution
	w := math.Floor((e.maxX-e.minX)/res) + 1
	h := math.Floor((e.maxY-e.minY)/res) + 1
	if !(w >= 1 && h >= 1) || w > math.MaxInt32 || h > math.MaxInt32 {
		return Frame{}, fmt.Errorf("grid: points from (%v, %v) to (%v, %v) make %v by %v cells of %v", e.minX, e.minY, e.maxX, e.maxY, w, h, res)
	}
	return Frame{OriginX: e.minX, OriginY: e.minY, Resolution: res, Width: int(w), Height: int(h)}, nil
}

// Add counts some points. The mean of a cell depends on the order of its points in the
// last bits, as it does in writers.gdal.
func (g *Grid) Add(ctx context.Context, p *las.Points) error {
	if g.done {
		return errors.New("grid: Add after Finish")
	}
	if (g.spec.Position == nil || g.spec.Value == nil) && p.Fields&las.XYZ == 0 {
		return errors.New("grid: the points have no coordinates")
	}
	for i := range p.Len() {
		if i&0xFFFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if g.spec.Keep != nil && !g.spec.Keep(p, i) {
			continue
		}
		var v float64
		if g.spec.Value != nil {
			v = g.spec.Value(p, i)
		} else {
			v = real(p.Z[i], p, 2)
		}
		x, y := position(p, i, g.spec.Position)
		g.addPoint(x, y, v)
	}
	return nil
}

// position returns the place of point i: what fn says, or its real X and Y.
func position(p *las.Points, i int, fn func(p *las.Points, i int) (x, y float64)) (x, y float64) {
	if fn != nil {
		return fn(p, i)
	}
	return real(p.X[i], p, 0), real(p.Y[i], p, 1)
}

// addPoint updates the cells a point reaches. writers.gdal walks four quadrants around
// the point's cell; the cells within a radius are the same, and each sees the point
// once, so a plain walk over them gives the same result.
func (g *Grid) addPoint(x, y, v float64) {
	res := g.Resolution
	col := math.Floor((x - g.OriginX) / res)
	row := math.Floor((y - g.OriginY) / res)
	if g.spec.Bin {
		if col >= 0 && row >= 0 && col < float64(g.Width) && row < float64(g.Height) {
			i, j := int(col), int(row)
			if cell := image.Rect(i, j, i+1, j+1); !cell.In(g.held) {
				g.hold(cell)
			}
			g.update(g.index(i-g.held.Min.X, j-g.held.Min.Y), v)
		}
		return
	}
	reach := g.reach
	// A point this far off reaches no cell. Converting its distance to an int could give
	// anything, and a NaN is refused here too.
	if !(col+reach >= 0 && col-reach < float64(g.Width) && row+reach >= 0 && row-reach < float64(g.Height)) {
		return
	}
	colLo := int(max(col-reach, 0))
	colHi := int(min(col+reach, float64(g.Width-1)))
	rowLo := int(max(row-reach, 0))
	rowHi := int(min(row+reach, float64(g.Height-1)))
	if colLo < g.held.Min.X || rowLo < g.held.Min.Y || colHi >= g.held.Max.X || rowHi >= g.held.Max.Y {
		g.hold(image.Rect(colLo, rowLo, colHi+1, rowHi+1))
	}
	// From here on, columns and rows count from the first ones held.
	colLo, colHi = colLo-g.held.Min.X, colHi-g.held.Min.X
	rowLo, rowHi = rowLo-g.held.Min.Y, rowHi-g.held.Min.Y
	// Most of that square is too far away. A cell in a column or a row whose centre is a
	// radius away does not count: the square root of dx*dx is dx to the last bit, and
	// adding dy*dy makes it no smaller.
	for colLo <= colHi && x-g.centerX[colLo] >= g.radius {
		colLo++
	}
	for colLo <= colHi && g.centerX[colHi]-x >= g.radius {
		colHi--
	}
	for j := rowLo; j <= rowHi; j++ {
		dy := g.centerY[j] - y
		if math.Abs(dy) >= g.radius {
			continue
		}
		first := g.index(0, j)
		for i := colLo; i <= colHi; i++ {
			dx := g.centerX[i] - x
			if math.Sqrt(float64(dx*dx)+float64(dy*dy)) < g.radius {
				g.update(first+i, v)
			}
		}
	}
}

// hold makes room in the slices for a block of cells. They then hold the block around all
// points so far, with a quarter more columns and rows on each side, or the whole frame if
// that block is a quarter of it. So a frame far larger than its points need, as the header
// of a file can give, takes at most four times the memory of that block.
func (g *Grid) hold(cells image.Rectangle) {
	g.reached = g.reached.Union(cells)
	from, to := g.held, image.Rect(0, 0, g.Width, g.Height)
	if w, h := g.reached.Dx(), g.reached.Dy(); w*h < g.Width*g.Height/4 {
		room := image.Pt(w/4, h/4)
		to = to.Intersect(image.Rectangle{Min: g.reached.Min.Sub(room), Max: g.reached.Max.Add(room)})
	}
	g.held = to
	g.Count = moved(g.Count, from, to, 0)
	g.Min = moved(g.Min, from, to, math.Inf(1))
	g.Max = moved(g.Max, from, to, math.Inf(-1))
	g.means = moved(g.means, from, to, 0)
	if !g.spec.Bin {
		g.centerX = centers(g.OriginX, g.Resolution, to.Min.X, to.Max.X)
		g.centerY = centers(g.OriginY, g.Resolution, to.Min.Y, to.Max.Y)
	}
}

// moved returns a larger block of cells with the values of one inside it, or nil for the
// slice of a statistic that the grid leaves out.
func moved[T any](values []T, from, to image.Rectangle, empty T) []T {
	if values == nil {
		return nil
	}
	out := slices.Repeat([]T{empty}, to.Dx()*to.Dy())
	at := (to.Max.Y-from.Max.Y)*to.Dx() + from.Min.X - to.Min.X // of the first value, in the northwest
	for row := range from.Dy() {
		copy(out[at+row*to.Dx():], values[row*from.Dx():(row+1)*from.Dx()])
	}
	return out
}

// centers returns the centres of the cells from lo up to hi, fused as real's coordinates
// are.
func centers(origin, res float64, lo, hi int) []float64 {
	c := make([]float64, hi-lo)
	for i := range c {
		c[i] = math.FMA(float64(lo+i)+0.5, res, origin)
	}
	return c
}

// index returns where the slices keep a cell, from its column and row among those held.
func (g *Grid) index(col, row int) int { return (g.held.Dy()-1-row)*g.held.Dx() + col }

// update counts a value in the cell at an index.
func (g *Grid) update(at int, v float64) {
	g.Count[at]++
	if g.Min != nil {
		g.Min[at] = min(g.Min[at], v)
	}
	if g.Max != nil {
		g.Max[at] = max(g.Max[at], v)
	}
	if g.means != nil {
		g.means[at] += (v - g.means[at]) / float64(g.Count[at])
	}
}

// Finish makes the grid ready to read: cells without points become NaN. It returns the
// grid.
func (g *Grid) Finish() *Grid {
	if g.done {
		return g
	}
	g.done = true
	if frame := image.Rect(0, 0, g.Width, g.Height); g.held != frame {
		g.hold(frame)
	}
	g.Mean, g.means = g.means, nil
	g.centerX, g.centerY = nil, nil
	for i, n := range g.Count {
		if n > 0 {
			continue
		}
		if g.Min != nil {
			g.Min[i] = math.NaN()
		}
		if g.Max != nil {
			g.Max[i] = math.NaN()
		}
		if g.Mean != nil {
			g.Mean[i] = math.NaN()
		}
	}
	return g
}

// Layer is a named array of values on a Frame.
type Layer struct {
	Name   string
	Values []float64
	// Counts, instead of Values, makes an integer layer without a fill value.
	Counts []uint32
}

// Layers returns the grid's statistics as layers.
func (g *Grid) Layers() []Layer {
	var out []Layer
	if g.Min != nil {
		out = append(out, Layer{Name: Min.Name(), Values: g.Min})
	}
	if g.Max != nil {
		out = append(out, Layer{Name: Max.Name(), Values: g.Max})
	}
	if g.Mean != nil {
		out = append(out, Layer{Name: Mean.Name(), Values: g.Mean})
	}
	if g.stats[Count] {
		out = append(out, Layer{Name: Count.Name(), Counts: g.Count})
	}
	return out
}

// Terrain builds the usual models of a LiDAR survey on one frame:
//
//	dem  the lowest ground point in a cell: an elevation model
//	dsm  the highest point in a cell: a surface model
//	chm  the difference, a canopy height model, where both exist
//
// isGround picks the ground points: by default class 2. spec.Keep, if set, picks the
// points of all three: a ground point it leaves out is in none of them. For a ground
// that Keep doesn't pick, build the models with Build, on one Frame.
func Terrain(ctx context.Context, p *las.Points, spec Spec, isGround func(p *las.Points, i int) bool) ([]Layer, Frame, error) {
	if p.Fields&las.Classification == 0 && isGround == nil {
		return nil, Frame{}, errNoClasses
	}
	if spec.Frame == nil {
		f, err := frameOf(p, spec)
		if err != nil {
			return nil, Frame{}, err
		}
		spec.Frame = &f
	}
	t, err := NewTerrain(spec, isGround)
	if err != nil {
		return nil, Frame{}, err
	}
	if err := t.Add(ctx, p); err != nil {
		return nil, Frame{}, err
	}
	return t.Layers(), t.Frame(), nil
}

var errNoClasses = errors.New("grid: Terrain needs the points' classes")

// TerrainModels builds Terrain's models from points given in batches, on one Frame.
type TerrainModels struct {
	dsm, dem      *Grid
	defaultGround bool
}

// NewTerrain returns Terrain's models, empty, for spec, which must have a Frame: an
// Extent finds the one Terrain makes.
func NewTerrain(spec Spec, isGround func(p *las.Points, i int) bool) (*TerrainModels, error) {
	if spec.Frame == nil {
		return nil, errors.New("grid: NewTerrain needs a Frame: Terrain finds one from its points")
	}
	// Two grids of Count and a statistic each, and the canopy heights Layers makes.
	f := *spec.Frame
	f.Resolution = spec.Resolution
	if err := checkSize(spec, f, 2*(4+8)+8, 2); err != nil {
		return nil, err
	}
	t := &TerrainModels{defaultGround: isGround == nil}
	if isGround == nil {
		isGround = func(p *las.Points, i int) bool { return p.Classification[i] == 2 }
	}
	if keep := spec.Keep; keep != nil {
		ground := isGround
		isGround = func(p *las.Points, i int) bool { return keep(p, i) && ground(p, i) }
	}
	all := spec
	all.Stats = []Stat{Max}
	var err error
	if t.dsm, err = New(all); err != nil {
		return nil, err
	}
	ground := spec
	ground.Stats = []Stat{Min}
	ground.Keep = isGround
	if t.dem, err = New(ground); err != nil {
		return nil, err
	}
	return t, nil
}

// Add counts some points in each model.
func (t *TerrainModels) Add(ctx context.Context, p *las.Points) error {
	if t.defaultGround && p.Fields&las.Classification == 0 {
		return errNoClasses
	}
	if err := t.dsm.Add(ctx, p); err != nil {
		return err
	}
	return t.dem.Add(ctx, p)
}

// Frame returns the models' frame.
func (t *TerrainModels) Frame() Frame { return t.dsm.Frame }

// Layers finishes the models, and returns them as Terrain does.
func (t *TerrainModels) Layers() []Layer {
	dsm, dem := t.dsm.Finish(), t.dem.Finish()
	chm := make([]float64, len(dsm.Max))
	for i := range chm {
		chm[i] = dsm.Max[i] - dem.Min[i] // NaN if either is
	}
	return []Layer{{Name: "dem", Values: dem.Min}, {Name: "dsm", Values: dsm.Max}, {Name: "chm", Values: chm}}
}

// Dataset returns layers as a dataset for geozarr-go: x and y coordinates at cell
// centres, and a grid mapping with the coordinate reference system, a WKT string, and
// the transform, as rioxarray writes them. Without WKT, it has only the transform.
func Dataset(f Frame, layers []Layer, wkt string) (*geozarr.DatasetSpec, error) {
	xs := make([]float64, f.Width)
	for i := range xs {
		xs[i] = f.OriginX + (float64(i)+0.5)*f.Resolution
	}
	ys := make([]float64, f.Height)
	for j := range ys {
		ys[j] = f.OriginY + (float64(f.Height-1-j)+0.5)*f.Resolution
	}
	xa, err := zarr.FromSlice([]uint64{uint64(f.Width)}, xs)
	if err != nil {
		return nil, err
	}
	ya, err := zarr.FromSlice([]uint64{uint64(f.Height)}, ys)
	if err != nil {
		return nil, err
	}
	ds := &geozarr.DatasetSpec{
		Variables: []*geozarr.VariableSpec{
			{Name: "x", Dims: []string{"x"}, Data: &geozarr.Data{Values: xa}},
			{Name: "y", Dims: []string{"y"}, Data: &geozarr.Data{Values: ya}},
		},
	}
	shape := []uint64{uint64(f.Height), uint64(f.Width)}
	for _, l := range layers {
		var a *zarr.NDArray
		if l.Counts != nil {
			a, err = zarr.FromSlice(shape, l.Counts)
		} else {
			a, err = zarr.FromSlice(shape, l.Values)
		}
		if err != nil {
			return nil, fmt.Errorf("grid: layer %q: %w", l.Name, err)
		}
		ds.Variables = append(ds.Variables, &geozarr.VariableSpec{Name: l.Name, Dims: []string{"y", "x"}, Data: &geozarr.Data{Values: a}})
	}
	if wkt != "" {
		if err := writeCRS(ds, wkt); err != nil {
			return nil, err
		}
	}
	if err := ds.WriteTransform(f.Transform(), nil); err != nil {
		return nil, fmt.Errorf("grid: %w", err)
	}
	return ds, nil
}

// writeCRS records a coordinate reference system. geozarr-go writes the ones whose code
// it knows, as rioxarray does; LAS files hold any WKT, often without a code or with a
// vertical part, and rioxarray reads those from the same attributes, so they go there
// as they are.
func writeCRS(ds *geozarr.DatasetSpec, wkt string) error {
	if len(wkt) > maxWKTBytes {
		return fmt.Errorf("grid: a coordinate reference system of %d bytes", len(wkt))
	}
	if crs, err := geozarr.ParseWKT(wkt); err == nil {
		if err := ds.WriteCRS(crs, nil); err == nil {
			return nil
		} else if !errors.Is(err, geozarr.ErrUnsupported) {
			return fmt.Errorf("grid: %w", err)
		}
	} else if !looksLikeWKT(wkt) {
		return fmt.Errorf("grid: the coordinate reference system is not WKT: %w", err)
	}
	zero, err := zarr.FromSlice([]uint64{}, []int64{0})
	if err != nil {
		return err
	}
	attrs := geozarr.NewAttrs("crs_wkt", wkt, "spatial_ref", wkt)
	ds.Variables = append(ds.Variables, &geozarr.VariableSpec{
		Name: gridMapping, Dims: []string{}, Data: &geozarr.Data{Values: zero}, Attrs: attrs,
		Encoding: map[string]any{}, Coord: true,
	})
	for _, v := range ds.Variables {
		if len(v.Dims) == 2 {
			if v.Encoding == nil {
				v.Encoding = map[string]any{}
			}
			v.Encoding["grid_mapping"] = gridMapping
		}
	}
	return nil
}

// gridMapping is the variable that holds the CRS, under the name rioxarray gives it.
const gridMapping = "spatial_ref"

// maxWKTBytes is as much as a LAS record holds. geozarr-go's parser recurses once for
// every two bytes it is given, and a stack overflow can't be recovered from.
const maxWKTBytes = 1 << 16

// looksLikeWKT reports whether text starts like a WKT node: a keyword and a bracket.
func looksLikeWKT(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '[' || c == '(' {
			return i > 0
		}
		if c != '_' && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return false
}

// Write writes layers as a Zarr dataset at a path of a store. Pass
// icechunksrc.Store(session) as store to write to an Icechunk session.
func Write(ctx context.Context, store zarr.WritableStore, path string, f Frame, layers []Layer, wkt string) error {
	ds, err := Dataset(f, layers, wkt)
	if err != nil {
		return err
	}
	return geozarr.Write(ctx, store, path, ds, nil)
}
