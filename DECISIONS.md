# Decisions

Decisions made while building copc-go, with the evidence for the ones the plan left
open. Plan: "copc-go: pure-Go LAS, LAZ and COPC", in Notion.

| Date | Decision | Why |
| --- | --- | --- |
| 2026-10-30 | Centre the project on COPC, chunk access and verification, not on porting LASzip | golaz already exists as a pure-Go LAZ codec |
| 2026-10-30 | golaz is a candidate, decided by the Phase 1 gate | Its claims are self-reported and its API is file-level |
| 2026-10-30 | Columnar points with raw int32 XYZ | Memory in a Worker; the per-struct blowup seen in icechunk-js |
| 2026-10-30 | Module `copc-go`, root package `copc` | "LAS" in Go names usually means well logs |
| 2026-10-30 | Depend on zarr-go for `Store` and `ByteRange` | Any store is a source, suffix reads included |
| 2026-10-30 | LASzip is the byte-level reference | The LAZ specification names LASzip 3.4.3 and 3.4.4 |
| 2026-10-30 | No untwine code; compare outputs only | untwine is GPL-3.0 |
| 2026-10-30 | Apache-2.0, copyright Lucas Bradley, with a NOTICE for anything ported | Same licence as LASzip, laz-rs and golaz |
| 2026-10-30 | Target LAS 1.4 (R15 and R16); 1.5 later | 1.4 is what LAZ and COPC are defined on |
| 2026-10-31 | **The golaz gate: keep an internal fork of its codec** (`laz/internal/codec`, from v0.2.2), the plan's second row | See below |
| 2026-10-31 | The hierarchy is an EVLR | Autzen, the 3DEP tiles and PDAL's own output all have it there, whatever the specification's text says; PDAL and copc-validator read it |
| 2026-10-31 | Where LASzip and lazrs disagree on what they read, Go does as LASzip does | The plan's rule; `consistency/README.md` lists every case |
| 2026-10-31 | `grid` computes coordinates with a fused multiply-add | It is the correctly rounded value, the same on every platform, and what `writers.gdal` computes on arm64: it decides whether a point exactly on the radius counts |
| 2026-10-31 | The root keeps one point per cell, other nodes two | See "Octree conventions" |
| 2026-10-31 | The cube grows by one raw unit | Headers round bounds differently from points: a 3DEP tile's are 0.0007 off at a scale of 0.01 |
| 2026-10-31 | COGs go through geotiff-go in `gridcog`, a module of its own, for now | See "COG output" |
| 2026-12-17 | `gridcog` requires a commit of geotiff-go's main, and CI tests it | geotiff-go is public, under MIT, with no tag: see "COG output" |
| 2026-12-18 | Writers order each axis's header bounds after scaling, and builds order a header's | With a negative scale, LASzip and laspy store the raw minimum's coordinate as the maximum, an inverted box. Go's header then differs from theirs; no corpus file has a negative scale |
| 2026-12-18 | A grid's cells take at most `Spec.MaxBytes`, 4 GiB by default, and `copc rasterize -max-bytes` | A frame covers every point, and one stray point made it 14 TiB (#44). Go can't recover from failing to allocate, so the size is checked first. 4 GiB is about 150 million cells of every statistic, 12,000 by 12,000 |
| 2026-12-30 | The models of each decoder count against `MaxDecodedBytes` past 8 MiB, and a LASzip record whose items make up no point format is still read | A record can list one item thousands of times: 27 KB took 490 MB (#60). A point format's models take up to 4.7 MB, so any limit reads ordinary files as before. lazrs reads the odd records, and the limit bounds them |
| 2026-12-31 | A read has as many requests under way as goroutines, and at least 6. They hold up to 4 times `MaxRequestBytes`, or twice with one goroutine | A goroutine that decodes can't wait for the network at the same time, and a Worker, with one goroutine, may wait for 6 (#59). In a simulation with Autzen's nodes, 50 ms a request and 16 goroutines, all of the file took 1.31 s with a request at a time, 0.54 s with 64 MiB of requests, and 0.50 s with all 81 MB at once |
| 2026-12-31 | A hierarchy of more than one page is cut where whole subtrees begin: into the fewest pages, or with the first four levels together in the root page, whichever takes fewer requests | The writer cut wherever a page was full, which left thousands of pages with a few entries each (#76). untwine and PDAL always keep four levels in a page. That is best for a picture of a whole file of 100,000 nodes, where the fewest pages take 60 requests. But for `sofi.copc.laz`, with 13,168 nodes, it makes 112 pages where 5 do, and laspy, which reads one page after another, needs 3 of those for a box of 10% of each side, where it took 50 |
| 2026-12-31 | `copc rasterize` fills a grid on the header's frame in the pass that finds the points' own, and keeps it if the two are the same. Until it is finished, a `Grid` holds only the cells around its points | A second pass takes 40% of the command's time, and the header is right in 488 of the corpus's 490 files with points (#73). A wrong one can ask for gigabytes where the points need megabytes. Growing keeps that to four times what they need, and costs no time that can be measured |
| 2026-12-31 | Formats 6 to 10 are decoded one layer at a time, 512 points each, with readers of our own instead of the fork's. They still read a record that lists several POINT14 items | Every point touched the models of every layer, 400 KB, more than the fastest cache holds (#66). The order of the work is not part of the format. Models are half as large as well, so a point format's take up to 2.9 MB. In 24,000 random and damaged chunks the two gave the same records and refused the same chunks |
| 2026-12-31 | Formats 0 to 5 have a reader of our own too, for the items that LASzip writes, in their order. The fork's readers stay for version 1 and for records with items in any other order | The items share one stream, so the order of the work can't change, but the decoder and the models of #66 take a third less time (#68). Old files and odd records are rare, and lazrs reads them |

## The golaz gate

The plan's Phase 1 runs golaz v0.2.2 over the whole corpus, both ways, with
`consistency/golazgate` (a module of its own, so the library does not depend on
golaz):

```sh
cd consistency/golazgate && go run . -corpus ../testdata/corpus
```

| Check | Result on 2026-10-31, on the corpus of 567 files |
| --- | --- |
| Decoding | 506 files read identically to LASzip, none differently, 50 refused by both |
| Where it parts from LASzip | Damaged files only. It reads 9 that LASzip refuses: chunk tables cut short, zeroed or out of reach, and a format byte without the compressed bit. It refuses 2 that LASzip reads: a VLR count too large, and an empty file whose LASzip record is bad but unused |
| Encoding | All 177 files LASzip wrote from an uncompressed source, identical byte for byte, with none failing |
| Real files | Autzen as LAZ and as COPC: identical to LASzip, at the speed of lazrs (2.2 to 2.5 million points a second on one M1 core) |

So golaz does what it claims, and is correct. What it lacks is the API: its codec is in
`internal/laz`, and its public reader works on whole files through an `io.ReadSeeker`.
COPC needs a chunk decoded from its bytes and a point count.

The plan's first row needs golaz's author to accept such an API. Asking is an outward
step for Lucas to take, and an unknown wait, so this takes the second row: **an
internal fork under Apache-2.0 with its NOTICE, changes to be offered upstream.** The
first row is still open: if upstream opens a chunk-level API, `laz/internal/codec` can
go, and `laz` needs little change.

The fork keeps the coders as they are. What changed:

- `chunk.go`: decoding and encoding one chunk from and to bytes, replacing the
  file-level orchestrators.
- Streams are concrete rather than interfaces, for speed: 2.3 million points a second
  serially on Autzen, 10.2 in parallel.
- Corrupt input, which fuzzing and reading found: an out-of-range table lookup in the
  arithmetic decoder panicked (LASzip's C++ reads past its table); a mix of items and
  compressors reached a nil stream (LASzip crashes); layer sizes could overflow or
  allocate without bound.
- Chunk-table failures now follow what LASzip does through laspy, not golaz's more
  lenient recovery, so that a file both references refuse is refused.

Treated as untrusted until the oracle passed, as the plan asks: the fork is pinned to
v0.2.2, and `consistency` runs against it in CI.

golaz's own test suite was not run: a permission rule stopped a build inside the
downloaded archive. The gate above builds golaz as an ordinary, checksum-verified module
dependency, which is all the plan needs.

## COG output

The plan has `grid` export COGs through geotiff-go once its Phase 3 lands. It has: its
work log marks the phase done, and `cog.Write` exists. But geotiff-go initially had no commits and no
repository, and was still changing when this plan was written. If the main module
required it, `go get` would fail for everyone until it is published.

So the code is in `gridcog`, a module of its own. It had a `replace` to a checkout of
geotiff-go beside this one, which made it impossible to install: Go ignores the `replace`s
of a dependency. When geotiff-go became public, under the MIT licence, it had no tag. So
`gridcog` required a commit of its main by pseudo-version, and copc-go at a commit of
this repository's, with a `replace` to the copc-go beside it that only applies here. It
installs with `go get`, and CI tests it. A pseudo-version pins a commit's bytes as a tag
does; what it can't do is say which later commits are compatible, so a program that
requires a newer geotiff-go than `gridcog` does may find its API changed.

`gridcog` now requires the published geotiff-go v0.1.0 and remains a separate
module for the first release. Its copc-go requirement moves to v0.1.0 once
that root tag is available. The original plan for moving COG output into
the main module is:

1. `go get` it in the main module, and move `gridcog.go` and its test into `grid`.
2. Have `cmd/copc rasterize` write `.tif` outputs, where it now gives an error.
3. Delete the `gridcog` module, and its own step in CI.

What a file holds follows `writers.gdal`, so that the two can be compared pixel by pixel:
one band per layer, float64, -9999 in cells without a value, and 0 in empty cells of
`count`, which PDAL does not count as nodata. Overview sizes and pixels follow GDAL's COG
driver, through geotiff-go.

The CRS comes from the WKT's EPSG codes, with the keys GDAL writes: GeoTIFF 1.0 for a
horizontal CRS, and for a compound one, as Autzen's and the 3DEP tiles' are, GeoTIFF 1.1
with the compound's name as a citation and the vertical code. Two differences, for want
of PROJ's database:

- A WKT whose horizontal part has no code is refused, with `ErrNoCode`: pass no WKT to
  `gridcog.Spec`, and set the `EPSG` or `GeoKeys` of the result.
- A vertical part without a code is written as user-defined, with its name, datum and
  unit. GDAL finds a code by looking up its name. GDAL reads either back as a compound CRS.

## Octree conventions

The plan left open how closely spacing and sampling must follow PDAL. Measured on
Autzen and a 3DEP tile, with PDAL 2.8.3's `writers.copc`:

- The cube starts at the bounds' lowest corner, and its side is the largest extent.
- A level's spacing is its nodes' side over **147** cells. (Files from older untwine,
  such as the public Autzen and the 3DEP tiles, use 128.)
- PDAL's root holds at most one point per cell. Below the root it averages about two
  per cell, with no strict limit: up to 10 fall in a cell, and neighbours can be 0.05
  spacings apart.
- Leaves hold what remains: nodes top out around 100,000 points, and a few reach a level
  below most.
- The root always samples, however few points there are.

So `build` keeps one point per cell in the root, up to two per cell below it, and leaves
of up to 64 KiB points. One point per cell, the plan's first idea, left levels 1 to 3 at
0.41 to 0.65 of PDAL's cumulative counts. Now, cumulative points through each level over
PDAL's:

| Input | L0 | L1 | L2 | L3 | L4 | L5 |
| --- | --- | --- | --- | --- | --- | --- |
| Autzen, 10.7 million points | 1.03 | 0.81 | 0.86 | 1.13 | 1.01 | 1.00 |
| 3DEP tile, 32.8 million points | 1.04 | 0.72 | 0.79 | 0.93 | 1.17 | 1.00 |
| `terrain_pf7`, 40,000 points | 1.00 | 1.00 | | | | |

They can't match exactly: PDAL samples at random, and its own files differ between runs.
A query at a level's spacing gets a point in every occupied cell of that spacing, which
is the failure of copc-rs's writer that the plan means to avoid; `consistency` checks it.
