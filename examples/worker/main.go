//go:build js && wasm

// Command worker is a Cloudflare Worker, written in Go, that answers COPC queries
// from an R2 bucket: only the hierarchy pages and node chunks a query reaches are
// read, a few ranges at once, and nodes are decoded one after another.
//
//	GET /query?key=autzen.copc.laz&minx=637000&miny=851000&maxx=638000&maxy=852000&resolution=1
//
// It answers with what it found: the count of points by classification and the
// range of their elevations, in JSON, as a stand-in for what a real application
// would do with the columns.
//
// A Worker has 128 MB for the module, the Go runtime and JavaScript together, and Go
// can't recover from running out of memory, so every limit of copc.Options is set
// here, and worker.mjs has queries take turns. A query that would decode too much is
// refused before it decodes anything.
//
// Configuration (wrangler.toml):
//
//	COPC_BUCKET        R2 bucket binding holding the files
//	MAX_POINTS         the most points a query may decode (default 5000000)
//	MAX_DECODED_BYTES  the most memory a query may decode them into (default 33554432)
//	MAX_QUERY_MILLIS   the deadline after a query takes its turn (default 25000)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"syscall/js"
	"time"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
)

// Leave time for the handler to finish within the 30-second waitUntil window.
const maxQueryTimeoutMillis = 25_000

var (
	jsObject     = js.Global().Get("Object")
	jsUint8Array = js.Global().Get("Uint8Array")
	jsPromise    = js.Global().Get("Promise")
	jsResponse   = js.Global().Get("Response")
)

// await blocks the goroutine until a promise settles. It must not run inside a
// js.FuncOf callback.
func await(ctx context.Context, promise js.Value) (js.Value, error) {
	// Settle the race on cancellation before releasing Go's callbacks. The original
	// promise can remain pending or settle after this query has finished.
	var cancel js.Value
	executor := js.FuncOf(func(_ js.Value, args []js.Value) any {
		cancel = args[0]
		return nil
	})
	canceled := jsPromise.New(executor)
	executor.Release()
	race := jsPromise.Call("race", []any{promise, canceled})

	type result struct {
		v   js.Value
		err error
	}
	ch := make(chan result, 1)
	onOK := js.FuncOf(func(_ js.Value, args []js.Value) any {
		ch <- result{v: args[0]}
		return nil
	})
	onErr := js.FuncOf(func(_ js.Value, args []js.Value) any {
		ch <- result{err: errors.New(js.Global().Get("String").Invoke(args[0]).String())}
		return nil
	})
	race.Call("then", onOK, onErr)
	defer onOK.Release()
	defer onErr.Release()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		cancel.Invoke()
		<-ch
		return js.Undefined(), ctx.Err()
	}
}

// r2Store reads an R2 bucket binding as a zarr-go store.
type r2Store struct {
	bucket js.Value
	// requests and bytes count what queries read, for the answer.
	mu       sync.Mutex
	requests int
	bytes    int
}

func (s *r2Store) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	opts := jsObject.New()
	if !r.IsFull() {
		rng := jsObject.New()
		if r.Offset < 0 {
			rng.Set("suffix", -r.Offset)
		} else {
			rng.Set("offset", r.Offset)
			if r.Length > 0 {
				rng.Set("length", r.Length)
			}
		}
		opts.Set("range", rng)
	}
	obj, err := await(ctx, s.bucket.Call("get", key, opts))
	if err != nil {
		return nil, false, fmt.Errorf("r2: get %s: %w", key, err)
	}
	if obj.IsNull() {
		return nil, false, nil
	}
	buf, err := await(ctx, obj.Call("arrayBuffer"))
	if err != nil {
		return nil, true, fmt.Errorf("r2: read %s: %w", key, err)
	}
	u8 := jsUint8Array.New(buf)
	out := make([]byte, u8.Get("byteLength").Int())
	js.CopyBytesToGo(out, u8)
	s.mu.Lock()
	s.requests++
	s.bytes += len(out)
	s.mu.Unlock()
	return out, true, nil
}

// answer is what a query returns.
type answer struct {
	Points         int            `json:"points"`
	Classification map[string]int `json:"classification"`
	MinZ           float64        `json:"min_z"`
	MaxZ           float64        `json:"max_z"`
	Requests       int            `json:"requests"`
	BytesRead      int            `json:"bytes_read"`
	Millis         int64          `json:"ms"`
	// MemoryBytes is the memory Go has taken from the Worker, which it never gives back.
	MemoryBytes uint64 `json:"memory_bytes"`
}

func float(q url.Values, name string, fallback float64) (float64, error) {
	s := q.Get(name)
	if s == "" {
		return fallback, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

// setting returns a number from the environment, or fallback if it is not set.
func setting(env js.Value, name string, fallback uint64) (uint64, error) {
	v := env.Get(name)
	if v.Type() != js.TypeString {
		return fallback, nil
	}
	n, err := strconv.ParseUint(v.String(), 10, 63)
	if err != nil {
		return 0, fmt.Errorf("%s in wrangler.toml: %w", name, err)
	}
	return n, nil
}

// options returns the limits of a query. A query holds the columns of every point it
// decodes, one node's records at a time, requests of up to 8 MiB together, and the
// hierarchy pages it reads; the header and VLRs stay small.
func options(env js.Value) (*copc.Options, error) {
	points, err := setting(env, "MAX_POINTS", 5_000_000)
	if err != nil {
		return nil, err
	}
	decoded, err := setting(env, "MAX_DECODED_BYTES", 32<<20)
	if err != nil {
		return nil, err
	}
	return &copc.Options{
		MaxHeaderBytes:    1 << 20,
		MaxHierarchyPages: 1 << 14,
		MaxPageBytes:      4 << 20,
		MaxHierarchyBytes: 8 << 20,
		MaxChunkBytes:     8 << 20,
		MaxChunks:         1 << 16,
		MaxPoints:         points,
		MaxChunkPoints:    1 << 20,
		MaxDecodedBytes:   int64(decoded),
		Concurrency:       1,
		Requests:          6, // the most that a Worker may wait for
		MaxRequestBytes:   4 << 20,
	}, nil
}

func query(ctx context.Context, env js.Value, q url.Values) (*answer, error) {
	bucket := env.Get("COPC_BUCKET")
	if bucket.Type() != js.TypeObject {
		return nil, errors.New("the COPC_BUCKET binding is missing (check wrangler.toml)")
	}
	key := q.Get("key")
	if key == "" {
		return nil, errors.New("key is required")
	}
	opts, err := options(env)
	if err != nil {
		return nil, err
	}
	store := &r2Store{bucket: bucket}
	start := time.Now()
	f, err := copc.Open(ctx, store, key, opts)
	if err != nil {
		return nil, err
	}
	var b las.Bounds
	values := []struct {
		name string
		dst  *float64
		def  float64
	}{
		{"minx", &b.MinX, math.Inf(-1)}, {"miny", &b.MinY, math.Inf(-1)}, {"minz", &b.MinZ, math.Inf(-1)},
		{"maxx", &b.MaxX, math.Inf(1)}, {"maxy", &b.MaxY, math.Inf(1)}, {"maxz", &b.MaxZ, math.Inf(1)},
	}
	for _, v := range values {
		if *v.dst, err = float(q, v.name, v.def); err != nil {
			return nil, err
		}
	}
	resolution, err := float(q, "resolution", 0)
	if err != nil {
		return nil, err
	}
	p, err := f.Query(ctx, copc.Query{Bounds: b, Resolution: resolution, Fields: las.XYZ | las.Classification})
	if err != nil {
		return nil, err
	}
	a := &answer{Points: p.Len(), Classification: map[string]int{}, MinZ: math.Inf(1), MaxZ: math.Inf(-1)}
	for i := range p.Len() {
		a.Classification[strconv.Itoa(int(p.Classification[i]))]++
		z := p.RealZ(i)
		a.MinZ, a.MaxZ = min(a.MinZ, z), max(a.MaxZ, z)
	}
	if a.Points == 0 {
		a.MinZ, a.MaxZ = 0, 0
	}
	a.Requests, a.BytesRead = store.requests, store.bytes
	a.Millis = time.Since(start).Milliseconds()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	a.MemoryBytes = m.Sys
	return a, nil
}

func respond(status int, body any) js.Value {
	data, err := json.Marshal(body)
	if err != nil {
		data = []byte(`{"error":"could not encode the answer"}`)
		status = 500
	}
	init := jsObject.New()
	init.Set("status", status)
	headers := jsObject.New()
	headers.Set("content-type", "application/json")
	init.Set("headers", headers)
	return jsResponse.New(string(data)+"\n", init)
}

func handle(request, env js.Value) js.Value {
	u, err := url.Parse(request.Get("url").String())
	if err != nil || u.Path != "/query" {
		return respond(404, map[string]string{"error": "try /query?key=...&minx=...&resolution=..."})
	}
	timeout, err := setting(env, "MAX_QUERY_MILLIS", maxQueryTimeoutMillis)
	if err != nil {
		return respond(500, map[string]string{"error": err.Error()})
	}
	if timeout == 0 || timeout > maxQueryTimeoutMillis {
		return respond(500, map[string]string{"error": "MAX_QUERY_MILLIS must be between 1 and 25000"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Millisecond)
	defer cancel()
	a, err := query(ctx, env, u.Query())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return respond(504, map[string]string{"error": "query deadline exceeded"})
	}
	if err != nil {
		return respond(400, map[string]string{"error": err.Error()})
	}
	return respond(200, a)
}

func main() {
	// Go would let its heap grow to twice what is live before collecting garbage, and
	// a Worker never gets that memory back: past this, it collects sooner.
	debug.SetMemoryLimit(32 << 20)
	js.Global().Set("__goWorkerFetch", js.FuncOf(func(_ js.Value, args []js.Value) any {
		request, env := args[0], args[1]
		var executor js.Func
		executor = js.FuncOf(func(_ js.Value, p []js.Value) any {
			resolve := p[0]
			executor.Release()
			go func() { resolve.Invoke(handle(request, env)) }()
			return nil
		})
		return jsPromise.New(executor)
	}))
	select {}
}
