package grid

import (
	"context"
	"errors"
	"image"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	"github.com/solomonsealed/copc-go/las"
)

func points(xyz ...float64) *las.Points {
	n := len(xyz) / 3
	p := las.NewPoints(6, 0, las.XYZ|las.Classification, n)
	p.Scale = [3]float64{0.5, 0.5, 0.5}
	for i := range n {
		p.X[i] = int32(xyz[3*i] * 2)
		p.Y[i] = int32(xyz[3*i+1] * 2)
		p.Z[i] = int32(xyz[3*i+2] * 2)
	}
	return p
}

func TestBin(t *testing.T) {
	ctx := context.Background()
	// Cells of side 1 from (0, 0): 3 columns and 2 rows.
	p := points(0, 0, 1, 0.5, 0.5, 3, 2, 1, 5, 1, 0, 7)
	g, err := Build(ctx, p, Spec{Resolution: 1, Bin: true})
	if err != nil {
		t.Fatal(err)
	}
	if g.Width != 3 || g.Height != 2 {
		t.Fatalf("%d by %d cells", g.Width, g.Height)
	}
	// Row 0 is the northern one: y from 1 to 2.
	wantCount := []uint32{0, 0, 1, 2, 1, 0}
	for i, n := range wantCount {
		if g.Count[i] != n {
			t.Errorf("cell %d: count %d, want %d", i, g.Count[i], n)
		}
	}
	if g.Min[3] != 1 || g.Max[3] != 3 || g.Mean[3] != 2 {
		t.Errorf("cell 3: min %v, max %v, mean %v", g.Min[3], g.Max[3], g.Mean[3])
	}
	if g.Min[2] != 5 || g.Min[4] != 7 {
		t.Errorf("min %v", g.Min)
	}
	if !math.IsNaN(g.Min[0]) || !math.IsNaN(g.Max[1]) || !math.IsNaN(g.Mean[5]) {
		t.Errorf("empty cells: %v %v %v", g.Min, g.Max, g.Mean)
	}
	if tr := g.Transform(); tr != [6]float64{1, 0, 0, 0, -1, 2} {
		t.Errorf("transform %v", tr)
	}
}

func TestRadius(t *testing.T) {
	ctx := context.Background()
	f := &Frame{Width: 5, Height: 5}
	p := points(2.5, 2.5, 9)
	// A radius just above the distance to the nearest centres: the centre's four
	// neighbours are 1 away, the diagonals 1.41.
	g, err := Build(ctx, p, Spec{Resolution: 1, Radius: 1.1, Frame: f})
	if err != nil {
		t.Fatal(err)
	}
	sum := uint32(0)
	for _, n := range g.Count {
		sum += n
	}
	if sum != 5 {
		t.Errorf("a radius of 1.1 reached %d cells", sum)
	}
	g, err = Build(ctx, p, Spec{Resolution: 1, Frame: f})
	if err != nil {
		t.Fatal(err)
	}
	sum = 0
	for _, n := range g.Count {
		sum += n
	}
	// The default radius is the diagonal, which it must exceed: 4 + 1 cells at 1 and
	// less, as the diagonal cells are exactly that far, give or take a bit.
	if sum != 5 && sum != 9 {
		t.Errorf("the default radius reached %d cells", sum)
	}
}

// A point counts in the cells whose centre is closer than the radius and in no others,
// also where a centre is exactly that far away.
func TestReach(t *testing.T) {
	rng := rand.New(rand.NewPCG(58, 0))
	for range 1000 {
		res := []float64{1, 0.5, 0.1, 3}[rng.IntN(4)]
		spec := Spec{
			Resolution: res,
			Radius:     res * []float64{0, 0.2, 0.5, 1, 1.5, 2, 3.7}[rng.IntN(7)], // 0 is the default
			Frame:      &Frame{OriginX: float64(rng.IntN(9)) - 4, OriginY: float64(rng.IntN(9)) - 4, Width: 1 + rng.IntN(9), Height: 1 + rng.IntN(9)},
		}
		g, err := New(spec)
		if err != nil {
			t.Fatal(err)
		}
		want, err := New(spec)
		if err != nil {
			t.Fatal(err)
		}
		want.hold(image.Rect(0, 0, want.Width, want.Height))
		for range 20 {
			// Half of a cell apart, so that distances meet the radius, or anywhere.
			x := want.OriginX + res/2*float64(rng.IntN(2*want.Width+9)-4)
			y := want.OriginY + res/2*float64(rng.IntN(2*want.Height+9)-4)
			if rng.IntN(4) == 0 {
				x, y = x+res*rng.Float64(), y+res*rng.Float64()
			}
			v := rng.Float64()
			g.addPoint(x, y, v)
			for j, cy := range want.centerY {
				for i, cx := range want.centerX {
					dx, dy := cx-x, cy-y
					if math.Sqrt(float64(dx*dx)+float64(dy*dy)) < want.radius {
						want.update(want.index(i, j), v)
					}
				}
			}
		}
		g.hold(want.held)
		if !slices.Equal(g.Count, want.Count) || !slices.Equal(g.Min, want.Min) || !slices.Equal(g.Max, want.Max) || !slices.Equal(g.means, want.means) {
			t.Fatalf("resolution %v, radius %v, frame %+v: counts %v, want %v", res, g.radius, g.Frame, g.Count, want.Count)
		}
	}
}

// A grid's slices grow with its points, and give what those of the whole frame would. They
// hold at most four cells for each one in the block that its points come close to.
func TestGrowingGrid(t *testing.T) {
	rng := rand.New(rand.NewPCG(73, 0))
	for range 300 {
		spec := Spec{
			Resolution: 0.7,
			Bin:        rng.IntN(3) == 0,
			Radius:     []float64{0, 0.3, 4.1}[rng.IntN(3)], // 0 is the default
			Stats:      [][]Stat{nil, {Min, Mean}, {Max, Count}}[rng.IntN(3)],
			Frame:      &Frame{OriginX: -7.3, OriginY: 5e6 + 0.1, Width: 1 + rng.IntN(300), Height: 1 + rng.IntN(300)},
		}
		g, err := New(spec)
		if err != nil {
			t.Fatal(err)
		}
		want, err := New(spec)
		if err != nil {
			t.Fatal(err)
		}
		whole := image.Rect(0, 0, want.Width, want.Height)
		want.hold(whole)
		// The points wander off from anywhere, and out of the frame.
		x, y := rng.Float64()*float64(g.Width), rng.Float64()*float64(g.Height)
		step := 5 * rng.Float64()
		for range 500 {
			x, y = x+step*rng.NormFloat64(), y+step*rng.NormFloat64()
			v := rng.NormFloat64()
			g.addPoint(g.OriginX+0.7*x, g.OriginY+0.7*y, v)
			want.addPoint(g.OriginX+0.7*x, g.OriginY+0.7*y, v)
			if len(g.Count)/4 > g.reached.Dx()*g.reached.Dy() {
				t.Fatalf("%+v: %d cells for points in a block of %v", g.Frame, len(g.Count), g.reached)
			}
		}
		g.Finish()
		want.Finish()
		if !slices.Equal(g.Count, want.Count) || !sameBits(g.Min, want.Min) || !sameBits(g.Max, want.Max) || !sameBits(g.Mean, want.Mean) {
			t.Fatalf("%+v: the grid differs from one of the whole frame", spec)
		}
	}
}

func TestKeepAndValue(t *testing.T) {
	ctx := context.Background()
	p := points(0, 0, 1, 0, 0, 2)
	p.Classification[1] = 2
	g, err := Build(ctx, p, Spec{Resolution: 1, Bin: true, Keep: func(p *las.Points, i int) bool { return p.Classification[i] == 2 }})
	if err != nil {
		t.Fatal(err)
	}
	if g.Count[0] != 1 || g.Max[0] != 2 {
		t.Errorf("Keep: count %d, max %v", g.Count[0], g.Max[0])
	}
	if _, err := Build(ctx, p, Spec{Resolution: 1, Keep: func(*las.Points, int) bool { return false }}); err == nil {
		t.Error("nothing kept and no frame was accepted")
	}
	g, err = Build(ctx, p, Spec{Resolution: 1, Bin: true, Value: func(p *las.Points, i int) float64 { return float64(p.Classification[i]) }})
	if err != nil {
		t.Fatal(err)
	}
	if g.Max[0] != 2 || g.Min[0] != 0 {
		t.Errorf("Value: min %v, max %v", g.Min[0], g.Max[0])
	}
}

// Position places points where a caller says, as doubles: after a datum shift, say.
func TestPosition(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(3, 4))
	p := las.NewPoints(6, 0, las.XYZ|las.Classification, 2000)
	p.Scale = [3]float64{0.01, 0.01, 0.01}
	p.Offset = [3]float64{500000, 4000000, 0}
	for i := range p.Len() {
		p.X[i], p.Y[i], p.Z[i] = int32(rng.IntN(3000)), int32(rng.IntN(2000)), int32(rng.IntN(10000))
	}

	// Each point's own real X and Y give the same grid, to the last bit.
	want, err := Build(ctx, p, Spec{Resolution: 1})
	if err != nil {
		t.Fatal(err)
	}
	own := func(p *las.Points, i int) (float64, float64) {
		return math.FMA(float64(p.X[i]), p.Scale[0], p.Offset[0]), math.FMA(float64(p.Y[i]), p.Scale[1], p.Offset[1])
	}
	got, err := Build(ctx, p, Spec{Resolution: 1, Position: own})
	if err != nil {
		t.Fatal(err)
	}
	if got.Frame != want.Frame || !slices.Equal(got.Count, want.Count) || !sameBits(got.Min, want.Min) || !sameBits(got.Max, want.Max) || !sameBits(got.Mean, want.Mean) {
		t.Error("points at their own place grid differently")
	}

	// Moved points make their own frame, from their lowest corner, and count where
	// they were moved to.
	const dx, dy = -1.2345678, 0.7654321
	moved := func(p *las.Points, i int) (float64, float64) {
		x, y := own(p, i)
		return x + dx, y + dy
	}
	got, err = Build(ctx, p, Spec{Resolution: 1, Position: moved})
	if err != nil {
		t.Fatal(err)
	}
	if got.OriginX != want.OriginX+dx || got.OriginY != want.OriginY+dy || got.Width != want.Width || got.Height != want.Height {
		t.Errorf("frame %+v, from %+v", got.Frame, want.Frame)
	}
	if !slices.Equal(got.Count, want.Count) {
		t.Error("moving every point and the frame together changed the counts")
	}
	// A place is not rounded to the points' scale. One point is exactly a radius away
	// from the centre of the cell to its east; moved 4 mm towards it, it counts there,
	// and rounding to the scale of 1 cm would have put it back.
	one := points(0.5, 0.5, 1)
	one.Scale = [3]float64{0.01, 0.01, 0.01}
	one.X[0], one.Y[0], one.Z[0] = 50, 50, 100
	f := &Frame{Width: 2, Height: 1}
	g, err := Build(ctx, one, Spec{Resolution: 1, Radius: 1, Frame: f})
	if err != nil {
		t.Fatal(err)
	}
	if g.Count[1] != 0 {
		t.Fatal("a point exactly a radius away counted")
	}
	east := func(p *las.Points, i int) (float64, float64) { return 0.504, 0.5 }
	g, err = Build(ctx, one, Spec{Resolution: 1, Radius: 1, Frame: f, Position: east})
	if err != nil {
		t.Fatal(err)
	}
	if g.Count[0] != 1 || g.Count[1] != 1 {
		t.Errorf("counts %v, want [1 1]", g.Count)
	}

	// With a place and a value, points need no coordinates of their own.
	xs, ys, zs := []float64{0.5, 1.5}, []float64{0.5, 0.5}, []float64{3, 4}
	bare := las.NewPoints(6, 0, las.Classification, 2)
	at := func(p *las.Points, i int) (float64, float64) { return xs[i], ys[i] }
	value := func(p *las.Points, i int) float64 { return zs[i] }
	g, err = Build(ctx, bare, Spec{Resolution: 1, Bin: true, Position: at, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	if g.Width != 2 || g.Height != 1 || g.Max[0] != 3 || g.Max[1] != 4 {
		t.Errorf("frame %+v, max %v", g.Frame, g.Max)
	}
	if _, err := Build(ctx, bare, Spec{Resolution: 1, Position: at}); err == nil {
		t.Error("points without Z or a Value were accepted")
	}
	// Terrain places all three models the same way.
	bare.Classification[0] = 2
	layers, tf, err := Terrain(ctx, bare, Spec{Resolution: 1, Bin: true, Position: at, Value: value}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tf != g.Frame || layers[0].Values[0] != 3 || !math.IsNaN(layers[0].Values[1]) || layers[1].Values[1] != 4 {
		t.Errorf("Terrain: frame %+v, %v", tf, layers)
	}
}

// sameBits reports whether two slices hold the same float64s, NaNs included.
func sameBits(a, b []float64) bool {
	return slices.EqualFunc(a, b, func(x, y float64) bool { return math.Float64bits(x) == math.Float64bits(y) })
}

// A point far from a fixed frame reaches no cell, whatever an int would make of the
// distance: this panicked on amd64, where a huge float converts to the lowest int.
func TestFarAwayPoints(t *testing.T) {
	ctx := context.Background()
	p := points(1, 1, 1)
	p.Scale = [3]float64{1e300, 1e300, 1}
	g, err := Build(ctx, p, Spec{Resolution: 1, Frame: &Frame{Width: 5, Height: 5}})
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range g.Count {
		if n != 0 {
			t.Errorf("cell %d: %d points", i, n)
		}
	}
	p = points(-1000000, 1, 1)
	if _, err := Build(ctx, p, Spec{Resolution: 1, Frame: &Frame{Width: 5, Height: 5}}); err != nil {
		t.Error(err)
	}
}

func TestRefuses(t *testing.T) {
	ctx := context.Background()
	p := points(0, 0, 1)
	if _, err := Build(ctx, p, Spec{}); err == nil {
		t.Error("no resolution was accepted")
	}
	if _, err := Build(ctx, las.NewPoints(6, 0, las.XYZ, 0), Spec{Resolution: 1}); err == nil {
		t.Error("no points and no frame was accepted")
	}
	if _, err := New(Spec{Resolution: 1}); err == nil {
		t.Error("New without a frame was accepted")
	}
	if _, err := Build(ctx, las.NewPoints(6, 0, las.Classification, 1), Spec{Resolution: 1}); err == nil {
		t.Error("points without coordinates were accepted")
	}
	if _, err := Build(ctx, points(0, 0, 1, 1e6, 1e6, 1), Spec{Resolution: 1e-6}); err == nil {
		t.Error("a grid of 10^24 cells was accepted")
	}
}

// One stray point at the origin beside a point at Autzen-like state-plane coordinates,
// gridded at a resolution of 1, makes a frame of 637001 by 851001 cells, 14 TiB of
// every statistic. Go can't recover from failing to allocate that, so New, Build,
// Terrain and NewTerrain refuse it first, with its extent in the error (#44).
func TestOutlierFrame(t *testing.T) {
	ctx := context.Background()
	// The limit must be enforced, and by default, before this test hands the
	// outlier's frame to New: without it, New would try to allocate terabytes.
	if _, err := New(Spec{Resolution: 1, MaxBytes: 1 << 20, Frame: &Frame{Width: 1000, Height: 1000}}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("New made 28 MB of cells under a limit of 1 MiB (%v): not trying 14 TiB", err)
	}
	if err := checkSize(Spec{}, Frame{Width: 637001, Height: 851001}, 4, 0); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("no limit by default (%v): not trying 14 TiB", err)
	}

	p := las.NewPoints(6, 0, las.XYZ|las.Classification, 2)
	p.Scale = [3]float64{0.01, 0.01, 0.01}
	p.X[1], p.Y[1] = 63700000, 85100000 // (637000, 851000); point 0 is (0, 0)
	spec := Spec{Resolution: 1}
	e := NewExtent(spec)
	if err := e.Add(p); err != nil {
		t.Fatal(err)
	}
	f, err := e.Frame()
	if err != nil {
		t.Fatal(err)
	}
	if f != (Frame{Resolution: 1, Width: 637001, Height: 851001}) {
		t.Fatalf("frame %+v", f)
	}
	const where = "grid: over the memory limit: 637001 by 851001 cells of 1 from (0, 0) to (637001, 851001) would take "
	// Every statistic takes 28 bytes a cell; the terrain models 32.
	stats, terrain := where+"13.8 TiB, and the limit is 4.0 GiB", where+"15.8 TiB, and the limit is 4.0 GiB"
	on := spec
	on.Frame = &f
	_, err = New(on)
	wantTooLarge(t, "New", err, stats)
	_, err = NewTerrain(on, nil)
	wantTooLarge(t, "NewTerrain", err, terrain)
	_, err = Build(ctx, p, spec)
	wantTooLarge(t, "Build", err, stats)
	_, _, err = Terrain(ctx, p, spec, nil)
	wantTooLarge(t, "Terrain", err, terrain)
}

func wantTooLarge(t *testing.T, name string, err error, want string) {
	t.Helper()
	if !errors.Is(err, ErrTooLarge) || err.Error() != want {
		t.Errorf("%s: %v, want %s", name, err, want)
	}
}

// MaxBytes counts 4 bytes a cell for Count, 8 for each other statistic, and 8 for the
// centre of each row and column unless the grid bins. A limit of exactly that is
// enough.
func TestMaxBytes(t *testing.T) {
	f := &Frame{Width: 10, Height: 10}
	for _, c := range []struct {
		name    string
		spec    Spec
		terrain bool
		need    int64
	}{
		{"count, binned", Spec{Bin: true, Stats: []Stat{Count}}, false, 400},
		{"count", Spec{Stats: []Stat{Count}}, false, 400 + 160},
		{"every statistic", Spec{}, false, 2800 + 160},
		{"min twice", Spec{Bin: true, Stats: []Stat{Min, Min}}, false, 1200},
		{"terrain, binned", Spec{Bin: true}, true, 3200},
		{"terrain", Spec{}, true, 3200 + 320},
	} {
		for _, limit := range []int64{c.need, c.need - 1} {
			spec := c.spec
			spec.Resolution, spec.Frame, spec.MaxBytes = 1, f, limit
			var err error
			if c.terrain {
				_, err = NewTerrain(spec, nil)
			} else {
				_, err = New(spec)
			}
			if limit == c.need && err != nil {
				t.Errorf("%s: %v", c.name, err)
			} else if limit < c.need && !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s: %d bytes for %d: %v", c.name, limit, c.need, err)
			}
		}
	}
	err := checkSize(Spec{MaxBytes: 1000}, Frame{Resolution: 0.5, OriginX: -2, OriginY: 3, Width: 40, Height: 30}, 4, 0)
	if want := "grid: over the memory limit: 40 by 30 cells of 0.5 from (-2, 3) to (18, 18) would take 4.7 KiB, and the limit is 1000 bytes"; err == nil || err.Error() != want {
		t.Errorf("%v, want %s", err, want)
	}
	// The largest frame Extent makes, without overflowing.
	if err := checkSize(Spec{MaxBytes: math.MaxInt64}, Frame{Width: math.MaxInt32, Height: math.MaxInt32}, 32, 2); !errors.Is(err, ErrTooLarge) {
		t.Errorf("2^62 cells of 32 bytes: %v", err)
	}
	// A Spec's Frame can be larger. In an int64, its cells wrapped around to 1, 0 and -2^63.
	for _, f := range []Frame{{Width: math.MaxInt, Height: math.MaxInt}, {Width: math.MaxInt/2 + 1, Height: 4}, {Width: math.MaxInt/2 + 1, Height: 2}} {
		for _, spec := range []Spec{{Bin: true}, {}, {Bin: true, MaxBytes: math.MaxInt64}} {
			spec.Resolution, spec.Frame = 1, &f
			if _, err := New(spec); !errors.Is(err, ErrTooLarge) {
				t.Errorf("New, %d by %d cells: %v", f.Width, f.Height, err)
			}
			if _, err := NewTerrain(spec, nil); !errors.Is(err, ErrTooLarge) {
				t.Errorf("NewTerrain, %d by %d cells: %v", f.Width, f.Height, err)
			}
		}
	}
}

// TestHugeWKT would overflow the stack in geozarr-go's parser, which can't be recovered
// from.
func TestHugeWKT(t *testing.T) {
	f := Frame{Resolution: 1, Width: 1, Height: 1}
	layers := []Layer{{Name: "dem", Values: []float64{1}}}
	if _, err := Dataset(f, layers, strings.Repeat("A[", 32<<20)); err == nil {
		t.Error("no error")
	}
}

func TestTerrain(t *testing.T) {
	ctx := context.Background()
	p := points(0, 0, 10, 0, 0, 25, 1, 0, 12, 1, 0, 12)
	p.Classification = []uint8{2, 5, 5, 5}
	layers, f, err := Terrain(ctx, p, Spec{Resolution: 1, Bin: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Width != 2 || f.Height != 1 {
		t.Fatalf("frame %+v", f)
	}
	dem, dsm, chm := layers[0].Values, layers[1].Values, layers[2].Values
	if dem[0] != 10 || dsm[0] != 25 || chm[0] != 15 {
		t.Errorf("first cell: dem %v, dsm %v, chm %v", dem[0], dsm[0], chm[0])
	}
	if !math.IsNaN(dem[1]) || dsm[1] != 12 || !math.IsNaN(chm[1]) {
		t.Errorf("second cell, without ground: dem %v, dsm %v, chm %v", dem[1], dsm[1], chm[1])
	}
}

// Points that Keep leaves out are in none of the models, the ground's included.
func TestTerrainKeep(t *testing.T) {
	ctx := context.Background()
	// One cell: ground at 10, a building at 30.
	p := points(0, 0, 10, 0, 0, 30)
	p.Classification = []uint8{2, 6}
	classes := func(cs ...uint8) func(*las.Points, int) bool {
		return func(p *las.Points, i int) bool { return slices.Contains(cs, p.Classification[i]) }
	}
	nan := math.NaN()
	for _, c := range []struct {
		name          string
		keep, ground  func(*las.Points, int) bool
		dem, dsm, chm float64
	}{
		{name: "everything", dem: 10, dsm: 30, chm: 20},
		{name: "ground and buildings", keep: classes(2, 6), dem: 10, dsm: 30, chm: 20},
		{name: "buildings, no ground", keep: classes(6), dem: nan, dsm: 30, chm: nan},
		{name: "buildings as ground", keep: classes(6), ground: classes(6), dem: 30, dsm: 30, chm: 0},
		{name: "the ground alone", keep: classes(2), dem: 10, dsm: 10, chm: 0},
	} {
		layers, _, err := Terrain(ctx, p, Spec{Resolution: 1, Bin: true, Keep: c.keep}, c.ground)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		for i, want := range []float64{c.dem, c.dsm, c.chm} {
			got := layers[i].Values[0]
			if got != want && !(math.IsNaN(got) && math.IsNaN(want)) {
				t.Errorf("%s: %s %v, want %v", c.name, layers[i].Name, got, want)
			}
		}
	}
}

// Points given in batches, to an Extent and then to a grid on its frame, make the grid
// that Build and Terrain make of them all at once, to the last bit.
func TestBatches(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(7, 8))
	all := las.NewPoints(6, 0, las.XYZ|las.Classification, 5000)
	all.Scale = [3]float64{0.01, 0.01, 0.01}
	all.Offset = [3]float64{500000, 4000000, 0}
	for i := range all.Len() {
		all.X[i], all.Y[i], all.Z[i] = int32(rng.IntN(5000)), int32(rng.IntN(3000)), int32(rng.IntN(10000))
		all.Classification[i] = uint8(rng.IntN(7))
	}
	var batches []*las.Points
	for at := 0; at < all.Len(); {
		n := min(1+rng.IntN(700), all.Len()-at)
		b := las.NewPoints(6, 0, all.Fields, 0)
		b.Scale, b.Offset = all.Scale, all.Offset
		for i := at; i < at+n; i++ {
			b.X, b.Y, b.Z = append(b.X, all.X[i]), append(b.Y, all.Y[i]), append(b.Z, all.Z[i])
			b.Classification = append(b.Classification, all.Classification[i])
		}
		b.Resize(n)
		batches = append(batches, b)
		at += n
	}
	keep := func(p *las.Points, i int) bool { return p.Classification[i] != 6 }
	for _, spec := range []Spec{{Resolution: 1}, {Resolution: 0.7, Bin: true}, {Resolution: 2, Radius: 3.3, Keep: keep}} {
		e := NewExtent(spec)
		for _, b := range batches {
			if err := e.Add(b); err != nil {
				t.Fatal(err)
			}
		}
		f, err := e.Frame()
		if err != nil {
			t.Fatal(err)
		}
		want, err := Build(ctx, all, spec)
		if err != nil {
			t.Fatal(err)
		}
		if f != want.Frame {
			t.Errorf("%+v: frame %+v, Build's %+v", spec, f, want.Frame)
		}
		on := spec
		on.Frame = &f
		g, err := New(on)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range batches {
			if err := g.Add(ctx, b); err != nil {
				t.Fatal(err)
			}
		}
		g.Finish()
		if !slices.Equal(g.Count, want.Count) || !sameBits(g.Min, want.Min) || !sameBits(g.Max, want.Max) || !sameBits(g.Mean, want.Mean) {
			t.Errorf("%+v: the grid differs from Build's", spec)
		}

		wantLayers, wantFrame, err := Terrain(ctx, all, spec, nil)
		if err != nil {
			t.Fatal(err)
		}
		m, err := NewTerrain(on, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range batches {
			if err := m.Add(ctx, b); err != nil {
				t.Fatal(err)
			}
		}
		if m.Frame() != wantFrame {
			t.Errorf("%+v: terrain frame %+v, Terrain's %+v", spec, m.Frame(), wantFrame)
		}
		for i, l := range m.Layers() {
			if l.Name != wantLayers[i].Name || !sameBits(l.Values, wantLayers[i].Values) {
				t.Errorf("%+v: %s differs from Terrain's", spec, l.Name)
			}
		}
	}
	if _, err := NewExtent(Spec{Resolution: 1}).Frame(); err == nil {
		t.Error("an extent of no points made a frame")
	}
	if _, err := NewTerrain(Spec{Resolution: 1}, nil); err == nil {
		t.Error("NewTerrain without a frame was accepted")
	}
	m, err := NewTerrain(Spec{Resolution: 1, Frame: &Frame{Width: 1, Height: 1}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Add(ctx, las.NewPoints(6, 0, las.XYZ, 1)); err == nil {
		t.Error("points without classes were taken for terrain")
	}
}

func TestWriteZarr(t *testing.T) {
	ctx := context.Background()
	p := points(0, 0, 1, 1, 1, 2)
	g, err := Build(ctx, p, Spec{Resolution: 1, Bin: true})
	if err != nil {
		t.Fatal(err)
	}
	store := zarr.NewMemoryStore()
	const wkt = `GEOGCS["WGS 84",DATUM["WGS_1984",SPHEROID["WGS 84",6378137,298.257223563]],PRIMEM["Greenwich",0],UNIT["degree",0.0174532925199433]]`
	if err := Write(ctx, store, "", g.Frame, g.Layers(), wkt); err != nil {
		t.Fatal(err)
	}
	keys, err := store.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) == 0 {
		t.Error("nothing was written")
	}
	if err := Write(ctx, zarr.NewMemoryStore(), "", g.Frame, g.Layers(), "not wkt"); err == nil {
		t.Error("bad WKT was accepted")
	}
}
