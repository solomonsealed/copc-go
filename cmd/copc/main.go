// Command copc reads and writes LAS, LAZ and COPC files:
//
//	copc info FILE                   header, VLRs, and for COPC its octree
//	copc validate [-deep] FILE       checks a COPC file
//	copc query [flags] FILE          the points in a box, as counts by class or CSV
//	copc translate [flags] IN... OUT writes a COPC file from LAS and LAZ inputs
//	copc rasterize [flags] IN OUT    grids points into a Zarr or Icechunk store
//
// A FILE is a path, an http(s) URL, or s3://bucket/key for a public bucket. A URL
// is requested as it is given, query and all, as versioned and signed URLs need.
package main

import (
	"cmp"
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	zarr "github.com/solomonsealed/zarr-go"
	"github.com/solomonsealed/zarr-go/httpstore"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/build"
	"github.com/solomonsealed/copc-go/las"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx := context.Background()
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "info":
		err = runInfo(ctx, args)
	case "validate":
		err = runValidate(ctx, args)
	case "query":
		err = runQuery(ctx, args)
	case "translate":
		err = runTranslate(ctx, args)
	case "rasterize":
		err = runRasterize(ctx, args)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "copc:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  copc info FILE
  copc validate [-deep] FILE
  copc query [-bounds minx,miny,maxx,maxy] [-resolution r] [-csv] FILE
  copc translate [-format n] [-memory bytes] [-temp dir] [-wkt text] [-scan-bounds] IN... OUT
  copc rasterize [-resolution r] [-stats min,max,mean,count] [-classes 2,6] [-max-bytes n] IN OUT.zarr|OUT.icechunk`)
	os.Exit(2)
}

// openStore returns the store and key of a file name.
func openStore(name string) (zarr.Store, string, error) {
	u, err := url.Parse(name)
	if err == nil {
		switch u.Scheme {
		case "http", "https":
			st := newURLStore(u, httpClient)
			return st, st.key, nil
		case "s3":
			key := strings.TrimPrefix(u.Path, "/")
			return httpstore.NewS3(httpstore.S3Config{Bucket: u.Host, Anonymous: true}, nil), key, nil
		}
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, "", err
	}
	return zarr.NewLocalStoreReadOnly(filepath.Dir(abs)), filepath.Base(abs), nil
}

func runInfo(ctx context.Context, args []string) error {
	if len(args) != 1 {
		usage()
	}
	st, key, err := openStore(args[0])
	if err != nil {
		return err
	}
	r, err := copc.OpenLAZ(ctx, st, key, nil)
	if err != nil {
		return err
	}
	h := r.Header()
	fmt.Printf("LAS %d.%d, point format %d, records of %d bytes (%d extra)\n", h.VersionMajor, h.VersionMinor, h.Format, h.RecordLength, h.ExtraBytes())
	fmt.Printf("points: %d\n", h.PointCount)
	fmt.Printf("scale: %v  offset: %v\n", h.Scale, h.Offset)
	fmt.Printf("min: %v  max: %v\n", h.Min, h.Max)
	fmt.Printf("software: %q  system: %q\n", h.Software, h.SystemID)
	if v := r.LASzip(); v != nil {
		fmt.Printf("LASzip: compressor %d, %d.%d.%d, chunk size %d\n", v.Compressor, v.VersionMajor, v.VersionMinor, v.VersionRevision, v.ChunkSize)
		for _, it := range v.Items {
			fmt.Printf("  item type %d, %d bytes, version %d\n", it.Type, it.Size, it.Version)
		}
	}
	for _, v := range r.VLRs() {
		fmt.Printf("VLR %q %d: %d bytes, %q\n", v.UserID, v.RecordID, len(v.Data), v.Description)
	}
	evlrs, err := r.EVLRs(ctx)
	if err != nil {
		return err
	}
	for _, v := range evlrs {
		fmt.Printf("EVLR %q %d: %d bytes, %q\n", v.UserID, v.RecordID, len(v.Data), v.Description)
	}
	for _, d := range r.ExtraDims() {
		fmt.Printf("extra dimension %q: type %d, %d bytes at %d\n", d.Name, d.Type, d.Size, d.Start)
	}
	if wkt := cmp.Or(r.CRS(), las.WKT(evlrs)); wkt != "" {
		fmt.Printf("WKT: %s\n", wkt)
	}
	f, err := copc.Open(ctx, st, key, nil)
	if err != nil {
		return nil // plain LAS or LAZ
	}
	i := f.Info()
	fmt.Printf("COPC: centre (%v, %v, %v), half-size %v, spacing %v, GPS time %v to %v\n", i.CenterX, i.CenterY, i.CenterZ, i.HalfSize, i.Spacing, i.GPSTimeMin, i.GPSTimeMax)
	levels := map[int32][2]int64{}
	if err := f.Walk(ctx, func(e copc.Entry) error {
		l := levels[e.Key.Level]
		l[0]++
		l[1] += int64(e.PointCount)
		levels[e.Key.Level] = l
		return nil
	}); err != nil {
		return err
	}
	order := make([]int, 0, len(levels))
	for l := range levels {
		order = append(order, int(l))
	}
	sort.Ints(order)
	for _, l := range order {
		fmt.Printf("  level %d: %d nodes, %d points\n", l, levels[int32(l)][0], levels[int32(l)][1])
	}
	return nil
}

func runValidate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	deep := fs.Bool("deep", false, "decode every node and check its points")
	fs.Parse(args)
	if fs.NArg() != 1 {
		usage()
	}
	st, key, err := openStore(fs.Arg(0))
	if err != nil {
		return err
	}
	f, err := copc.Open(ctx, st, key, nil)
	if err != nil {
		return err
	}
	report, err := f.Validate(ctx, *deep)
	if err != nil {
		return err
	}
	for _, p := range report.Warnings {
		fmt.Println("warning:", p)
	}
	for _, p := range report.Errors {
		fmt.Println("error:", p)
	}
	fmt.Printf("%d nodes, %d points; %d errors, %d warnings\n", report.Nodes, report.Points, len(report.Errors), len(report.Warnings))
	if len(report.Errors) > 0 {
		os.Exit(1)
	}
	return nil
}

func parseBounds(s string) (las.Bounds, error) {
	parts := strings.Split(s, ",")
	vals := make([]float64, len(parts))
	for i, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return las.Bounds{}, fmt.Errorf("bounds: %w", err)
		}
		vals[i] = v
	}
	switch len(vals) {
	case 4:
		return las.Bounds{MinX: vals[0], MinY: vals[1], MinZ: -1e308, MaxX: vals[2], MaxY: vals[3], MaxZ: 1e308}, nil
	case 6:
		return las.Bounds{MinX: vals[0], MinY: vals[1], MinZ: vals[2], MaxX: vals[3], MaxY: vals[4], MaxZ: vals[5]}, nil
	}
	return las.Bounds{}, fmt.Errorf("bounds: %d numbers: want minx,miny,maxx,maxy or minx,miny,minz,maxx,maxy,maxz", len(vals))
}

func runQuery(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("query", flag.ExitOnError)
	boundsArg := fs.String("bounds", "", "minx,miny,maxx,maxy or minx,miny,minz,maxx,maxy,maxz")
	resolution := fs.Float64("resolution", 0, "stop at the level whose spacing is at most this")
	asCSV := fs.Bool("csv", false, "write x,y,z,classification rows")
	fs.Parse(args)
	if fs.NArg() != 1 {
		usage()
	}
	st, key, err := openStore(fs.Arg(0))
	if err != nil {
		return err
	}
	f, err := copc.Open(ctx, st, key, nil)
	if err != nil {
		return err
	}
	q := copc.Query{Resolution: *resolution, Fields: las.XYZ | las.Classification}
	if *boundsArg != "" {
		if q.Bounds, err = parseBounds(*boundsArg); err != nil {
			return err
		}
	}
	start := time.Now()
	p, err := f.Query(ctx, q)
	if err != nil {
		return err
	}
	if *asCSV {
		return writeCSV(os.Stdout, p)
	}
	counts := map[uint8]int{}
	for _, c := range p.Classification {
		counts[c]++
	}
	fmt.Printf("%d points in %v\n", p.Len(), time.Since(start).Round(time.Millisecond))
	classes := make([]int, 0, len(counts))
	for c := range counts {
		classes = append(classes, int(c))
	}
	sort.Ints(classes)
	for _, c := range classes {
		fmt.Printf("  class %d: %d\n", c, counts[uint8(c)])
	}
	return nil
}

func writeCSV(out io.Writer, p *las.Points) error {
	w := csv.NewWriter(out)
	if err := w.Write([]string{"x", "y", "z", "classification"}); err != nil {
		return err
	}
	for i := range p.Len() {
		row := []string{
			strconv.FormatFloat(p.RealX(i), 'f', -1, 64),
			strconv.FormatFloat(p.RealY(i), 'f', -1, 64),
			strconv.FormatFloat(p.RealZ(i), 'f', -1, 64),
			strconv.Itoa(int(p.Classification[i])),
		}
		if err := w.Write(row); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

func runTranslate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("translate", flag.ExitOnError)
	format := fs.Int("format", 0, "point format, 6, 7 or 8; by default what the inputs hold")
	memory := fs.Int64("memory", 0, "bytes to plan on holding in memory")
	temp := fs.String("temp", "", "directory for temporary files; by default next to the output")
	wkt := fs.String("wkt", "", "the coordinate reference system, for inputs without a WKT record")
	scanBounds := fs.Bool("scan-bounds", false, "read every point for the bounds, not trusting headers")
	dropExtra := fs.Bool("drop-extra", false, "leave out extra bytes")
	verbose := fs.Bool("v", false, "log progress")
	fs.Parse(args)
	if fs.NArg() < 2 {
		usage()
	}
	names := fs.Args()
	output := names[len(names)-1]
	opts := build.Options{
		Format: uint8(*format), MaxMemory: *memory, WKT: *wkt,
		ScanBounds: *scanBounds, DropExtraBytes: *dropExtra,
	}
	for _, name := range names[:len(names)-1] {
		st, key, err := openStore(name)
		if err != nil {
			return err
		}
		opts.Inputs = append(opts.Inputs, copc.Input{Store: st, Key: key})
	}
	if *verbose {
		opts.Log = func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }
	}
	if *memory > 0 {
		// The build plans for this much, and the garbage collector keeps to it.
		debug.SetMemoryLimit(*memory)
	}
	dir := *temp
	if dir == "" {
		dir = filepath.Dir(output)
	}
	// From here on there are files to remove, whatever ends the command.
	ctx, end := untilSignal(ctx)
	defer end()
	tmp, err := os.MkdirTemp(dir, ".copc-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	opts.Temp = zarr.NewLocalStore(tmp)
	// Not os.CreateTemp: its file would keep its mode of 0600 through the rename.
	f, err := os.OpenFile(fmt.Sprintf("%s.tmp-%d", output, os.Getpid()), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	start := time.Now()
	err = build.Run(ctx, opts, las.FileOutput{File: f})
	if errors.Is(err, build.ErrOutsideBounds) && !opts.ScanBounds {
		fmt.Fprintln(os.Stderr, "copc: the inputs' headers don't hold their points: reading every point for the bounds")
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
		opts.ScanBounds = true
		err = build.Run(ctx, opts, las.FileOutput{File: f})
	}
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), output); err != nil {
		return err
	}
	if *verbose {
		fmt.Fprintf(os.Stderr, "wrote %s in %v\n", output, time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// runRasterize is in rasterize.go.
