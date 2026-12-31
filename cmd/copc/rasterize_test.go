package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/grid"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// rasterizeAtOnce grids as rasterize did before it streamed: every point in memory,
// then Build or Terrain.
func rasterizeAtOnce(t *testing.T, input, output string, spec grid.Spec, terrain bool, q *copc.Query) {
	t.Helper()
	ctx := context.Background()
	st := zarr.NewLocalStoreReadOnly(filepath.Dir(input))
	key := filepath.Base(input)
	fields := las.XYZ | las.Classification
	var p *las.Points
	var crs string
	if q != nil {
		f, err := copc.Open(ctx, st, key, nil)
		if err != nil {
			t.Fatal(err)
		}
		q.Fields = fields
		if p, err = f.Query(ctx, *q); err != nil {
			t.Fatal(err)
		}
		crs = f.CRS()
	} else {
		r, err := copc.OpenLAZ(ctx, st, key, nil)
		if err != nil {
			t.Fatal(err)
		}
		if p, err = r.ReadAll(ctx, fields); err != nil {
			t.Fatal(err)
		}
		crs = r.CRS()
	}
	var layers []grid.Layer
	var frame grid.Frame
	var err error
	if terrain {
		layers, frame, err = grid.Terrain(ctx, p, spec, nil)
	} else {
		var g *grid.Grid
		if g, err = grid.Build(ctx, p, spec); err == nil {
			layers, frame = g.Layers(), g.Frame
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := writeGrid(ctx, output, "", frame, layers, crs); err != nil {
		t.Fatal(err)
	}
}

// sameTree fails a test if two directories don't hold the same files.
func sameTree(t *testing.T, a, b string) {
	t.Helper()
	files := 0
	err := filepath.WalkDir(a, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(a, path)
		x, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		y, err := os.ReadFile(filepath.Join(b, rel))
		if err != nil {
			return err
		}
		if !bytes.Equal(x, y) {
			t.Errorf("%s differs", rel)
		}
		files++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 {
		t.Fatalf("no files in %s", a)
	}
}

// writeLAZ writes points as LAZ, in chunks of chunkSize points.
func writeLAZ(tb testing.TB, path string, h *las.Header, vlrs []las.VLR, p *las.Points, chunkSize uint32) {
	tb.Helper()
	out := &las.MemoryOutput{}
	w, err := laz.NewWriter(out, h, vlrs, &laz.WriterOptions{ChunkSize: chunkSize})
	if err != nil {
		tb.Fatal(err)
	}
	for at := 0; at < p.Len(); at += 100000 {
		end := min(at+100000, p.Len())
		records, err := p.Pack(nil, at, end)
		if err != nil {
			tb.Fatal(err)
		}
		if err := w.WriteRecords(records, end-at); err != nil {
			tb.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, out.Data, 0o644); err != nil {
		tb.Fatal(err)
	}
}

// rasterize streams points into grids, a batch at a time, and makes the same grids as
// it did from every point at once.
func TestRasterizeInBatches(t *testing.T) {
	ctx := context.Background()
	// One thread reads four chunks or nodes at a time, so each input comes in batches.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	dir := t.TempDir()
	r, err := copc.OpenLAZ(ctx, zarr.NewLocalStoreReadOnly(filepath.Dir(corpusFile("x"))), "terrain_pf7.las", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.ReadAll(ctx, las.All)
	if err != nil {
		t.Fatal(err)
	}
	h := *r.Header()
	chunked := filepath.Join(dir, "chunked.laz")
	writeLAZ(t, chunked, &h, r.VLRs(), p, 3000)
	copcFile, err := filepath.Abs(corpusFile("terrain_pf7.copc.laz"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := copc.Open(ctx, zarr.NewLocalStoreReadOnly(filepath.Dir(copcFile)), filepath.Base(copcFile), nil)
	if err != nil {
		t.Fatal(err)
	}
	if nodes, err := f.Nodes(ctx, copc.Query{}); err != nil || len(nodes) < 5 {
		t.Fatalf("%d nodes: %v", len(nodes), err)
	}
	keep := func(p *las.Points, i int) bool { c := p.Classification[i]; return c == 2 || c == 5 }
	for i, c := range []struct {
		input   string
		args    []string
		spec    grid.Spec
		terrain bool
		query   *copc.Query
	}{
		{chunked, nil, grid.Spec{Resolution: 5}, false, nil},
		{chunked, []string{"-resolution", "3.7", "-terrain"}, grid.Spec{Resolution: 3.7}, true, nil},
		{chunked, []string{"-bin", "-classes", "2,5", "-stats", "max,mean"}, grid.Spec{Resolution: 5, Bin: true, Keep: keep, Stats: []grid.Stat{grid.Max, grid.Mean}}, false, nil},
		{copcFile, nil, grid.Spec{Resolution: 5}, false, &copc.Query{}},
		{copcFile, []string{"-bounds", "2020,4030,2150,4170", "-query-resolution", "2", "-radius", "6"}, grid.Spec{Resolution: 5, Radius: 6}, false,
			&copc.Query{Bounds: las.Bounds{MinX: 2020, MinY: 4030, MaxX: 2150, MaxY: 4170, MinZ: -1e300, MaxZ: 1e300}, Resolution: 2}},
		{copcFile, []string{"-terrain", "-classes", "2,5"}, grid.Spec{Resolution: 5, Keep: keep}, true, &copc.Query{}},
	} {
		got, want := filepath.Join(dir, fmt.Sprintf("got%d.zarr", i)), filepath.Join(dir, fmt.Sprintf("want%d.zarr", i))
		args := append([]string{"-resolution", "5"}, c.args...)
		if err := runRasterize(ctx, append(args, c.input, got)); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		rasterizeAtOnce(t, c.input, want, c.spec, c.terrain, c.query)
		sameTree(t, got, want)
		sameTree(t, want, got)
	}
}

// A grid gets its points' coordinate reference system from an EVLR as from a VLR.
func TestRasterizeWKTInEVLR(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := copc.OpenLAZ(ctx, zarr.NewLocalStoreReadOnly(filepath.Dir(corpusFile("x"))), "terrain_pf7.las", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.ReadAll(ctx, las.All)
	if err != nil {
		t.Fatal(err)
	}
	record := []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: append([]byte(r.CRS()), 0)}}
	for name, records := range map[string][2][]las.VLR{"vlr": {record, nil}, "evlr": {nil, record}} {
		var file las.MemoryOutput
		w, err := las.NewWriter(&file, r.Header(), records[0], records[1])
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WritePoints(p); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		in := filepath.Join(dir, name+".las")
		if err := os.WriteFile(in, file.Data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runRasterize(ctx, []string{"-resolution", "5", in, filepath.Join(dir, name+".zarr")}); err != nil {
			t.Fatal(err)
		}
	}
	meta, err := os.ReadFile(filepath.Join(dir, "vlr.zarr", "spatial_ref", "zarr.json"))
	if err != nil || !bytes.Contains(meta, []byte("crs_wkt")) {
		t.Fatalf("the grid of a file with its WKT in a VLR has no crs_wkt: %v", err)
	}
	sameTree(t, filepath.Join(dir, "vlr.zarr"), filepath.Join(dir, "evlr.zarr"))
}

// One stray point at the origin beside the rest makes a frame of terabytes, which
// rasterize refuses before allocating, with the frame's extent and how to get past it
// in the error (#44).
func TestRasterizeOutlier(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// -max-bytes must be enforced before this test tries the outlier's frame: without
	// it, rasterize would try to allocate terabytes, which Go can't recover from.
	err := runRasterize(ctx, []string{"-resolution", "5", "-max-bytes", "1000", corpusFile("terrain_pf7.las"), filepath.Join(dir, "small.zarr")})
	if !errors.Is(err, grid.ErrTooLarge) {
		t.Fatalf("-max-bytes 1000: %v: not trying terabytes", err)
	}
	h := &las.Header{
		VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: uint16(las.MinRecordLength(6)),
		Scale: [3]float64{0.01, 0.01, 0.01}, GlobalEncoding: las.EncodingWKT,
	}
	p := las.NewPoints(6, 0, las.All, 2)
	p.Scale = h.Scale
	p.X[1], p.Y[1] = 63700000, 85100000 // (637000, 851000); point 0 is (0, 0)
	p.Classification[0], p.Classification[1] = 2, 2
	for i := range 2 {
		p.ReturnNumber[i], p.NumberOfReturns[i] = 1, 1
	}
	in := filepath.Join(dir, "outlier.laz")
	writeLAZ(t, in, h, nil, p, 0)
	const where = "grid: over the memory limit: 637001 by 851001 cells of 1 from (0, 0) to (637001, 851001) would take "
	const hint = ", and the limit is 4.0 GiB: raise -max-bytes or -resolution, or leave out distant points with -classes or, for COPC, -bounds"
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, where + "13.8 TiB" + hint},
		{[]string{"-terrain"}, where + "15.8 TiB" + hint},
	} {
		out := filepath.Join(dir, "out.zarr")
		err := runRasterize(ctx, append(append([]string{"-resolution", "1"}, c.args...), in, out))
		if !errors.Is(err, grid.ErrTooLarge) || err.Error() != c.want {
			t.Errorf("%v: %v, want %s", c.args, err, c.want)
		}
		if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%v: the output: %v", c.args, err)
		}
	}
}

// BenchmarkRasterize measures the peak resident memory of rasterize -terrain on Linux,
// in a process of its own with four threads, on a grid of a fixed size, 500 by 500
// cells, as the points grow; and over HTTP, what it reads. The COPC files come from
// translate.
//
//	go test -run '^$' -bench Rasterize -benchtime 1x ./cmd/copc
func BenchmarkRasterize(b *testing.B) {
	dir := b.TempDir()
	for _, n := range []int{500_000, 2_000_000, 8_000_000} {
		rng := rand.New(rand.NewPCG(uint64(n), 1))
		p := las.NewPoints(6, 0, las.All, n)
		p.Scale = [3]float64{0.01, 0.01, 0.01}
		for i := range n {
			// Terrain: a surface of hills 20 m high, give or take 2 m.
			x, y := rng.Float64()*500, rng.Float64()*500
			z := 50 + 10*math.Sin(x/40)*math.Cos(y/60) + 2*rng.Float64()
			p.X[i], p.Y[i], p.Z[i] = int32(x*100), int32(y*100), int32(z*100)
			p.Classification[i] = uint8(1 + rng.IntN(5))
			p.ReturnNumber[i], p.NumberOfReturns[i] = 1, 1
		}
		h := &las.Header{
			VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: uint16(las.MinRecordLength(6)),
			Scale: p.Scale, GlobalEncoding: las.EncodingWKT, Software: "benchmark",
		}
		vlrs := []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("LOCAL_CS[\"benchmark\"]\x00")}}
		lazPath := filepath.Join(dir, fmt.Sprintf("%d.laz", n))
		writeLAZ(b, lazPath, h, vlrs, p, 0)
		p = nil
		copcPath := filepath.Join(dir, fmt.Sprintf("%d.copc.laz", n))
		if err := runTranslate(context.Background(), []string{"-temp", b.TempDir(), lazPath, copcPath}); err != nil {
			b.Fatal(err)
		}
		for _, input := range []string{lazPath, copcPath} {
			b.Run(fmt.Sprintf("%s/terrain", filepath.Base(input)), func(b *testing.B) {
				var peak int64
				var cpu time.Duration
				for range b.N {
					rss, used := rasterizeAlone(b, "-terrain", input, filepath.Join(b.TempDir(), "out.zarr"))
					peak, cpu = max(peak, rss), cpu+used
				}
				if peak > 0 {
					b.ReportMetric(float64(peak)/(1<<20), "peak-RSS-MiB")
				}
				b.ReportMetric(cpu.Seconds()/float64(b.N), "cpu-s/op")
			})
		}
		if n != 2_000_000 {
			continue
		}
		var requests, read atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			data, err := os.ReadFile(filepath.Join(dir, filepath.Base(r.URL.Path)))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			cw := &countingWriter{ResponseWriter: w, n: &read}
			http.ServeContent(cw, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
		}))
		for _, input := range []string{lazPath, copcPath} {
			b.Run(fmt.Sprintf("%s/http", filepath.Base(input)), func(b *testing.B) {
				size, err := os.Stat(input)
				if err != nil {
					b.Fatal(err)
				}
				requests.Store(0)
				read.Store(0)
				for range b.N {
					rasterizeAlone(b, "-terrain", srv.URL+"/"+filepath.Base(input), filepath.Join(b.TempDir(), "out.zarr"))
				}
				b.ReportMetric(float64(requests.Load())/float64(b.N), "requests/op")
				b.ReportMetric(float64(read.Load())/float64(b.N)/float64(size.Size()), "file-reads/op")
			})
		}
		srv.Close()
	}
}

// TestMain runs the command when a test asks for it, or rasterize alone when
// BenchmarkRasterize does, and then prints the process's peak resident memory where Linux
// says it.
func TestMain(m *testing.M) {
	if args := os.Getenv("COPC_ARGS"); args != "" {
		os.Args = append([]string{"copc"}, strings.Split(args, "\n")...)
		main()
		os.Exit(0)
	}
	if args := os.Getenv("COPC_RASTERIZE_ARGS"); args != "" {
		if err := runRasterize(context.Background(), strings.Split(args, "\n")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		// VmHWM is this program's own: rusage's Maxrss would count the parent's too,
		// whose memory a child shares until it starts.
		status, _ := os.ReadFile("/proc/self/status")
		for line := range strings.Lines(string(status)) {
			if kb, ok := strings.CutPrefix(line, "VmHWM:"); ok {
				fmt.Println("peak", strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(kb), "kB")))
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// rasterizeAlone runs rasterize in a process of its own with four threads, and returns
// its peak resident memory in bytes, or -1 where the system doesn't say, and the CPU
// time it used.
func rasterizeAlone(b *testing.B, args ...string) (int64, time.Duration) {
	b.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "COPC_RASTERIZE_ARGS="+strings.Join(args, "\n"), "GOMAXPROCS=4")
	out, err := cmd.CombinedOutput()
	if err != nil {
		b.Fatalf("rasterize %v: %v\n%s", args, err, out)
	}
	cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	for line := range strings.Lines(string(out)) {
		if kb, ok := strings.CutPrefix(strings.TrimSpace(line), "peak "); ok {
			if n, err := strconv.ParseInt(kb, 10, 64); err == nil {
				return n << 10, cpu
			}
		}
	}
	return -1, cpu
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n.Add(int64(len(p)))
	return w.ResponseWriter.Write(p)
}
