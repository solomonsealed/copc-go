# Consistency with the reference tools

The tests in this directory check that copc-go and the tools it reimplements agree on
everything they share: [laspy](https://github.com/laspy/laspy) 2.7 with both LAZ backends,
[lazrs](https://github.com/laz-rs/laz-rs-python) 0.8.2 and
[LASzip](https://github.com/LASzip/LASzip) (3.5.0 through laspy, and 3.4.4, the version
the LAZ specification names, through `laszipcli`), [PDAL](https://pdal.io) 2.8.3 through
python-pdal, [copc-validator](https://github.com/hobuinc/copc-validator) 0.4.5, and xarray,
rioxarray and icechunk-python for what the rasters look like. Those are the versions of the
recordings; CI's live run uses Homebrew's latest PDAL and LASzip (see [Versions](#versions)).
They require that:

- **both succeed or both fail**: a file the reference tools refuse, Go refuses too;
- **decoded points are identical** to lazrs's and LASzip's, field by field, in raw
  integers. Where the two disagree, LASzip decides, as the LAZ specification names it;
- **written LAZ is byte-identical** to LASzip's for the same points and chunk size, the
  header and the LASzip record included, and lazrs and PDAL read it the same. The header's
  bounds differ where a scale is negative (below);
- **COPC queries** return the same multiset of points as PDAL's `readers.copc`;
- **written COPC** passes `copcc --deep` with no errors, PDAL and laspy read every point,
  the multiset of points and every field equal the input's, every point lies in its
  node's cube, and each level's density follows its spacing and PDAL's;
- **grids** have the same cells as `writers.gdal`'s, equal to the last bit, means too;
- **rasters** open in xarray and rioxarray with the right CRS, transform and values.

## Running

```sh
python3.12 -m venv .venv
.venv/bin/pip install -r consistency/requirements.txt  # needs an installed PDAL to build against
python3.13 -m venv .venv-raster
.venv-raster/bin/pip install -r consistency/requirements-raster.txt
(cd consistency && npm ci)

COPC_PYTHON=.venv/bin/python COPC_RASTER_PYTHON=.venv-raster/bin/python go test ./consistency/
```

Live, the tests generate a new corpus of the same shape with other points (`-copc.seed`
repeats one), ask the tools everything again, and have them read what Go writes.

Without `COPC_PYTHON`, the tests replay recordings instead, in about 20 seconds, with
neither Python nor Node: the corpus (`testdata/corpus`, 14 MB, with `answers.json` and
`copc_answers.json`), `testdata/grids.json.gz` and `testdata/validated.json`. Builds are
deterministic, so `validated.json` holds a digest of the bytes copc-validator passed.
Re-record after changing a case or the builder:

```sh
COPC_PYTHON=.venv/bin/python COPC_RASTER_PYTHON=.venv-raster/bin/python \
  go test ./consistency/ -run 'TestRecord|TestValidatorVerdicts|TestGrids' -copc.record
```

`corpus.py` builds `laszipcli` first where the system has LASzip (`LASZIP_PREFIX`), as
the Python binding can't choose a chunk size.

With `COPC_PUBLIC_LIVE=1`, `TestAutzenQueries`, `TestRemoteCOPC`, `Test3DEPQueries` and
`TestPublicBuild` use public files. Files they read locally go in `out/public`:
`autzen.laz` and `autzen-classified.copc.laz` from PDAL's data repository and
`s3.amazonaws.com/hobu-lidar`, and as `3dep.copc.laz` any tile of Planetary Computer's
`3dep-lidar-copc` collection, signed through its SAS API.

`copcverify`, the other COPC validator, runs if `COPCVERIFY` names a build of it. It has
no release to download on every platform; it builds in a line from its repository, as CI's
`consistency` job builds it at [c7d8c5a](https://github.com/hobuinc/copcverify/commit/c7d8c5ac41e3d300b93ecc02ae94a71975e81ac9),
its last commit, of 29 October 2025. Its repository has no license file: CI builds and runs
it, and nothing here distributes it.

```sh
clang++ -std=c++17 -O2 -I. -Ilazperf CopcVerify.cpp lazperf/*.cpp lazperf/detail/*.cpp -o copcverify
```

`consistency/fuzz.sh` runs every fuzz target, an hour each by default.

## Versions

The recordings and CI's live run compare against different versions of PDAL and LASzip.

- **The recordings** that `go test ./...` replays were made with the versions in
  `testdata/versions.json`: PDAL 2.8.3 through python-pdal 3.5.5, laspy 2.7.0, lazrs
  0.8.2, LASzip 3.5.0 through laspy's binding, numpy 2.5.4 and Python 3.12.9, on arm64
  macOS. `laszipcli` was built against LASzip 3.4.4. They change only when someone
  re-records them.
- **CI's live run**, the `consistency` job, installs PDAL and LASzip from Homebrew, whose
  formulas can't be pinned to a version. So it compares against Homebrew's latest: on 16
  December 2026, PDAL 2.10.2 and LASzip 3.5.0, with `laszipcli` built against that LASzip,
  and Python 3.12.16. The Python packages come from `requirements.txt`, so laspy, lazrs,
  LASzip's binding, numpy and python-pdal are the recordings'. The job's summary lists
  every version it ran with, and `TestOracleVersions` logs each one that differs from
  `versions.json`.

So a replay checks Go against fixed answers, and the live run checks it against the latest
PDAL as well. That is how CI found that PDAL 2.10 returns no arrays for a pipeline that reads
no points, where 2.8 returned one empty array
([#2](https://github.com/solomonsealed/copc-go/pull/2)). When the live run fails after
Homebrew moves, its summary says which versions it ran. To move the recordings to another
version, install it, re-record as above, and check that the answers change only where that
version's do. Recording writes `versions.json` from what the oracle reports.

## What is covered

The corpus (`corpus.py`) holds, each uncompressed, by LASzip and by lazrs: every point format
in every LAS version that allows it; every format with random values over each field's whole
range, with constant values, with colours whose channels and bytes change independently, and
with GPS times that alternate between time lines and jump; every extra-byte type, tuples,
scaled values and undescribed bytes; GeoTIFF and WKT records; EVLRs; no points and one point;
chunks of 100 ending exactly at the last point, one short and one over; chunks of 1 and 7,
and one larger than the file; variable chunks; exactly one and two chunks of the default
size; files PDAL wrote through lazperf; COPC files PDAL wrote; old files only LASzip's C++
classes write (`testdata/imported`); and 54 damaged files.

| Test | What it compares |
|---|---|
| `TestCorpus` | Every file against LASzip's reading, and lazrs's where it reads it: the header field by field, VLRs and EVLRs, the LASzip record, every field's raw values, and the packed records. A file LASzip refuses, Go refuses. |
| `TestSelectiveLayers` | Every field of every LAZ file decoded alone equals the full decode, and nothing else is allocated. |
| `TestWriteLAZ` | Every file LASzip wrote, written again from the same points: byte-identical, header and LASzip record included. |
| `TestWriteVariableChunks` | Variable chunks, which LASzip's library can't choose from outside, against lazrs's bytes in formats 6 to 8; formats 9 and 10 read back, as lazrs corrupts them (below). |
| `TestWriteLAS` | Every uncompressed file, written again: byte-identical to laspy's, but for the legacy counts below. |
| `TestCOPCQueries`, `TestCOPCFieldsAlone` | Random boxes and resolutions: the same multisets as `readers.copc`, in raw integers. |
| `TestBuildCOPC`, `TestBuildBoundedMemory`, `TestBuildPages`, `TestBuildInputs` | Every point and field against the input, extra bytes included; two builds give the same bytes; points in their nodes' cubes; a query at each level's spacing reaches every occupied cell; levels against PDAL's; little memory, a temporary store, tiny hierarchy pages, several inputs and old formats; what must be refused. |
| `TestValidatorVerdicts` | `copcc --deep` on seven builds. Live, also copcverify (on CI, and with `COPCVERIFY`), laspy with both backends, `readers.las` and 10 random queries against `readers.copc`; in replay, that the bytes are the ones that passed. |
| `TestGrids` | Ten grids against `writers.gdal`, with the default radius, others, and bin mode: the same cells and counts, and min, max and mean equal to the last bit. |
| `TestRasterOutput` | A DEM, a DSM and a CHM, in Zarr and in Icechunk, opened by xarray and rioxarray: the CRS, the transform and the values. Replayed, through geozarr-go. |
| `TestLiveCorpus`, `TestLiveVariableChunks` | Live only: all of the above on new points, and LASzip, lazrs and PDAL read every file Go wrote. |
| `TestAutzenQueries`, `Test3DEPQueries`, `TestRemoteCOPC`, `TestPublicBuild` | With `COPC_PUBLIC_LIVE`: real files, also over HTTP (`sofi.copc.laz`, `millsite.copc.laz`), and builds from them against PDAL's. |

Fuzzing covers the header, VLR, extra-byte, CRS and chunk-table parsers, every coder of
every version by way of the decoders, the encoder, and whole files as LAZ and as COPC.

### Traps

What went wrong in other implementations, and where it is tested:

| Trap | Where it happened | Test here |
|---|---|---|
| Legacy and extended classification flags disagree, so encoder and decoder states diverge | LASzip issue #50 | Can't be expressed: the encoder takes records, which hold only the extended fields, and derives the others. `TestEncoderTraps` runs every flag and class through, instead of the refusal LASzip needs |
| An arithmetic decoder buffer of the wrong size gave wrong `user_data` | laz-rs 0.9.2 | Every layer compared field by field, `TestCorpus` |
| Scan angle read as unsigned | laz-rs 0.5.1 | Negative scan angles throughout the corpus |
| RGB and NIR change detection; extra bytes | laz-rs 0.6.4 | The `colors` profile, every extra-byte type |
| Seeking in variable chunks, and into the last chunk | laz-rs 0.7.0, 0.8.3 | `TestChunksAlone` decodes every chunk alone, in random order |
| Division by zero in the decoder on invalid data | laz-rs 0.8.1 | Fuzzing |
| The compressed point format byte's high bits | las-rs #27 | `TestCorpus`, `TestHeaderRoundTrip` |
| Old unchunked files (compressor 1) | laspy #187, with lazrs | An imported file; lazrs refuses it, LASzip and Go read it |
| No chunk table after an interrupted compression | LAStools forum | `trap_*_no_table`: read in turn, as LASzip does |
| Extra-byte values shuffled going to COPC | QGIS #56942, from untwine | `TestBuildCOPC` compares every record's bytes |
| A chunk table parsed as plain integers | oxigdal-copc 0.1.7 | Real files only: all tables come from the reference tools |

## What the comparison found in the reference tools

Go handles each of these as LASzip does, or correctly where LASzip is not involved.

**lazrs 0.8.2**

- **It corrupts the wave packets of formats 9 and 10 when writing them.** The
  `wavepacket_offset`, `return_point_wave_location`, `x_t` and `y_t` of what it wrote differ
  from what it was given, in 17 of the corpus's 21 such files, and LASzip and lazrs read back
  the same wrong values. So there, Go's bytes equal LASzip's and not lazrs's.
- It writes `WAVEPACKET13` items with version 2 for formats 4 and 5, which LASzip refuses (18
  files). Go refuses them too.
- It refuses what LASzip reads: items of version 1 and 4, the unchunked compressor, and
  files without a chunk table. It reads what LASzip refuses: a coder of 1, a layered
  compressor over format 1's items, a table of zeros, and a table with an empty last chunk,
  which its own writer leaves if a chunk is finished right before `done`.

**LASzip 3.5.0, through laspy**

- It crashes with a segmentation fault on three damaged files: variable chunks with no chunk
  table, variable chunks with a pointer past the end of the file, and format 6's items with
  a pointwise compressor. Go refuses them.
- When a chunk table's starts do not increase, it means to carry on without the table, but
  adds up its starts a second time, and so fails at the next chunk. Only a file of one chunk
  survives. Go does the same, by refusing.

**PDAL 2.8.3**

- `writers.copc` leaves points outside their nodes' cubes. On Autzen, copc-validator fails its
  output with `Points out of bounds: 3-0-0-0`; on a 3DEP tile, `copc validate -deep` finds
  this in 90 nodes. The public Autzen file and 3DEP tile have it too.
- Its reader makes class 12 of formats 0 to 5, which means overlap, a class of 0 with an
  Overlap flag. The oracle maps it back.
- JSON numbers in a pipeline become strings with 15 significant digits, so a resolution of
  exactly half the spacing goes a level deeper. The oracle passes strings.
- Its arithmetic fuses `scale*x + offset` on arm64, so its coordinates differ in the last bit
  from laspy's. `grid` computes them the same way everywhere, as a point exactly on a radius
  depends on it.
- `writers.copc` is not deterministic: its files differ from run to run.

**laspy 2.7** leaves LAS 1.4's legacy counts at 0 for formats 0 to 5, which the specification
says to fill in if they fit, and LASzip and Go do. **python-pdal** breaks `fork` in its
process: a library's fork handler crashes the child. `corpus.py` runs it in a process of its
own.

**Negative scales**, which no corpus file has: by their source, LASzip and laspy 2.7 store the
coordinate of the raw maximum as a header's maximum, so on an axis with a negative scale the
box is inside out. Go orders each axis after scaling, so its header differs from theirs there,
and a build orders a header's bounds before using them.

## What is not checked here

- **The Worker** ran in workerd with wrangler's simulation of R2, not against a real bucket.
- **COG output** is not part of these tests. It is in `gridcog`, whose own tests CI runs.
  Run by hand with `COPC_RASTER_PYTHON`, rasterio, rioxarray and rio-cogeo read its files
  too. Its pixels equal
  `writers.gdal`'s bit for bit, from the same recordings as `TestGrids`, and its overviews
  equal what GDAL's COG driver makes of the same pixels, to within 1e-9.
- **golaz's own tests** did not run: a permission rule stopped a build inside its downloaded
  archive. The gate in `DECISIONS.md` runs golaz over this corpus, which is what the plan
  asks.
