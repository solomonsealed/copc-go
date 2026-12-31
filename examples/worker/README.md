# A COPC query in a Cloudflare Worker

A Worker, in Go, that answers queries from an R2 bucket: only the hierarchy pages and
node chunks a query reaches are read, up to six ranges at once, and nodes decode one
after another in the single thread a Worker has.

```sh
npm install
./build.sh
npx wrangler r2 object put copc-files/autzen.copc.laz --file autzen.copc.laz --local
npx wrangler dev --local
curl 'http://localhost:8787/query?key=autzen.copc.laz&minx=637000&miny=851000&maxx=638000&maxy=852000&resolution=1'
```

```json
{"points":659424,"classification":{"0":169429,"2":468513,"5":5931,"6":12179,...},"min_z":415.49,"max_z":598.15,"requests":22,"bytes_read":16912765,"ms":1658,"memory_bytes":46006272}
```

To reproduce the size job, use Go 1.26.12: run `GOTOOLCHAIN=go1.26.12 ./build.sh`
from this directory. The script reports the Go version that built the Wasm
and copies `wasm_exec.js` from that same toolchain. The root module still
accepts the Go version specified in `go.mod`.

That answer came from Cloudflare's own runtime, workerd, with wrangler's simulation of
R2 on an Apple M1: 659,424 points, the count PDAL's `readers.copc` gives for the same
bounds and resolution, from 17 MB of an 81 MB file. To find them, the query decodes X, Y,
Z and classification for the 1.4 million points of the nodes it reaches. The module is
8.8 MB, 2.4 MB gzipped.

The example requires the Workers Paid plan when deployed. Its
`cpu_ms = 300000` setting raises the CPU allowance above the Paid default of
30 seconds. The example queries take more CPU time than the Free plan
allows. [Cloudflare Workers limits](https://developers.cloudflare.com/workers/platform/limits/)

## Memory

A Worker has 128 MB for the module, Go and JavaScript together. Go can't recover from
running out of it, and WebAssembly never gives memory back once it has taken it. So the
Worker sets every limit of `copc.Options`, and refuses a query before decoding anything if
it would pass them: `MAX_POINTS`, 5 million by default, and `MAX_DECODED_BYTES`, 32 MiB of
columns, records and the decompressor's models past 8 MiB. Past 32 MiB, Go collects garbage
sooner than it would by default. And `worker.mjs` has queries take turns.

Measured locally, where `memory_bytes` is what Go has taken from the Worker:

| query | decodes | answer | Go's memory |
|---|---|---|---|
| the one above | 1.4 million points, 20 MiB | in 1.7 s | 44 MiB |
| a square 1,500 feet across, at the same resolution | 2.2 million points, 30 MiB | in 2.6 s | 52 MiB |
| a square 2,000 feet across | would be 4.4 million points, 57 MiB | refused in 11 ms | |
| the whole file | would be 10.7 million points | refused in 7 ms, by `MAX_POINTS` | |
| six of the first at once | 1.4 million points each, in turn | each in 1.6 s, the last after 9.9 s | 52 MiB |

Without turns, five queries at once took Go to 105 MiB. With Go's default garbage
collection, the first query repeated took it to 67 MiB.

## Query deadlines

A waiting query polls a timer of its own because workerd cancels a request
that waits only on another one. Once Go starts the query, it has a 25-second
deadline. Set `MAX_QUERY_MILLIS` to a value from 1 to 25000 in `[vars]` to
shorten it. A stalled R2 read returns HTTP 504 and releases the next query.
`ctx.waitUntil` lets an active query reach its deadline if its client leaves.
The deadline stops Go from waiting on an outstanding read. The R2 `get()`
API does not accept an abort signal, so this does not guarantee that the
backend operation itself was canceled. [R2 binding reference](https://developers.cloudflare.com/workers/runtime-apis/bindings/r2/#r2getoptions)

After `npm install`, run `npm test` here to exercise the deadline in local
workerd. The test injects a pending R2 `get` and a late response-body failure. A
concurrent query waits for the stalled query to time out. Both timeout cases
are followed by successful reads of a checked-in COPC fixture in simulated
R2. CI runs the same test in the Worker size workflow.

## Local measurement rehearsal

The public [Autzen COPC](https://s3.amazonaws.com/hobu-lidar/autzen-classified.copc.laz)
file used in the comparison suite has 81,123,042 bytes. Supply a local copy to
the bounded measurement script:

```sh
GOTOOLCHAIN=go1.26.12 npm run measure -- /path/to/autzen-classified.copc.laz
```

The script verifies the file's SHA-256 and uploads it to an ephemeral simulated
R2 binding in workerd. It runs the queries below, checks the expected point
counts and the reasons for the refusals, then disposes the local runtime. It
also asks the simulated binding for two bytes starting at the last byte of the
file and compares the returned byte with the source. Each query reports its
wall time and, on success, the Worker response with bytes, requests, Go's memory
and in-handler time. No Cloudflare credentials are needed.

One run with Worker revision `47b4ca9`, Go 1.26.12, Node 22.23.3, and workerd
1.20261019.1 on Linux amd64 gave the following results. All square queries start
at (637000, 851000) and have resolution 1. The 1,500-foot square here reached
2,777,735 points before bounding-box filtering, so it was refused.

| Query | Result | Wall time | Go memory |
|---|---|---:|---:|
| 1,000 ft | 659,424 points | 2.55 s | 35.4 MiB |
| 1,250 ft | 1,008,704 points | 3.29 s | 42.9 MiB |
| 1,500 ft | decoded-byte limit | 14 ms | |
| 2,000 ft | decoded-byte limit | 10 ms | |
| Whole file | point limit | 10 ms | |
| Six 1,000 ft queries at once | 659,424 points each | last after 15.03 s | 48.4 MiB peak |
| Two-byte range crossing EOF | correct last byte | | |

The local matrix uses the existing default limits, including the 25-second
query deadline, 5 million points and 32 MiB of decoded columns and records.

## Deployment measurements

The [bounded staging pilot](pilot/README.md) on 2026-12-18 exercised the
example Worker against real R2. The 1,000-foot query returned 659,424 points
in 5.89 seconds at the client, with 1.905 seconds of Worker CPU time. The
1,250-foot query returned 1,008,704 points, with 2.290 seconds of CPU time.
All six concurrent queries succeeded in one isolate (last after 23.27 s).
The actual R2 range crossing EOF returned the expected final byte.

After intentionally delaying a real read's promise to Go and disconnecting
the client, the live Worker reached its deadline and served a successful
query in the same isolate. No memory- or CPU-limit outcomes were observed,
and Go's reported memory peaked at 48.4 MiB. Cloudflare now exposes
invocation-end isolate memory metrics, but the two historical queries for
the removed pilot returned no rows. Numeric isolate memory and naturally
stuck backend R2 I/O remain unmeasured. The pilot and its data were deleted
immediately after the measurements. See the linked pilot for commands,
operation counts, the [memory readout procedure](pilot/README.md#isolate-memory-telemetry)
and the deployment/cleanup record.
