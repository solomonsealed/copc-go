# copc-go

Pure-Go reading and writing of [COPC](https://copc.io), LAZ and LAS point clouds: LAS 1.0 to
1.4, point formats 0 to 10, every LAZ compressor. It queries COPC files by bounds and
resolution from local files, HTTP, S3 and R2, decoding only the layers you ask for into
columns; it writes LAZ byte-identical to LASzip's, and COPC from inputs larger than
memory; and it rasterises points into DEM, DSM and CHM grids for Zarr and Icechunk. It has
no cgo, and builds for `GOOS=js GOARCH=wasm` and `wasip1`.

It is checked against laspy, lazrs, LASzip, PDAL, copc-validator and rioxarray, both ways.
Its last live run, on 16 December 2026 against laspy 2.7.0, lazrs 0.8.2, LASzip 3.5.0
and 3.4.4, PDAL 2.8.3 and copc-validator 0.4.5, reported:

```
live: a new corpus (seed 63974464) read and written; the references read Go's files 490 times, all the same
corpus: 508 files read identically to the references (10470 fields compared), 59 refused by both, 37 where lazrs and LASzip disagree (LASzip decides)
selective: 6862 columns decoded alone, identical to full decodes
write las: 158 files written byte-identical to laspy's
write laz: 181 files written byte-identical to LASzip's (2685623 bytes; last bit of a bound differs in 0)
write variable chunks: 5 files written byte-identical to lazrs's, where lazrs and LASzip agree
live variable chunks: 10 reads of random chunk boundaries by LASzip and lazrs
copc queries: 96 queries, 407269 points, the same multisets as readers.copc
build: 4 COPC files of 88000 points: all points and fields equal the input's, cumulative points per level over PDAL's: L0 1.00, L1 1.00 for each
validator: 7 builds passed copc-validator --deep live, read 21 times by laspy and PDAL, and 10 random queries each by readers.copc
grids: 10 grids, 16543 cells: counts equal to writers.gdal's; of min, max and mean values 49629 equal to the last bit, 0 not quite
rasters: a DEM, DSM and CHM in Zarr and in Icechunk open in xarray and rioxarray with the right CRS, transform and values
```

CI runs it live again on each push to `main`, on macOS with Homebrew's PDAL and LASzip: on
the same day it passed against PDAL 2.10.2 and LASzip 3.5.0. `go test ./...` replays the
answers recorded with PDAL 2.8.3, without Python or Node. See [consistency](consistency/README.md)
for what those lines mean, how to run them live, and which versions each compares against.

```sh
go get github.com/solomonsealed/copc-go
```

New contributors can start with the [contributor guide](CONTRIBUTING.md).

## Quick start

### Query a local file first

[Run the complete example](example_test.go) from a checkout of this repository:

```sh
go mod download
GOPROXY=off GOSUMDB=off go test -count=1 -run '^ExampleFile_Query$' -v .
```

The example opens the repository's small `terrain_pf6.copc.laz` test fixture and queries
an inclusive box, decoding XYZ and classification. It prints the number of points,
the number classified as ground, and the minimum X in the file's coordinates. The
raw XYZ columns hold integers; `RealX`, `RealY` and `RealZ` apply scale and offset.
After the toolchain and dependencies are available, the example uses only local files.

### Query a remote file

The following snippet uses the public Autzen sample in Hobu's S3 bucket. It requires
internet access and assumes a context `ctx` and the usual `fmt` import:

```go
import (
	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/zarr-go/httpstore"
)

st, _ := httpstore.New("https://s3.amazonaws.com/hobu-lidar/", nil)
f, err := copc.Open(ctx, st, "autzen-classified.copc.laz", nil)

f.Header() // las.Header: format, scales, offsets, bounds, counts
f.Info()   // centre, half-size, spacing, GPS time range
f.CRS()    // the VLRs' WKT, for geozarr-go's ParseWKT; f.WKT(ctx) looks in the EVLRs too

pts, err := f.Query(ctx, copc.Query{
	Bounds:     las.Bounds{MinX: 637000, MinY: 851000, MaxX: 638000, MaxY: 852000, MinZ: -1e9, MaxZ: 1e9},
	Resolution: 1.0,                           // stop at the level whose spacing is at most 1 m
	Fields:     las.XYZ | las.Classification, // decode only these layers
})
// pts.X, pts.Y and pts.Z are raw int32, with pts.Scale and pts.Offset, and
// pts.Classification is []uint8. Nothing else is allocated.
for i := range pts.Len() {
	fmt.Println(pts.RealX(i), pts.RealY(i), pts.RealZ(i), pts.Classification[i])
}
```

A previous run of that query returned 659,424 points, reading 17 MB of the 81 MB file
in about 2.4 seconds. Network transfer time varies.

Read a LAS or LAZ file a chunk at a time, with any compressor:

```go
r, err := copc.OpenLAZ(ctx, st, "tile.laz", nil)
for chunk, err := range r.Chunks(ctx, las.All) { ... }
```

Write COPC from files larger than memory. Temp is any writable store: a directory, memory,
or R2:

```go
import "github.com/solomonsealed/copc-go/build"

err = build.Run(ctx, build.Options{
	Inputs:    []copc.Input{{Store: local, Key: "a.laz"}, {Store: local, Key: "b.laz"}},
	Temp:      zarr.NewLocalStore("/tmp/build"),
	MaxMemory: 1 << 30,
}, las.FileOutput{File: out})
```

Rasterise points, and write them where rioxarray opens them:

```go
import "github.com/solomonsealed/copc-go/grid"

g, err := grid.Build(ctx, pts, grid.Spec{Resolution: 1, Stats: []grid.Stat{grid.Min, grid.Max, grid.Mean, grid.Count}})
err = grid.Write(ctx, zarr.NewLocalStore("autzen.zarr"), "", g.Frame, g.Layers(), f.CRS())

// A DEM, a surface model and a canopy height model, to Icechunk.
layers, frame, err := grid.Terrain(ctx, pts, grid.Spec{Resolution: 1}, nil)
ds, err := grid.Dataset(frame, layers, f.CRS())
err = icechunksrc.Write(ctx, session, "", ds, nil)

// A COG, with overviews, from the gridcog module.
err = gridcog.Write(ctx, cog.NewFileOutput(file), frame, layers, f.CRS())
```

The `copc` command does all this from a shell:

```sh
go install github.com/solomonsealed/copc-go/cmd/copc@latest
copc info https://s3.amazonaws.com/hobu-lidar/sofi.copc.laz
copc validate -deep out.copc.laz
copc query -bounds 637000,851000,638000,852000 -resolution 1 autzen.copc.laz
copc translate -memory 1073741824 a.laz b.laz out.copc.laz
copc rasterize -resolution 1 -terrain out.copc.laz terrain.icechunk
```

## Packages

| Package | What it does |
|---|---|
| [`copc`](.) | `Open`, `Info`, hierarchy paging, `Query`, node reads and `Writer`; `OpenLAZ`, for LAS and LAZ from any zarr-go store |
| [`las`](las) | Headers, VLRs and EVLRs, point format layouts, extra bytes, CRS records, columnar `Points`, a LAS writer. Standard library only |
| [`laz`](laz) | The LASzip record, the chunk table, a decoder and an encoder of single chunks, with selective layers, and a LAZ writer |
| [`build`](build) | The out-of-core octree builder |
| [`grid`](grid) | Rasterising points as PDAL's `writers.gdal` does, to Zarr and Icechunk through geozarr-go |
| [`gridcog`](gridcog) | Those grids as COGs through geotiff-go, with `writers.gdal`'s pixels. A module of its own |
| [`cmd/copc`](cmd/copc) | The command line |
| [`consistency`](consistency) | The oracle-driven tests |
| [`examples/worker`](examples/worker) | A Cloudflare Worker answering queries from R2 |

## How it behaves

**Over the network.** `Open` reads the first 16 KiB, which hold the VLRs of most files. Queries
load the hierarchy pages they need, those of a level together, fetch node chunks with nearby
ranges merged and several requests at once, and filter points against the bounds after
decoding, as `readers.copc` does. Six random queries of `sofi.copc.laz`, 364 million points,
took 21 requests and 9.1 MB in all.
Everything a file can ask for has a limit (`copc.Options`), because a Worker reads URLs
from its users.

**Columns.** Points come back as a struct of slices, with only the requested fields
allocated: a million points with XYZ and classification take 13 MB.

**Speed.** Decoding on an Apple M1, on Autzen's 10.7 million points. lazrs and LASzip ran
through laspy, in the same read, with its overhead:

| | Go, one thread | Go, all threads | lazrs | lazrs, parallel | LASzip |
|---|---|---|---|---|---|
| COPC, format 7, all fields | 2.4 M/s | 10.3 M/s | 2.1 M/s | 12.7 M/s | 1.7 M/s |
| COPC, XYZ only | 4.5 M/s | | | | |
| LAZ, format 3 | 2.9 M/s | 10.2 M/s | 2.2 M/s | 8.0 M/s | 1.8 M/s |

In a Worker, single-threaded wasm answered a query that decodes 1.4 million points, with XYZ
and classification selected, in 1.7 s, reads from R2 included.

**Writing COPC.** A 3DEP tile of 32.8 million points converts in 3 minutes with 1 GiB
planned and 522 MB of resident memory at peak; PDAL took 10 minutes and 725 MB on the same
busy machine. `translate` sets Go's memory limit from `-memory`. Output is deterministic: the
same inputs and options give the same bytes, `-memory` included, on any machine and with any
number of threads. `DECISIONS.md` has how the octree's levels
compare with PDAL's.

**Refusing files.** A file LASzip refuses is refused, and a file LASzip reads is read, even
one lazrs refuses, such as one interrupted before its chunk table. Corrupt files give
errors: parsers, decoders and the encoder ran for an hour each under Go's fuzzer without a
panic, after fixes for what it found earlier.

## Limitations

- COG output is in [`gridcog`](gridcog), a module of its own
  (`go get github.com/solomonsealed/copc-go/gridcog`) that requires copc-go v0.2.0 and geotiff-go v0.1.4.
  `grid` and `copc rasterize` write Zarr and Icechunk.
- Waveform data: wave packet fields are read and written, but the samples they point to are
  not. COPC's formats 6 to 8 have no wave packets, so `build` drops them.
- LAS 1.5, EPT, E57, PLY and 3D Tiles are not supported.
- LAZ's rarely used compatibility mode, which records formats 6 to 10 as 1 to 5 with extra
  bytes, reads as it is stored, as laspy does.
- `build` needs inputs with the same extra bytes (or `DropExtraBytes`) and the same CRS (or
  `WKT`). An input with only GeoTIFF keys needs `WKT` set: making WKT from keys takes a CRS
  database this module does not have.
- `grid` works in memory: `grid.New` and `Grid.Add` take points in batches, but cells take
  4 bytes for `count` and 8 for each other statistic. `copc rasterize` holds the grid and a
  few batches of points. It reads the points once if the file's header has the right bounds.
  If not, and with `-classes`, `-bounds` or `-query-resolution`, it reads them twice: first
  to find the grid's frame and then into the grid. A frame found from points covers them
  all, so one stray point can ask for terabytes: a grid whose cells would take more than
  `Spec.MaxBytes`, 4 GiB by default, is refused with `grid.ErrTooLarge` and its extent,
  before it is allocated. Raise the limit with `copc rasterize -max-bytes`, or leave the
  stray points out.
- Writing the unchunked compressor and items of version 1 is not supported, as LASzip
  no longer writes them either; they are read.

## Testing

`./scripts/check` runs CI's `verify` checks of the root module from any directory: gofmt,
`go mod tidy -diff`, vet, the race tests with the recorded replay, and the JS and WASI
builds. It rewrites no files, ignores any `go.work`, and leaves out the live tools and the
network, which [consistency](consistency/README.md) runs. It doesn't enter the modules below
the root: CI runs vet and the race tests in [`gridcog`](gridcog) separately, and
`consistency/golazgate` is a standalone tool (see [DECISIONS.md](DECISIONS.md)).

## License

Apache-2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE). `laz/internal/codec` is a fork of
[golaz](https://github.com/mfbonfigli/golaz), a port of
[LASzip](https://github.com/LASzip/LASzip), both Apache-2.0: its files keep their notices
and say what changed.
