# v0.2.0

**v0.1.2 and earlier lost data in two cases, without an error.** Read the next
section if you build COPC files or grids. This version also takes less time,
memory and requests nearly everywhere. Code that uses v0.1 compiles as before,
unless it sets `las.ExtraDim` or `copc.Options` without field names.

It requires Go 1.26 or later,
[zarr-go v0.5.0](https://github.com/solomonsealed/zarr-go/releases/tag/v0.5.0),
[icechunk-go v0.5.0](https://github.com/solomonsealed/icechunk-go/releases/tag/v0.5.0)
and
[geozarr-go v0.3.0](https://github.com/solomonsealed/geozarr-go/releases/tag/v0.3.0).
The changes to `gridcog` are released as `gridcog/v0.1.2`.

## Data to build again

- **COPC files with extra bytes in pairs or triples** (LAS data types 11 to
  30). Builds kept the scale and offset of the first value only, so the second
  and third read as 0. Build such files again from their sources
  ([#77](https://github.com/solomonsealed/copc-go/pull/77)).
- **Grids from files whose WKT is in an extended VLR.** `copc rasterize` wrote
  them without a CRS. `copc translate` and `build.Run` refused such files, and
  take them now ([#79](https://github.com/solomonsealed/copc-go/pull/79)).

## Before you upgrade

- **`MaxDecodedBytes` counts more.** The decompressor's models count too, past
  8 MiB for each goroutine, because a small crafted file could make them take
  gigabytes. With thousands of extra bytes per point, a read under a small
  limit can be refused, or use fewer goroutines
  ([#78](https://github.com/solomonsealed/copc-go/pull/78)).
- **More requests at once.** Queries and chunk reads make at least 6 requests
  at a time while they decode, also with a `Concurrency` of 1. Set the new
  `Options.Requests` to spare a server
  ([#87](https://github.com/solomonsealed/copc-go/pull/87)).
- **`File.Validate`** returns the error of its context when that ends, not a
  report with errors that the file doesn't have. With `deep` it checks nodes in
  parallel, which takes more memory. A `Concurrency` of 1 checks one at a time,
  as before ([#82](https://github.com/solomonsealed/copc-go/pull/82)).
- **`grid.Grid`** takes memory as points reach its cells. Its slices cover the
  whole frame only after `Finish`
  ([#91](https://github.com/solomonsealed/copc-go/pull/91)).
- **Points whose GPS time is NaN** come first in their node in a COPC file, and
  no longer disturb the order of the others
  ([#88](https://github.com/solomonsealed/copc-go/pull/88)).

## Fixes

- `build.Run` and `copc translate` accept files whose extra bytes differ only
  in the recorded minimum and maximum, as laspy's do
  ([#80](https://github.com/solomonsealed/copc-go/pull/80)).
- `copc translate` removes its temporary files when it is interrupted. Earlier
  versions left `.copc-build-*` folders and `*.tmp-*` files beside the output.
  You can delete them if no translate is running
  ([#81](https://github.com/solomonsealed/copc-go/pull/81)).
- `grid.New` and `grid.NewTerrain` refuse a frame with more cells than an
  `int64` holds. They panicked, or returned a grid without cells
  ([#83](https://github.com/solomonsealed/copc-go/pull/83)).
- `Reader.ChunkTable`, `EVLRs`, `Chunks` and `ReadAll` no longer wait past
  their own deadline for another caller's read
  ([#86](https://github.com/solomonsealed/copc-go/pull/86)).
- `ReadAll` reads files that have a NaN as a scale or offset
  ([#96](https://github.com/solomonsealed/copc-go/pull/96)).

## Faster

| | Before | Now |
| --- | --- | --- |
| The README's query over the internet, with one goroutine ([#87](https://github.com/solomonsealed/copc-go/pull/87)) | 5 to 6 s | 2 to 3 s |
| Requests in a row to find the nodes of a large box in 364 million points ([#90](https://github.com/solomonsealed/copc-go/pull/90)) | up to 97 | two rounds of a few |
| Hierarchy pages written for a file of that size ([#97](https://github.com/solomonsealed/copc-go/pull/97)) | 1,485 | 5 |
| Memory of `ReadAll` for a LAZ file of 10.65 million points ([#96](https://github.com/solomonsealed/copc-go/pull/96)) | 818 MB | 450 MB |
| `ReadAll` of a LAS file of 4 million points ([#96](https://github.com/solomonsealed/copc-go/pull/96)) | 0.59 s | 0.16 s |
| Memory held by the answer of a small query, 4,870 points ([#89](https://github.com/solomonsealed/copc-go/pull/89)) | 5.7 MB | 0.05 MB |
| Requests to open a LAZ file and find its chunks ([#99](https://github.com/solomonsealed/copc-go/pull/99)) | 5 or 6 | 2 or 3 |

- Decoding LAZ takes about 30% less CPU time for formats 0 to 5, and 25 to 45%
  less for formats 6 to 10
  ([#102](https://github.com/solomonsealed/copc-go/pull/102),
  [#100](https://github.com/solomonsealed/copc-go/pull/100)).
- Building a COPC file takes about a third less CPU time
  ([#88](https://github.com/solomonsealed/copc-go/pull/88)).
- `copc rasterize` reads its input once if the header has the right bounds,
  which saves about 40% of the CPU time for LAZ and half of the download. With
  `-classes`, `-bounds` or `-query-resolution` it still reads twice
  ([#91](https://github.com/solomonsealed/copc-go/pull/91)). Adding a point to
  a grid takes about half the time, unless it bins
  ([#85](https://github.com/solomonsealed/copc-go/pull/85)).
- `Reader.Chunks` reads and decodes the next chunks while its caller works on
  one ([#98](https://github.com/solomonsealed/copc-go/pull/98)).

## New

`las.ExtraDim.Rest` for the second and third values of a pair or triple,
`Reader.WKT` and `File.WKT`, `Options.Requests` and `laz.VLR.ModelBytes`.

# v0.1.0

## Highlights

- Read LAS, LAZ and COPC point clouds from local files and zarr-go stores,
  query selected spatial bounds, resolutions and fields, and build COPC
  files with bounded planned memory.
- Grid points with explicit point placement and write COGs through the
  separately installable `gridcog` module, which uses geotiff-go v0.1.0.
- Finish HTTP and S3 reads using object sizes, including LAZ and EVLR reads
  that reach EOF. Requires Go 1.26 and zarr-go v0.3.0.
- The Worker example sets explicit query limits, runs queries in turns, and
  applies a per-query deadline. Local simulated R2 checks cover recovery
  after a stalled read. A [bounded staging pilot](examples/worker/pilot/README.md)
  measured real R2 latency, CPU, reads and bytes and verified recovery after
  a deliberately stalled await and client disconnect. Total isolate memory
  and naturally stuck R2 I/O remain open in [#10](https://github.com/solomonsealed/copc-go/issues/10).

## Compatibility verification

The [consistency guide](consistency/README.md) enumerates recorded and live
reference versions and coverage. CI's live suite builds copcverify at
`c7d8c5ac41e3d300b93ecc02ae94a71975e81ac9` and runs it along with
copc-validator 0.4.5. Offline replay checks the recorded answers, including
the precise bytes of the seven validated builds.

The public-file checks below passed on the dependency commit
`e4c0f8df039359f6f192bdfa15b3cfae1facd52b` from
[#35](https://github.com/solomonsealed/copc-go/pull/35), with Go 1.26.12
on Linux amd64 and zarr-go v0.3.0. The reference environment was PDAL 2.10.2,
python-pdal 3.5.5, Python 3.14.10, laspy 2.7.0, lazrs 0.8.2, LASzip 3.5.0,
NumPy 2.5.4, Node 22.23.3, copc-validator 0.4.5 and the pinned copcverify.

| Test | Result |
| --- | --- |
| `TestAutzenQueries` | 40 random queries on 278 nodes matched PDAL's point multisets. The full 10,653,336-point file matched `readers.las`. |
| `TestRemoteCOPC` | Six queries per object matched PDAL over HTTP. Autzen required 46 requests and 25.0 MB, Sofi 21 requests and 9.1 MB, and Millsite 29 requests and 12.1 MB. |
| `Test3DEPQueries` | 30 random queries of the 4,418,657-point Virginia tile, with 307 nodes, matched PDAL. |
| `TestPublicBuild` | Both builds preserved the exact input point multisets, passed 10 random query comparisons each, and passed copcverify and copc-validator's deep checks. |

The public build test also ran with fresh PDAL `writers.copc` reference
files. The Autzen build yielded 257 nodes and cumulative point-count ratios
of 1.03, 0.81, 0.86, 1.13, 1.01 and 1.00 by level. The 3DEP build yielded
99 nodes and ratios of 1.02, 0.83, 1.17, 1.27 and 1.00. All were within the
test's 0.70–1.30 bounds. copc-validator reported one warning for Autzen's
8-bit RGBI sample values. It reported zero failures on either file and zero
warnings for 3DEP.

### Reproduce the public run

Use the existing [live test setup](consistency/README.md#running), including
copcverify and copc-validator. Place these files under `consistency/out/public`.

| File | SHA-256 |
| --- | --- |
| [autzen-classified.copc.laz](https://s3.amazonaws.com/hobu-lidar/autzen-classified.copc.laz) | `db2d56cdfa058bffccdc5d6019dae2fc9c6a551df10a5523c06c76a3e25a27fa` |
| [autzen.laz](https://s3.amazonaws.com/hobu-lidar/autzen.laz) | `944b947501156e45df1b3b9d25bc1dc04ff5ef377e7e169576ba59231c2896ba` |
| `3dep.copc.laz`, the [Virginia 3DEP tile](https://planetarycomputer.microsoft.com/api/stac/v1/collections/3dep-lidar-copc/items/USGS_LPC_VA_SouthamptonHenricoWMBG_2019_B19_18sth355135) | `86f550c5acbec48d55a9fa8377c6bf16cf3ce914477b75772654c006ee90e1ed` |

The remote comparisons also read `sofi.copc.laz` and `millsite.copc.laz`
under `https://s3.amazonaws.com/hobu-lidar/`. Generate the two reference
builds for the density comparison in the optional study directory.

```sh
mkdir -p consistency/out/study
pdal translate consistency/out/public/autzen.laz consistency/out/study/autzen.pdal.copc.laz \
  --writer writers.copc --writers.copc.threads=4
pdal translate consistency/out/public/3dep.copc.laz consistency/out/study/3dep.pdal.copc.laz \
  --writer writers.copc --writers.copc.threads=4
GOWORK=off COPC_PYTHON=.venv/bin/python COPCVERIFY=/path/to/copcverify COPC_PUBLIC_LIVE=1 \
  go test ./consistency/ -count=1 -v -timeout 45m \
  -run '^(TestAutzenQueries|TestRemoteCOPC|Test3DEPQueries|TestPublicBuild)$'
```

## Remaining release steps

Confirm default-branch CI on the commit to be tagged, including live
consistency. Publish the root v0.1.0 tag and release notes. The nested
`gridcog` module now requires geotiff-go v0.1.0. Once the root release is available, update
`gridcog` to require copc-go v0.1.0, verify its installation from another
module, and tag `gridcog/v0.1.0`.
