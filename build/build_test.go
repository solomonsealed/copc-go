package build_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/build"
	"github.com/solomonsealed/copc-go/las"
)

// lasFile returns a LAS file of random points on a surface.
func lasFile(t testing.TB, n int, format uint8, seed uint64, wkt string) []byte {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 1))
	p := las.NewPoints(format, 0, las.All, n)
	p.Scale, p.Offset = [3]float64{0.01, 0.01, 0.01}, [3]float64{100, 200, 0}
	for i := range n {
		p.X[i] = int32(rng.IntN(100000))
		p.Y[i] = int32(rng.IntN(100000))
		p.Z[i] = int32(rng.IntN(500))
		if p.GPSTime != nil {
			p.GPSTime[i] = float64(i)
		}
		p.Intensity[i] = uint16(rng.IntN(65536))
		p.ReturnNumber[i], p.NumberOfReturns[i] = 1, 1
		p.Classification[i] = uint8(rng.IntN(32))
	}
	return writeLAS(t, p, wkt)
}

// writeLAS returns a LAS 1.4 file of some points, with their scale and offset. vlrs
// follow the WKT record.
func writeLAS(t testing.TB, p *las.Points, wkt string, vlrs ...las.VLR) []byte {
	t.Helper()
	h := &las.Header{VersionMajor: 1, VersionMinor: 4, Format: p.Format, RecordLength: uint16(las.MinRecordLength(p.Format) + p.ExtraSize), Scale: p.Scale, Offset: p.Offset, GlobalEncoding: las.EncodingWKT}
	out := &las.MemoryOutput{}
	vlrs = append([]las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: append([]byte(wkt), 0)}}, vlrs...)
	w, err := las.NewWriter(out, h, vlrs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WritePoints(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Data
}

func TestRunSmall(t *testing.T) {
	ctx := context.Background()
	store := zarr.NewMemoryStore()
	if err := store.Set(ctx, "a.las", lasFile(t, 5000, 7, 1, "WKT")); err != nil {
		t.Fatal(err)
	}
	temp := zarr.NewMemoryStore()
	out := &las.MemoryOutput{}
	err := build.Run(ctx, build.Options{Inputs: []copc.Input{{Store: store, Key: "a.las"}}, Temp: temp, LeafPoints: 500}, out)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, "a.copc.laz", out.Data); err != nil {
		t.Fatal(err)
	}
	f, err := copc.Open(ctx, store, "a.copc.laz", nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.CRS() != "WKT" || f.Header().PointCount != 5000 {
		t.Errorf("crs %q, %d points", f.CRS(), f.Header().PointCount)
	}
	p, err := f.Query(ctx, copc.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Len() != 5000 {
		t.Errorf("read %d points", p.Len())
	}
	if keys, _ := temp.List(ctx, ""); len(keys) != 0 {
		t.Errorf("temporary keys left: %v", keys)
	}
}

// The output describes extra bytes as the input does. Each value of a pair or a triple has
// a no-data value, limits, a scale and an offset of its own.
func TestExtraByteTuples(t *testing.T) {
	ctx := context.Background()
	var record []byte
	for _, d := range []struct {
		name   string
		typ    byte
		values int
	}{{"normal", 24, 3}, {"beam", 19, 2}, {"range", 3, 1}} { // int16, float32, uint16
		r := make([]byte, 192)
		r[2], r[3] = d.typ, 31 // every option
		copy(r[4:], d.name)
		for i := range 15 {
			if i%3 < d.values {
				binary.LittleEndian.PutUint64(r[40+8*i:], math.Float64bits(float64(i+1)/8))
			}
		}
		record = append(record, r...)
	}
	p := las.NewPoints(6, 3*2+2*4+2, las.All, 100)
	p.Scale = [3]float64{0.01, 0.01, 0.01}
	for i := range p.Len() {
		p.X[i] = int32(i)
	}
	store := zarr.NewMemoryStore()
	in := writeLAS(t, p, "WKT", las.VLR{UserID: las.SpecUserID, RecordID: las.ExtraBytesRecordID, Data: record})
	if err := store.Set(ctx, "in.las", in); err != nil {
		t.Fatal(err)
	}
	var out las.MemoryOutput
	if err := build.Run(ctx, build.Options{Inputs: []copc.Input{{Store: store, Key: "in.las"}}}, &out); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, "out.copc.laz", out.Data); err != nil {
		t.Fatal(err)
	}
	f, err := copc.Open(ctx, store, "out.copc.laz", nil)
	if err != nil {
		t.Fatal(err)
	}
	vlrs := f.VLRs()
	i := slices.IndexFunc(vlrs, func(v las.VLR) bool { return v.Is(las.SpecUserID, las.ExtraBytesRecordID) })
	if i < 0 {
		t.Fatal("the output doesn't describe its extra bytes")
	}
	if !bytes.Equal(vlrs[i].Data, record) {
		t.Errorf("the description\n%v became\n%v", record, vlrs[i].Data)
	}
}

// The points of a node are in order of GPS time, those without one (NaN) first. A NaN is
// neither before nor after another time, and used to leave the others out of order.
func TestOrderOfGPSTimes(t *testing.T) {
	ctx := context.Background()
	const n = 5000
	rng := rand.New(rand.NewPCG(57, 0))
	p := las.NewPoints(6, 0, las.All, n)
	p.Scale = [3]float64{0.01, 0.01, 0.01}
	for i := range n {
		p.X[i], p.Y[i], p.Z[i] = rng.Int32N(100000), rng.Int32N(100000), rng.Int32N(500)
		p.GPSTime[i] = float64(rng.IntN(300)) // many are equal
		if rng.IntN(20) == 0 {
			p.GPSTime[i] = math.NaN()
		}
	}
	store := zarr.NewMemoryStore()
	if err := store.Set(ctx, "a.las", writeLAS(t, p, "WKT")); err != nil {
		t.Fatal(err)
	}
	out := &las.MemoryOutput{}
	if err := build.Run(ctx, build.Options{Inputs: []copc.Input{{Store: store, Key: "a.las"}}, LeafPoints: 500}, out); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, "a.copc.laz", out.Data); err != nil {
		t.Fatal(err)
	}
	r, err := copc.OpenLAZ(ctx, store, "a.copc.laz", nil)
	if err != nil {
		t.Fatal(err)
	}
	nodes, points := 0, 0
	for p, err := range r.Chunks(ctx, las.GPSTime) {
		if err != nil {
			t.Fatal(err)
		}
		if !slices.IsSortedFunc(p.GPSTime, cmp.Compare[float64]) {
			t.Errorf("node %d of %d points is not in order", nodes, p.Len())
		}
		nodes, points = nodes+1, points+p.Len()
	}
	if nodes < 5 || points != n {
		t.Errorf("%d nodes with %d points", nodes, points)
	}
}

// gpsFile returns lasFile's points, with adjusted standard GPS time if std is set
// and GPS week time if not.
func gpsFile(t testing.TB, n int, format uint8, seed uint64, std bool) []byte {
	t.Helper()
	data := lasFile(t, n, format, seed, "WKT")
	if std {
		h, _, err := las.ParseHeader(data)
		if err != nil {
			t.Fatal(err)
		}
		h.GlobalEncoding |= las.EncodingGPSStandard
		copy(data, h.Marshal())
	}
	return data
}

// Inputs must agree on what their GPS times mean, whatever their order, and the
// output says it too. Inputs without points or without times have no say.
func TestGPSTimeKinds(t *testing.T) {
	ctx := context.Background()
	store := zarr.NewMemoryStore()
	for key, data := range map[string][]byte{
		"week.las":        gpsFile(t, 2, 7, 1, false),
		"week2.las":       gpsFile(t, 2, 6, 2, false),
		"std.las":         gpsFile(t, 2, 7, 3, true),
		"std2.las":        gpsFile(t, 2, 6, 4, true),
		"empty-std.las":   gpsFile(t, 0, 7, 5, true),
		"untimed-std.las": gpsFile(t, 2, 2, 6, true),
	} {
		if err := store.Set(ctx, key, data); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		inputs []string
		mixed  bool
		std    bool      // the output's kind of time
		times  []float64 // the output's times, sorted
	}{
		{inputs: []string{"week.las", "std.las"}, mixed: true},
		{inputs: []string{"std.las", "week.las"}, mixed: true},
		{inputs: []string{"untimed-std.las", "std.las", "week.las"}, mixed: true},
		{inputs: []string{"week.las", "week2.las"}, times: []float64{0, 0, 1, 1}},
		{inputs: []string{"std.las", "std2.las"}, std: true, times: []float64{0, 0, 1, 1}},
		{inputs: []string{"empty-std.las", "week.las"}, times: []float64{0, 1}},
		{inputs: []string{"untimed-std.las", "week.las"}, times: []float64{0, 0, 0, 1}},
		// No input has times: the first one's kind stays, over times of 0.
		{inputs: []string{"untimed-std.las"}, std: true, times: []float64{0, 0}},
	} {
		name := strings.Join(c.inputs, "+")
		var inputs []copc.Input
		for _, key := range c.inputs {
			inputs = append(inputs, copc.Input{Store: store, Key: key})
		}
		var out las.MemoryOutput
		err := build.Run(ctx, build.Options{Inputs: inputs, Concurrency: 1}, &out)
		if c.mixed {
			if !errors.Is(err, build.ErrMixedGPSTime) || !strings.Contains(err.Error(), "std.las has adjusted") || !strings.Contains(err.Error(), "week.las has GPS week") {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err := store.Set(ctx, name+".copc.laz", out.Data); err != nil {
			t.Fatal(err)
		}
		f, err := copc.Open(ctx, store, name+".copc.laz", nil)
		if err != nil {
			t.Fatal(err)
		}
		if std := f.Header().GlobalEncoding&las.EncodingGPSStandard != 0; std != c.std {
			t.Errorf("%s: adjusted standard time %v, want %v", name, std, c.std)
		}
		p, err := f.Query(ctx, copc.Query{Fields: las.GPSTime})
		if err != nil {
			t.Fatal(err)
		}
		times := slices.Sorted(slices.Values(p.GPSTime))
		if !slices.Equal(times, c.times) {
			t.Errorf("%s: times %v, want %v", name, times, c.times)
		}
	}
}

// A file doesn't depend on how many buckets are built at once, and so not on the
// machine: buckets are sized from MaxMemory alone. Small memory makes many.
func TestSameFileAnyConcurrency(t *testing.T) {
	ctx := context.Background()
	store := zarr.NewMemoryStore()
	if err := store.Set(ctx, "a.las", lasFile(t, 20000, 7, 7, "WKT")); err != nil {
		t.Fatal(err)
	}
	var first []byte
	for _, n := range []int{1, 2, 4, 8} {
		var levels []string
		opts := build.Options{Inputs: []copc.Input{{Store: store, Key: "a.las"}}, MaxMemory: 1 << 20, Concurrency: n,
			Log: func(format string, args ...any) { levels = append(levels, fmt.Sprintf(format, args...)) }}
		var out las.MemoryOutput
		if err := build.Run(ctx, opts, &out); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(levels, func(s string) bool { return strings.HasPrefix(s, "buckets at level ") && s != "buckets at level 0" }) {
			t.Fatalf("%d at once, no buckets: %q", n, levels)
		}
		if first == nil {
			first = out.Data
		} else if !bytes.Equal(out.Data, first) {
			t.Errorf("%d buckets at once give another file than one does", n)
		}
	}
}

// Builds sharing a temporary store don't step on each other's keys.
func TestSharedTemp(t *testing.T) {
	ctx := context.Background()
	store := zarr.NewMemoryStore()
	if err := store.Set(ctx, "a.las", lasFile(t, 20000, 7, 2, "WKT")); err != nil {
		t.Fatal(err)
	}
	temp := zarr.NewMemoryStore()
	opts := build.Options{Inputs: []copc.Input{{Store: store, Key: "a.las"}}, Temp: temp, MaxMemory: 1 << 18, Concurrency: 1, LeafPoints: 500}
	var alone las.MemoryOutput
	if err := build.Run(ctx, opts, &alone); err != nil {
		t.Fatal(err)
	}
	outs := make([]las.MemoryOutput, 4)
	errs := make(chan error, len(outs))
	for i := range outs {
		go func() { errs <- build.Run(ctx, opts, &outs[i]) }()
	}
	for range outs {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for i := range outs {
		if string(outs[i].Data) != string(alone.Data) {
			t.Errorf("build %d differs from one that ran alone", i)
		}
	}
	if keys, _ := temp.List(ctx, ""); len(keys) != 0 {
		t.Errorf("temporary keys left: %v", keys)
	}
}

// failingTemp fails after a number of writes, for the cleanup after a failure.
type failingTemp struct {
	*zarr.MemoryStore
	left int
	mu   sync.Mutex
}

func (f *failingTemp) Set(ctx context.Context, key string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.left--; f.left < 0 {
		return errors.New("the disk is full")
	}
	return f.MemoryStore.Set(ctx, key, value)
}

func TestFailureCleansUp(t *testing.T) {
	ctx := context.Background()
	store := zarr.NewMemoryStore()
	if err := store.Set(ctx, "a.las", lasFile(t, 20000, 7, 3, "WKT")); err != nil {
		t.Fatal(err)
	}
	temp := &failingTemp{MemoryStore: zarr.NewMemoryStore(), left: 3}
	var out las.MemoryOutput
	err := build.Run(ctx, build.Options{Inputs: []copc.Input{{Store: store, Key: "a.las"}}, Temp: temp, MaxMemory: 1 << 18, Concurrency: 2}, &out)
	if err == nil || !strings.Contains(err.Error(), "disk is full") {
		t.Fatalf("the build said %v", err)
	}
	if keys, _ := temp.List(ctx, ""); len(keys) != 0 {
		t.Errorf("temporary keys left after a failure: %v", keys)
	}
}

// countReads counts the reads of a store.
type countReads struct {
	zarr.Store
	n atomic.Int64
}

func (s *countReads) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.n.Add(1)
	return s.Store.Get(ctx, key, r)
}

// watchedTemp calls a function before each write.
type watchedTemp struct {
	zarr.WritableStore
	before func() error
}

func (s watchedTemp) Set(ctx context.Context, key string, value []byte) error {
	if err := s.before(); err != nil {
		return err
	}
	return s.WritableStore.Set(ctx, key, value)
}

// A build with a directory for its temporary store leaves nothing there however it ends,
// not even the directories of its keys, and touches nothing else. When its context ends, it
// stops reading, though neither store here looks at the context.
func TestLocalTemp(t *testing.T) {
	memory := zarr.NewMemoryStore()
	if err := memory.Set(t.Context(), "a.las", lasFile(t, 300_000, 6, 4, "WKT")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "copc-build-other", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	list := func() (paths []string) {
		t.Helper()
		err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			paths = append(paths, path)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	before := list()
	full := errors.New("the disk is full")
	for _, want := range []error{nil, full, context.Canceled} {
		ctx, cancel := context.WithCancel(t.Context())
		in := &countReads{Store: memory}
		var writes, reads int64
		temp := watchedTemp{zarr.NewLocalStore(dir), func() error {
			if writes++; writes != 5 {
				return nil
			}
			reads = in.n.Load()
			if want == context.Canceled {
				cancel()
				return nil
			}
			return want
		}}
		err := build.Run(ctx, build.Options{Inputs: []copc.Input{{Store: in, Key: "a.las"}}, Temp: temp, MaxMemory: 4 << 20, Concurrency: 1}, &las.MemoryOutput{})
		cancel()
		if !errors.Is(err, want) || writes < 5 {
			t.Errorf("a build that should end with %v: %v, after %d writes", want, err, writes)
		}
		if n := in.n.Load() - reads; want == context.Canceled && n > 1 {
			t.Errorf("a cancelled build went on to read the input %d times", n)
		}
		if after := list(); !slices.Equal(after, before) {
			t.Errorf("a build that ended with %v left %d files and directories more than before", err, len(after)-len(before))
		}
	}
}

// A pile of identical points can't be divided: past MaxMemory, that is an error, not a
// load of all of them into memory.
func TestIdenticalPoints(t *testing.T) {
	for _, scale := range []float64{0.01, -0.01} {
		t.Run(fmt.Sprintf("scale=%v", scale), func(t *testing.T) {
			ctx := context.Background()
			p := las.NewPoints(6, 0, las.All, 5000)
			p.Scale = [3]float64{scale, scale, scale}
			store := zarr.NewMemoryStore()
			if err := store.Set(ctx, "same.las", writeLAS(t, p, "WKT")); err != nil {
				t.Fatal(err)
			}
			opts := build.Options{Inputs: []copc.Input{{Store: store, Key: "same.las"}}, Concurrency: 1}
			opts.MaxMemory = 1 << 16
			var small las.MemoryOutput
			if err := build.Run(ctx, opts, &small); err == nil {
				t.Error("5000 identical points in 64 KiB were accepted")
			}
			opts.MaxMemory = 1 << 20
			var fine las.MemoryOutput
			if err := build.Run(ctx, opts, &fine); err != nil {
				t.Fatal(err)
			}
			if err := store.Set(ctx, "same.copc.laz", fine.Data); err != nil {
				t.Fatal(err)
			}
			f, err := copc.Open(ctx, store, "same.copc.laz", nil)
			if err != nil {
				t.Fatal(err)
			}
			all, err := f.Query(ctx, copc.Query{})
			if err != nil {
				t.Fatal(err)
			}
			if all.Len() != 5000 {
				t.Errorf("%d points", all.Len())
			}
			if rep, err := f.Validate(ctx, true); err != nil || len(rep.Errors) > 0 {
				t.Errorf("%v, %+v", err, rep)
			}
			// No level is finer than a raw unit, whatever the scale's sign.
			spacing := f.Info().Spacing
			err = f.Walk(ctx, func(e copc.Entry) error {
				if e.Key.Level > 0 && spacing/math.Pow(2, float64(e.Key.Level-1)) <= math.Abs(scale) {
					t.Errorf("node %v is below the level of a raw unit", e.Key)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
