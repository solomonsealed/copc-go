package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/solomonsealed/geozarr-go/icechunksrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/grid"
	"github.com/solomonsealed/copc-go/las"
)

func runRasterize(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rasterize", flag.ExitOnError)
	resolution := fs.Float64("resolution", 1, "the side of a cell")
	radius := fs.Float64("radius", 0, "how far a point reaches: by default the resolution times the square root of 2")
	bin := fs.Bool("bin", false, "count each point only in the cell it falls in")
	stats := fs.String("stats", "min,max,mean,count", "statistics to compute")
	classes := fs.String("classes", "", "classes of points to count, as 2,6: by default all")
	terrain := fs.Bool("terrain", false, "write dem, dsm and chm instead of statistics")
	boundsArg := fs.String("bounds", "", "for COPC, the points in minx,miny,maxx,maxy")
	queryRes := fs.Float64("query-resolution", 0, "for COPC, stop at the level whose spacing is at most this")
	wkt := fs.String("wkt", "", "the coordinate reference system, for inputs without a WKT record")
	maxBytes := fs.Int64("max-bytes", grid.DefaultMaxBytes, "the most memory the grid's cells may take, in bytes")
	message := fs.String("message", "Rasterised by copc-go", "the Icechunk commit's message")
	fs.Parse(args)
	if fs.NArg() != 2 {
		usage()
	}
	input, output := fs.Arg(0), fs.Arg(1)
	if strings.HasSuffix(output, ".tif") || strings.HasSuffix(output, ".tiff") {
		return errors.New("this command writes no COGs yet, and the gridcog module does: write .zarr or .icechunk")
	}
	st, key, err := openStore(input)
	if err != nil {
		return err
	}
	// The points come twice, a batch at a time: first to find the grid's frame, then
	// into the grid. So memory holds the grid and a few batches, not every point.
	var points func(fields las.Field) iter.Seq2[*las.Points, error]
	var r *copc.Reader
	if f, err := copc.Open(ctx, st, key, nil); err == nil {
		r = f.Reader()
		q := copc.Query{Resolution: *queryRes}
		if *boundsArg != "" {
			if q.Bounds, err = parseBounds(*boundsArg); err != nil {
				return err
			}
		}
		points = func(fields las.Field) iter.Seq2[*las.Points, error] {
			q.Fields = fields
			return f.QueryChunks(ctx, q)
		}
	} else {
		if *boundsArg != "" || *queryRes != 0 {
			return fmt.Errorf("-bounds and -query-resolution need a COPC file: %w", err)
		}
		if r, err = copc.OpenLAZ(ctx, st, key, nil); err != nil {
			return err
		}
		points = func(fields las.Field) iter.Seq2[*las.Points, error] { return r.Chunks(ctx, fields) }
	}
	crs := *wkt
	if crs == "" {
		if crs, err = r.WKT(ctx); err != nil {
			return fmt.Errorf("can't look for a WKT record: %w: set -wkt", err)
		}
	}
	spec := grid.Spec{Resolution: *resolution, Radius: *radius, Bin: *bin, MaxBytes: *maxBytes}
	extentFields := las.XYZ
	if *classes != "" {
		keep := map[uint8]bool{}
		for _, c := range strings.Split(*classes, ",") {
			v, err := strconv.ParseUint(strings.TrimSpace(c), 10, 8)
			if err != nil {
				return fmt.Errorf("classes: %w", err)
			}
			keep[uint8(v)] = true
		}
		spec.Keep = func(p *las.Points, i int) bool { return keep[p.Classification[i]] }
		extentFields |= las.Classification
	}
	if !*terrain {
		for _, name := range strings.Split(*stats, ",") {
			switch strings.TrimSpace(name) {
			case "min":
				spec.Stats = append(spec.Stats, grid.Min)
			case "max":
				spec.Stats = append(spec.Stats, grid.Max)
			case "mean":
				spec.Stats = append(spec.Stats, grid.Mean)
			case "count":
				spec.Stats = append(spec.Stats, grid.Count)
			default:
				return fmt.Errorf("unknown statistic %q", name)
			}
		}
	}
	extent := grid.NewExtent(spec)
	for p, err := range points(extentFields) {
		if err != nil {
			return err
		}
		if err := extent.Add(p); err != nil {
			return err
		}
	}
	frame, err := extent.Frame()
	if err != nil {
		return err
	}
	spec.Frame = &frame
	// add is a grid's Add, or the terrain models'.
	var add func(context.Context, *las.Points) error
	var layers func() []grid.Layer
	if *terrain {
		t, err := grid.NewTerrain(spec, nil)
		if err != nil {
			return gridError(err)
		}
		add, layers = t.Add, t.Layers
	} else {
		g, err := grid.New(spec)
		if err != nil {
			return gridError(err)
		}
		add, layers = g.Add, func() []grid.Layer { return g.Finish().Layers() }
	}
	for p, err := range points(las.XYZ | las.Classification) {
		if err != nil {
			return err
		}
		if err := add(ctx, p); err != nil {
			return err
		}
	}
	return writeGrid(ctx, output, *message, frame, layers(), crs)
}

// gridError says how to get past a grid's memory limit. A frame covers every point, so
// the limit is usually reached by a few far from the rest.
func gridError(err error) error {
	if errors.Is(err, grid.ErrTooLarge) {
		return fmt.Errorf("%w: raise -max-bytes or -resolution, or leave out distant points with -classes or, for COPC, -bounds", err)
	}
	return err
}

// writeGrid writes layers to a Zarr or Icechunk store.
func writeGrid(ctx context.Context, output, message string, frame grid.Frame, layers []grid.Layer, crs string) error {
	if strings.HasSuffix(output, ".icechunk") {
		if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
			return err
		}
		repo, err := icechunk.Create(ctx, storage.NewLocal(output), nil)
		if err != nil {
			return err
		}
		session, err := repo.WritableSession(ctx, "main")
		if err != nil {
			return err
		}
		ds, err := grid.Dataset(frame, layers, crs)
		if err != nil {
			return err
		}
		if err := icechunksrc.Write(ctx, session, "", ds, nil); err != nil {
			return err
		}
		_, err = session.Commit(ctx, message, nil)
		return err
	}
	return grid.Write(ctx, zarr.NewLocalStore(output), "", frame, layers, crs)
}
