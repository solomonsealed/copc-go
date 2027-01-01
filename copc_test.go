package copc_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// countStore counts requests, and can send less than asked for or fail.
type countStore struct {
	zarr.Store
	requests atomic.Int64
	bytes    atomic.Int64
	short    bool
	fail     error
}

func (s *countStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if s.fail != nil {
		return nil, false, s.fail
	}
	data, ok, err := s.Store.Get(ctx, key, r)
	s.requests.Add(1)
	s.bytes.Add(int64(len(data)))
	if s.short && len(data) > 1 {
		data = data[:len(data)-1]
	}
	return data, ok, err
}

func header(format uint8) *las.Header {
	return &las.Header{
		VersionMajor: 1, VersionMinor: 4, Format: format, RecordLength: uint16(las.MinRecordLength(format)),
		Scale: [3]float64{0.01, 0.01, 0.01}, GlobalEncoding: las.EncodingWKT, Software: "test",
	}
}

func randomPoints(rng *rand.Rand, format uint8, n int) *las.Points {
	p := las.NewPoints(format, 0, las.All, n)
	for i := range n {
		p.X[i] = int32(rng.IntN(10000))
		p.Y[i] = int32(rng.IntN(10000))
		p.Z[i] = int32(rng.IntN(1000))
		p.GPSTime[i] = float64(i)
		p.ReturnNumber[i], p.NumberOfReturns[i] = 1, 1
	}
	return p
}

// lazFile returns a LAZ file with chunks of the given sizes, variable if not fixed.
func lazFile(t *testing.T, format uint8, chunkSize uint32, sizes []int, evlrs []las.VLR) ([]byte, *las.Points) {
	t.Helper()
	rng := rand.New(rand.NewPCG(1, 2))
	total := 0
	for _, n := range sizes {
		total += n
	}
	p := randomPoints(rng, format, total)
	out := &las.MemoryOutput{}
	w, err := laz.NewWriter(out, header(format), nil, &laz.WriterOptions{ChunkSize: chunkSize, EVLRs: evlrs})
	if err != nil {
		t.Fatal(err)
	}
	records, err := p.Pack(nil, 0, total)
	if err != nil {
		t.Fatal(err)
	}
	size := las.MinRecordLength(format)
	for _, n := range sizes {
		if err := w.WriteRecords(records[:n*size], n); err != nil {
			t.Fatal(err)
		}
		records = records[n*size:]
		if chunkSize == laz.VariableChunkSize {
			if err := w.EndChunk(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Data, p
}

func storeWith(t *testing.T, data []byte) *zarr.MemoryStore {
	t.Helper()
	s := zarr.NewMemoryStore()
	if err := s.Set(context.Background(), "f", data); err != nil {
		t.Fatal(err)
	}
	return s
}

// Every chunk decodes alone from its bytes and point count, in any order, the last one
// included: the traps of laz-rs 0.7.0 and 0.8.3 were in seeking to these boundaries.
func TestChunksAlone(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		format    uint8
		chunkSize uint32
		sizes     []int
	}{
		{"variable", 7, laz.VariableChunkSize, []int{137, 1, 500, 300, 62}},
		{"fixed layered", 6, 100, []int{1000}},
		{"fixed pointwise", 3, 100, []int{950}},
		{"last chunk exactly full", 1, 100, []int{300}},
		{"one point chunks", 8, laz.VariableChunkSize, []int{1, 1, 1, 1}},
	} {
		data, want := lazFile(t, c.format, c.chunkSize, c.sizes, nil)
		st := storeWith(t, data)
		r, err := copc.OpenLAZ(ctx, st, "f", nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		chunks, err := r.ChunkTable(ctx)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		wantRecords, _ := want.Pack(nil, 0, want.Len())
		size := las.MinRecordLength(c.format)
		dec, err := laz.NewDecoder(r.LASzip(), las.All)
		if err != nil {
			t.Fatal(err)
		}
		order := rand.New(rand.NewPCG(3, 4)).Perm(len(chunks))
		for _, i := range order {
			ch := chunks[i]
			bytes := data[ch.Offset : ch.Offset+ch.Size]
			dst := make([]byte, int(ch.Points)*size)
			used, err := dec.DecodeRecords(dst, bytes, int(ch.Points))
			if err != nil {
				t.Errorf("%s: chunk %d: %v", c.name, i, err)
				continue
			}
			if int64(used) != ch.Size {
				t.Errorf("%s: chunk %d took %d of %d bytes", c.name, i, used, ch.Size)
			}
			from := int(ch.FirstPoint) * size
			if string(dst) != string(wantRecords[from:from+len(dst)]) {
				t.Errorf("%s: chunk %d differs", c.name, i)
			}
		}
		// And the reader, front to back.
		all, err := r.ReadAll(ctx, las.All)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := all.Pack(nil, 0, all.Len())
		if string(got) != string(wantRecords) {
			t.Errorf("%s: the file differs", c.name)
		}
	}
}

func TestChunksStopEarly(t *testing.T) {
	ctx := context.Background()
	data, _ := lazFile(t, 6, 100, []int{1000}, nil)
	r, err := copc.OpenLAZ(ctx, storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for p, err := range r.Chunks(ctx, las.XYZ) {
		if err != nil {
			t.Fatal(err)
		}
		n += p.Len()
		break
	}
	if n != 100 {
		t.Errorf("first chunk of %d points", n)
	}
}

func TestLimits(t *testing.T) {
	ctx := context.Background()
	data, _ := lazFile(t, 7, 100, []int{1000}, nil)
	st := storeWith(t, data)
	r, err := copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxPoints: 500})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAll(ctx, las.All); err == nil {
		t.Error("MaxPoints did not stop ReadAll")
	}
	r, err = copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxChunkPoints: 50})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAll(ctx, las.All); err == nil {
		t.Error("MaxChunkPoints did not stop ReadAll")
	}
	r, err = copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxChunkBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAll(ctx, las.All); err == nil {
		t.Error("MaxChunkBytes did not stop ReadAll")
	}
	if _, err := copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxHeaderBytes: 10}); err == nil {
		t.Error("MaxHeaderBytes did not stop OpenLAZ")
	}
}

func TestStoreProblems(t *testing.T) {
	ctx := context.Background()
	data, _ := lazFile(t, 7, 100, []int{500}, nil)
	if _, err := copc.OpenLAZ(ctx, zarr.NewMemoryStore(), "missing", nil); err == nil {
		t.Error("a missing file was accepted")
	}
	boom := errors.New("boom")
	if _, err := copc.OpenLAZ(ctx, &countStore{Store: storeWith(t, data), fail: boom}, "f", nil); !errors.Is(err, boom) {
		t.Errorf("a store's error came back as %v", err)
	}
	// A server that sends less than asked for must not pass unnoticed.
	r, err := copc.OpenLAZ(ctx, storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := r.ChunkTable(ctx)
	if err != nil || len(chunks) == 0 {
		t.Fatal(chunks, err)
	}
	short := &countStore{Store: storeWith(t, data), short: true}
	if r, err := copc.OpenLAZ(ctx, short, "f", nil); err == nil {
		if _, err := r.ReadAll(ctx, las.All); err == nil {
			t.Error("short reads went unnoticed")
		}
	}
	if _, err := copc.OpenLAZ(ctx, storeWith(t, []byte("not a LAS file at all")), "f", nil); !errors.Is(err, las.ErrNotLAS) {
		t.Errorf("not a LAS file: %v", err)
	}
	// A file shorter than the first read still opens.
	out := &las.MemoryOutput{}
	w, err := las.NewWriter(out, header(6), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = copc.OpenLAZ(ctx, storeWith(t, out.Data), "f", nil)
	if err != nil {
		t.Fatalf("a file of %d bytes: %v", len(out.Data), err)
	}
	if p, err := r.ReadAll(ctx, las.All); err != nil || p.Len() != 0 {
		t.Errorf("no points: %v, %v", p, err)
	}
}

// A failure is not for keeps: it may be the network's.
func TestRetryAfterFailure(t *testing.T) {
	ctx := context.Background()
	data, want := lazFile(t, 7, 100, []int{500}, []las.VLR{{UserID: "e", RecordID: 1, Data: []byte("evlr")}})
	st := &countStore{Store: storeWith(t, data)}
	r, err := copc.OpenLAZ(ctx, st, "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("503")
	st.fail = boom
	if _, err := r.ChunkTable(ctx); !errors.Is(err, boom) {
		t.Errorf("ChunkTable: %v", err)
	}
	if _, err := r.EVLRs(ctx); !errors.Is(err, boom) {
		t.Errorf("EVLRs: %v", err)
	}
	if _, err := r.ReadAll(ctx, las.All); !errors.Is(err, boom) {
		t.Errorf("ReadAll: %v", err)
	}
	st.fail = nil
	p, err := r.ReadAll(ctx, las.All)
	if err != nil {
		t.Fatalf("ReadAll, once the store is back: %v", err)
	}
	if p.Len() != want.Len() {
		t.Errorf("%d points", p.Len())
	}
	if e, err := r.EVLRs(ctx); err != nil || len(e) != 1 {
		t.Errorf("EVLRs, once the store is back: %v, %v", e, err)
	}
	// And a good read is kept.
	before := st.requests.Load()
	if _, err := r.ChunkTable(ctx); err != nil {
		t.Fatal(err)
	}
	if st.requests.Load() != before {
		t.Error("the table was read again")
	}
}

// A Reader serves callers at the same time. One that waits for another's read gives up when
// its own context ends, and one that gives up on its read leaves it to those that wait.
func TestWaitForAnotherRead(t *testing.T) {
	data, want := lazFile(t, 7, 100, []int{500}, []las.VLR{{UserID: "e", RecordID: 1, Data: []byte("evlr")}})
	points := int64(binary.LittleEndian.Uint32(data[96:])) // the reads from here on are held
	for _, c := range []struct {
		name string
		read func(context.Context, *copc.Reader) (int, error)
		want int
	}{
		{"ChunkTable", func(ctx context.Context, r *copc.Reader) (int, error) {
			chunks, err := r.ChunkTable(ctx)
			return len(chunks), err
		}, 5},
		{"EVLRs", func(ctx context.Context, r *copc.Reader) (int, error) {
			evlrs, err := r.EVLRs(ctx)
			return len(evlrs), err
		}, 1},
		{"ReadAll", func(ctx context.Context, r *copc.Reader) (int, error) {
			p, err := r.ReadAll(ctx, las.XYZ)
			if err != nil {
				return 0, err
			}
			return p.Len(), nil
		}, want.Len()},
	} {
		gs := &gateStore{Store: storeWith(t, data), gate: make(chan struct{}), held: func(r zarr.ByteRange) bool { return r.Offset >= points }}
		r, err := copc.OpenLAZ(t.Context(), gs, "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			n   int
			err error
		}
		start := func(ctx context.Context) chan result {
			done := make(chan result, 1)
			go func() {
				n, err := c.read(ctx, r)
				done <- result{n, err}
			}()
			return done
		}
		// soon returns what a call gives, which must not take the gate to open.
		soon := func(done chan result) result {
			select {
			case got := <-done:
				return got
			case <-time.After(5 * time.Second):
				return result{err: errors.New("still waiting")}
			}
		}
		reads := func(n int) { // waits until the store has been asked n times
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				gs.mu.Lock()
				got := len(gs.reads)
				gs.mu.Unlock()
				if got >= n {
					return
				}
			}
			t.Errorf("%s: the store was asked fewer than %d times", c.name, n)
		}

		ctx, cancel := context.WithCancel(t.Context())
		first := start(ctx)
		reads(1)
		short, end := context.WithTimeout(t.Context(), 20*time.Millisecond)
		if got := soon(start(short)); !errors.Is(got.err, context.DeadlineExceeded) {
			t.Errorf("%s with a deadline, while another reads: %d, %v", c.name, got.n, got.err)
		}
		end()
		waiting := []chan result{start(t.Context()), start(t.Context())}
		time.Sleep(20 * time.Millisecond) // for both to get there
		cancel()
		if got := soon(first); !errors.Is(got.err, context.Canceled) {
			t.Errorf("%s, cancelled: %d, %v", c.name, got.n, got.err)
		}
		reads(2)
		close(gs.gate)
		for _, done := range waiting {
			if got := soon(done); got.err != nil || got.n != c.want {
				t.Errorf("%s, after another gave up: %d, %v, want %d", c.name, got.n, got.err, c.want)
			}
		}
	}
}

// A limit on a read holds before the bytes come, not after: a file says where its chunk
// table is, and a URL says how large the file is.
func TestReadsStopAtTheirLimit(t *testing.T) {
	ctx := context.Background()
	const prefix = 16 << 10 // what opening a file reads first
	data, _ := lazFile(t, 7, 100, []int{5000}, []las.VLR{{UserID: "e", RecordID: 1, Data: make([]byte, 100000)}})
	st := &countStore{Store: storeWith(t, data)}
	r, err := copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxChunkBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.EVLRs(ctx); err == nil {
		t.Error("100 KB of EVLRs passed a limit of 1 KB")
	}
	if n := st.bytes.Load(); n > prefix+1025 {
		t.Errorf("%d bytes read to find that out", n)
	}
	// Under the limit, the last byte of the file still comes.
	r, err = copc.OpenLAZ(ctx, storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	if e, err := r.EVLRs(ctx); err != nil || len(e) != 1 || len(e[0].Data) != 100000 {
		t.Errorf("EVLRs: %v", err)
	}

	// A read cut off part way says the file exists, as a store does when a range runs
	// past the end of a file. That is no reason to read the whole file.
	rs := &rangeStore{Store: storeWith(t, data), interrupt: func(r zarr.ByteRange) bool { return r.Length == prefix }}
	if _, err := copc.OpenLAZ(ctx, rs, "f", &copc.Options{MaxChunkBytes: 1024}); !errors.Is(err, errInterrupted) {
		t.Errorf("an interrupted first read: %v", err)
	}
	rs.check(t, prefix)
	rs = &rangeStore{Store: storeWith(t, data)}
	r, err = copc.OpenLAZ(ctx, rs, "f", &copc.Options{MaxChunkBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	rs.ranges, rs.interrupt = nil, func(r zarr.ByteRange) bool { return r.Length == 1025 }
	if _, err := r.EVLRs(ctx); !errors.Is(err, errInterrupted) {
		t.Errorf("interrupted EVLRs: %v", err)
	}
	rs.check(t, 1025)

	// A file shorter than the first read still opens, from a store that refuses
	// ranges past the end, and from one that is cut off on the way too.
	p := las.NewPoints(0, 0, las.All, 5)
	out := &las.MemoryOutput{}
	w, err := las.NewWriter(out, header(0), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WritePoints(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) >= prefix {
		t.Fatalf("a file of %d bytes isn't short", len(out.Data))
	}
	for _, interrupt := range []func(zarr.ByteRange) bool{nil, func(r zarr.ByteRange) bool { return r.Length == prefix }} {
		rs = &rangeStore{Store: storeWith(t, out.Data), interrupt: interrupt}
		r, err := copc.OpenLAZ(ctx, rs, "f", nil)
		if err != nil {
			t.Fatalf("a file of %d bytes: %v", len(out.Data), err)
		}
		if p, err := r.ReadAll(ctx, las.All); err != nil || p.Len() != 5 {
			t.Errorf("a file of %d bytes: %v, %v", len(out.Data), p, err)
		}
		rs.check(t, prefix)
	}
}

// A store that refuses a range past the end without saying how long the value is
// still has its files read to the end: single bytes find where they end.
func TestReadToTheEndWithoutASize(t *testing.T) {
	ctx := context.Background()
	evlrs := []las.VLR{{UserID: "e", RecordID: 1, Data: make([]byte, 3000)}}
	withEVLRs, want := lazFile(t, 7, 100, []int{500}, evlrs)
	withTable, _ := lazFile(t, 7, 100, []int{500}, nil)
	for _, untyped := range []bool{false, true} {
		st := &sizelessStore{Store: storeWith(t, withEVLRs), untyped: untyped}
		r, err := copc.OpenLAZ(ctx, st, "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		if e, err := r.EVLRs(ctx); err != nil || len(e) != 1 || len(e[0].Data) != 3000 {
			t.Errorf("untyped %v: EVLRs %v, %v", untyped, e, err)
		}
		r, err = copc.OpenLAZ(ctx, &sizelessStore{Store: storeWith(t, withTable), untyped: untyped}, "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		if p, err := r.ReadAll(ctx, las.All); err != nil || p.Len() != want.Len() {
			t.Errorf("untyped %v: %v, %v", untyped, p, err)
		}
	}
}

// sizelessStore refuses a range past the end of a value with a RangeError that
// doesn't give the value's size, or with an error of no type at all.
type sizelessStore struct {
	zarr.Store
	untyped bool
}

func (s *sizelessStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	data, ok, err := s.Store.Get(ctx, key, r)
	if errors.Is(err, zarr.ErrOutOfRange) {
		err = &zarr.RangeError{Range: r, Size: -1}
		if s.untyped {
			err = errors.New("out of range")
		}
	}
	return data, ok, err
}

var errInterrupted = errors.New("connection reset by peer")

// rangeStore records every range asked of it, and can cut reads off part way: the
// store says the value exists, and gives an error.
type rangeStore struct {
	zarr.Store
	interrupt func(zarr.ByteRange) bool
	mu        sync.Mutex
	ranges    []zarr.ByteRange
}

func (s *rangeStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.mu.Lock()
	s.ranges = append(s.ranges, r)
	s.mu.Unlock()
	if s.interrupt != nil && s.interrupt(r) {
		return nil, true, errInterrupted
	}
	return s.Store.Get(ctx, key, r)
}

// check fails a test if a range had no end or was longer than limit, or if there
// were more than a few dozen of them.
func (s *rangeStore) check(t *testing.T, limit int64) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.ranges {
		if r.Offset >= 0 && (r.Length <= 0 || r.Length > limit) {
			t.Errorf("asked for %v, with a limit of %d", r, limit)
		}
	}
	if len(s.ranges) > 40 {
		t.Errorf("%d requests: %v", len(s.ranges), s.ranges)
	}
}

// Records can be 64 KiB long, so a limit on points says little about memory.
func TestDecodedBytesLimit(t *testing.T) {
	ctx := context.Background()
	h := header(6)
	h.RecordLength = 60000
	vlrs := []las.VLR(nil)
	out := &las.MemoryOutput{}
	w, err := las.NewWriter(out, h, vlrs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRecords(make([]byte, 60000*20), 20); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	st := storeWith(t, out.Data)
	r, err := copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxDecodedBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAll(ctx, las.All); err == nil {
		t.Error("ReadAll of 1.2 MB passed a limit of 1 MB")
	}
	for _, err := range r.Chunks(ctx, las.All) {
		if err == nil {
			t.Error("Chunks of 1.2 MB passed a limit of 1 MB")
		}
		break
	}
	// A batch of uncompressed records keeps to MaxChunkBytes.
	counted := &countStore{Store: st}
	r, err = copc.OpenLAZ(ctx, counted, "f", &copc.Options{MaxChunkBytes: 200000})
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.ReadAll(ctx, las.XYZ)
	if err != nil {
		t.Fatal(err)
	}
	if p.Len() != 20 {
		t.Errorf("%d points", p.Len())
	}
	if _, err := copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxChunkBytes: 100}); err != nil {
		t.Fatal(err)
	} else if r, _ := copc.OpenLAZ(ctx, st, "f", &copc.Options{MaxChunkBytes: 100}); r != nil {
		if _, err := r.ReadAll(ctx, las.XYZ); err == nil {
			t.Error("records of 60 KB passed a limit of 100 bytes")
		}
	}
}

// A query decodes every point's columns, but only one node's records at a time on each
// goroutine, so the limit on decoded memory counts no more.
func TestQueryDecodedBytes(t *testing.T) {
	ctx := context.Background()
	nodes := map[copc.Key]int{}
	for x := range 4 {
		nodes[copc.Key{Level: 1, X: int32(x & 1), Y: int32(x >> 1)}] = 1000
	}
	data, _ := writeNodes(t, nodes, 4096)
	// Columns of X, Y and Z take 12 bytes a point, and records of format 6, 30.
	for _, c := range []struct {
		concurrency int
		limit       int64
		ok          bool
	}{
		{1, 4000*12 + 1000*30, true},
		{1, 4000*12 + 1000*30 - 1, false},
		{2, 4000*12 + 2000*30, true},
		{2, 4000*12 + 1000*30, false},
		{8, 4000*12 + 4000*30, true},
		{8, 4000*12 + 4000*30 - 1, false},
	} {
		f, err := copc.Open(ctx, storeWith(t, data), "f", &copc.Options{MaxDecodedBytes: c.limit, Concurrency: c.concurrency})
		if err != nil {
			t.Fatal(err)
		}
		p, err := f.Query(ctx, copc.Query{Fields: las.XYZ})
		switch {
		case c.ok && err != nil:
			t.Errorf("concurrency %d, limit %d: %v", c.concurrency, c.limit, err)
		case c.ok && p.Len() != 4000:
			t.Errorf("concurrency %d, limit %d: %d points", c.concurrency, c.limit, p.Len())
		case !c.ok && err == nil:
			t.Errorf("concurrency %d: a limit of %d passed", c.concurrency, c.limit)
		}
	}
}

// A LASzip record can list one item thousands of times, and a decoder has models for each:
// 98 MB of them for this file of 6 KB. No writer makes such a record.
func TestModelsLimit(t *testing.T) {
	ctx := context.Background()
	v, err := laz.NewVLR(6, 0, laz.VariableChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := laz.NewEncoder(v)
	if err != nil {
		t.Fatal(err)
	}
	// Four points, one in each scanner channel: a channel has models of its own.
	records := make([]byte, 4*30)
	for i := range 4 {
		records[i*30+15] = byte(i) << 4
	}
	chunk, err := enc.EncodeRecords(nil, records, 4)
	if err != nil {
		t.Fatal(err)
	}
	inv := &las.Inventory{Format: 6}
	inv.AddRecords(records, 4, 30)
	for _, items := range []int{1, 60} {
		// A chunk is the first point, the count, the sizes of the nine layers, and them.
		h, many := header(6), *v
		h.RecordLength *= uint16(items)
		many.Items = slices.Repeat(v.Items, items)
		out := &las.MemoryOutput{}
		w, err := laz.NewWriter(out, h, nil, &laz.WriterOptions{VLR: &many})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WriteChunk(slices.Concat(bytes.Repeat(chunk[:30], items), chunk[30:34],
			bytes.Repeat(chunk[34:70], items), bytes.Repeat(chunk[70:], items)), inv); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			limit int64
			ok    bool
		}{
			{16 << 20, items == 1},
			{1 << 30, true}, // lazrs reads such a file too
		} {
			r, err := copc.OpenLAZ(ctx, storeWith(t, out.Data), "f", &copc.Options{MaxDecodedBytes: c.limit})
			if err != nil {
				t.Fatal(err)
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			p, err := r.ReadAll(ctx, las.XYZ)
			runtime.ReadMemStats(&after)
			if c.ok != (err == nil) || err == nil && p.Len() != 4 {
				t.Errorf("%d items, limit %d: %v", items, c.limit, err)
			}
			if used := after.TotalAlloc - before.TotalAlloc; used > uint64(c.limit) {
				t.Errorf("%d items: a file of %d bytes took %d MB, with a limit of %d MB", items, len(out.Data), used>>20, c.limit>>20)
			}
		}
	}
}

// Thousands of extra bytes are valid, and their models count for each decoder. A read with
// more goroutines than the limit has room for uses fewer.
func TestExtraByteModels(t *testing.T) {
	ctx := context.Background()
	h := header(6)
	h.RecordLength = 2000
	vlrs := []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("WKT\x00")}}
	out := &las.MemoryOutput{}
	w, err := copc.NewWriter(out, h, copc.Info{CenterX: 50, CenterY: 50, CenterZ: 50, HalfSize: 50, Spacing: 1}, &copc.WriterOptions{VLRs: vlrs})
	if err != nil {
		t.Fatal(err)
	}
	for x := range int32(4) {
		if err := w.WriteNode(copc.Key{Level: 1, X: x & 1, Y: x >> 1}, make([]byte, 100*2000), 100); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	v, err := laz.NewVLR(6, 1970, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Columns of X, Y and Z take 12 bytes a point, and models count past 8 MiB.
	models := v.ModelBytes() - 8<<20
	var one uint64 // what a query with one decoder allocates
	for _, c := range []struct {
		concurrency int
		limit       int64
		decoders    uint64 // as many as the limit has room for
	}{
		{1, 400*12 + 100*2000 + models, 1},
		{1, 400*12 + 100*2000 + models - 1, 0},
		{4, 400*12 + 400*2000 + 4*models, 4},
		{4, 400*12 + 100*2000 + models, 1},
		{4, 400*12 + 100*2000 + models - 1, 0},
	} {
		f, err := copc.Open(ctx, storeWith(t, out.Data), "f", &copc.Options{MaxDecodedBytes: c.limit, Concurrency: c.concurrency})
		if err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		p, err := f.Query(ctx, copc.Query{Fields: las.XYZ})
		runtime.ReadMemStats(&after)
		if (c.decoders > 0) != (err == nil) || err == nil && p.Len() != 400 {
			t.Errorf("concurrency %d, limit %d: %v", c.concurrency, c.limit, err)
		}
		used := after.TotalAlloc - before.TotalAlloc
		if one == 0 {
			one = used
		}
		if used > c.decoders*one*3/2 && err == nil {
			t.Errorf("concurrency %d, limit %d: allocated %d bytes, and one decoder takes %d", c.concurrency, c.limit, used, one)
		}
		if err != nil {
			continue
		}
		n := 0
		for p, err := range f.QueryChunks(ctx, copc.Query{Fields: las.XYZ}) {
			if err != nil {
				t.Fatalf("concurrency %d, limit %d: a batch: %v", c.concurrency, c.limit, err)
			}
			n += p.Len()
		}
		for p, err := range f.Reader().Chunks(ctx, las.XYZ) {
			if err != nil {
				t.Fatalf("concurrency %d, limit %d: a chunk: %v", c.concurrency, c.limit, err)
			}
			n += p.Len()
		}
		if n != 800 {
			t.Errorf("concurrency %d, limit %d: %d points in batches and chunks", c.concurrency, c.limit, n)
		}
	}
}

// QueryChunks gives what Query gives, in the same order, a few nodes at a time.
func TestQueryChunks(t *testing.T) {
	ctx := context.Background()
	nodes := map[copc.Key]int{copc.RootKey: 30}
	for x := range 4 {
		for y := range 4 {
			for z := range 4 {
				nodes[copc.Key{Level: 2, X: int32(x), Y: int32(y), Z: int32(z)}] = 10 + x + 4*y + 16*z
			}
		}
	}
	data, _ := writeNodes(t, nodes, 4096)
	full, err := copc.Open(ctx, storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Columns and records of all fields take 62 bytes a point: a limit of 10,000 bytes
	// holds a few nodes at once, and not all of them.
	for _, opts := range []*copc.Options{nil, {Concurrency: 1}, {MaxDecodedBytes: 10000}} {
		f, err := copc.Open(ctx, storeWith(t, data), "f", opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []copc.Query{
			{},
			{Fields: las.XYZ | las.Classification},
			{Fields: las.Intensity, Bounds: las.Bounds{MinX: 10, MinY: 20, MinZ: 0, MaxX: 70, MaxY: 60, MaxZ: 80}},
			{Resolution: 1},
		} {
			want, err := full.Query(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			reached, err := full.Nodes(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			got := las.NewPoints(want.Format, 0, want.Fields, 0)
			batches := 0
			for p, err := range f.QueryChunks(ctx, q) {
				if err != nil {
					t.Fatal(err)
				}
				if err := got.AppendPoints(p); err != nil {
					t.Fatal(err)
				}
				batches++
			}
			a, err := got.Pack(nil, 0, got.Len())
			if err != nil {
				t.Fatal(err)
			}
			b, err := want.Pack(nil, 0, want.Len())
			if err != nil {
				t.Fatal(err)
			}
			if got.Fields != want.Fields || !bytes.Equal(a, b) {
				t.Errorf("%+v, %+v: %d points in %d batches, and Query has %d", opts, q, got.Len(), batches, want.Len())
			}
			if opts != nil && len(reached) > 4 && batches < 2 {
				t.Errorf("%+v, %+v: %d batches", opts, q, batches)
			}
		}
	}
	// Large nodes come fewer at a time: with one goroutine, no more than 200,000 points.
	large, _ := writeNodes(t, map[copc.Key]int{{Level: 1}: 120000, {Level: 1, X: 1}: 120000, {Level: 1, Y: 1}: 120000}, 4096)
	f, err := copc.Open(ctx, storeWith(t, large), "f", &copc.Options{Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for p, err := range f.QueryChunks(ctx, copc.Query{Fields: las.XYZ}) {
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, p.Len())
	}
	if !slices.Equal(sizes, []int{120000, 120000, 120000}) {
		t.Errorf("batches of %v points", sizes)
	}
	// A node larger than the limit fails as it does in Query.
	f, err = copc.Open(ctx, storeWith(t, data), "f", &copc.Options{MaxDecodedBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range f.QueryChunks(ctx, copc.Query{}) {
		if err == nil {
			t.Error("a node larger than the limit was read")
		}
		break
	}
}

func TestChunkCountLimit(t *testing.T) {
	ctx := context.Background()
	data, _ := lazFile(t, 7, 10, []int{500}, nil)
	r, err := copc.OpenLAZ(ctx, storeWith(t, data), "f", &copc.Options{MaxChunks: 5})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ChunkTable(ctx); err == nil {
		t.Error("50 chunks passed a limit of 5")
	}
}

// LAS 1.4 lets the WKT record be an EVLR, after the points. WKT finds it there without
// reading the other EVLRs' data, which can be gigabytes of waveforms.
func TestWKTInEVLR(t *testing.T) {
	ctx := context.Background()
	record := func(wkt string) las.VLR {
		return las.VLR{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte(wkt + "\x00")}
	}
	waves := las.VLR{UserID: las.SpecUserID, RecordID: 65535, Data: make([]byte, 1<<20)}
	for _, c := range []struct {
		name        string
		vlrs, evlrs []las.VLR
		change      func(file []byte) []byte
		crs, wkt    string // what CRS and WKT return
		requests    int64  // of WKT
		fails       bool
	}{
		{name: "in a VLR", vlrs: []las.VLR{record("a")}, evlrs: []las.VLR{waves}, crs: "a", wkt: "a"},
		{name: "in an EVLR", evlrs: []las.VLR{record("b")}, wkt: "b", requests: 2},
		{name: "after waveforms", evlrs: []las.VLR{waves, record("b")}, wkt: "b", requests: 3},
		{name: "in both", vlrs: []las.VLR{record("a")}, evlrs: []las.VLR{record("b")}, crs: "a", wkt: "a"},
		{name: "in neither", evlrs: []las.VLR{waves}, requests: 1},
		{name: "without EVLRs"},
		{name: "fewer EVLRs than the header says", evlrs: []las.VLR{waves}, requests: 2, change: func(file []byte) []byte {
			file[243] = 5
			return file
		}},
		{name: "cut short", evlrs: []las.VLR{record("b")}, requests: 2, fails: true, change: func(file []byte) []byte {
			return file[:len(file)-1]
		}},
		{name: "past the end", evlrs: []las.VLR{record("b")}, requests: 1, fails: true, change: func(file []byte) []byte {
			file[238]++ // of the first EVLR's offset
			return file
		}},
		{name: "more EVLRs than anybody writes", evlrs: append(make([]las.VLR, 2000), record("b")), requests: 1000, fails: true},
	} {
		out := &las.MemoryOutput{}
		w, err := las.NewWriter(out, header(6), c.vlrs, c.evlrs)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WritePoints(las.NewPoints(6, 0, las.All, 10)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if c.change != nil {
			out.Data = c.change(out.Data)
		}
		st := &countStore{Store: storeWith(t, out.Data)}
		r, err := copc.OpenLAZ(ctx, st, "f", nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		requests, read := st.requests.Load(), st.bytes.Load()
		wkt, err := r.WKT(ctx)
		if r.CRS() != c.crs || wkt != c.wkt || (err != nil) != c.fails {
			t.Errorf("%s: CRS %q, and WKT %q, %v", c.name, r.CRS(), wkt, err)
		}
		if n := st.requests.Load() - requests; n != c.requests {
			t.Errorf("%s: %d requests, want %d", c.name, n, c.requests)
		}
		if n := st.bytes.Load() - read; n > 60*c.requests {
			t.Errorf("%s: read %d bytes in %d requests", c.name, n, c.requests)
		}
	}
}

// A writer that revises the coordinate reference system of a file marks the VLR as
// superseded and appends the new one as an EVLR. The file is as good a COPC file as before.
func TestValidateWKTInEVLR(t *testing.T) {
	ctx := context.Background()
	vlrs := []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("old\x00")}}
	evlrs := []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("new\x00")}}
	for _, c := range []struct {
		evlrs []las.VLR
		wkt   string
		want  []string
	}{{evlrs, "new", nil}, {nil, "", []string{"no WKT record"}}} {
		out := &las.MemoryOutput{}
		w, err := copc.NewWriter(out, header(6), copc.Info{CenterX: 50, CenterY: 50, CenterZ: 50, HalfSize: 50, Spacing: 1}, &copc.WriterOptions{VLRs: vlrs, EVLRs: c.evlrs})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WriteNode(copc.RootKey, make([]byte, 30), 1); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		superseded, _ := las.AppendVLR(nil, las.VLR{UserID: las.SpecUserID, RecordID: 7, Data: vlrs[0].Data})
		copy(out.Data[bytes.Index(out.Data, []byte(las.ProjectionUserID))-2:], superseded)
		f, err := copc.Open(ctx, storeWith(t, out.Data), "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		if wkt, err := f.WKT(ctx); err != nil || wkt != c.wkt || f.CRS() != "" {
			t.Errorf("WKT %q, %v, and CRS %q", wkt, err, f.CRS())
		}
		if rep, err := f.Validate(ctx, true); err != nil || !slices.Equal(rep.Errors, c.want) {
			t.Errorf("with WKT %q: %v, %+v", c.wkt, err, rep)
		}
	}
}

// octants returns a COPC file of the eight nodes of level 1, in the order of their keys,
// with n points each. change can spoil a node's points.
func octants(t *testing.T, n int, change func(node int, p *las.Points)) []byte {
	t.Helper()
	info := copc.Info{CenterX: 50, CenterY: 50, CenterZ: 50, HalfSize: 50, Spacing: 1}
	out := &las.MemoryOutput{}
	w, err := copc.NewWriter(out, header(6), info, &copc.WriterOptions{
		VLRs: []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("WKT\x00")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		k := copc.RootKey.Child(i)
		cube := info.Cube(k)
		p := las.NewPoints(6, 0, las.All, n)
		for j := range n {
			p.X[j], p.Y[j], p.Z[j] = int32(cube.MinX*100)+int32(j), int32(cube.MinY*100)+int32(2*j), int32(cube.MinZ*100)+int32(3*j)
			p.GPSTime[j] = float64(j)
		}
		if change != nil {
			change(i, p)
		}
		records, err := p.Pack(nil, 0, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WriteNode(k, records, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Data
}

// The report lists what is wrong in the order of the file, however many nodes are checked
// at once.
func TestValidateReport(t *testing.T) {
	ctx := context.Background()
	data := octants(t, 50, func(node int, p *las.Points) {
		switch node {
		case 0: // the first time of the file is NaN, which nothing is less or more than
			p.GPSTime[0] = math.NaN()
		case 2: // outside the cube
			p.X[7], p.X[8] = -100, 20000
		case 3: // out of order
			p.GPSTime[20], p.GPSTime[30] = -5, 1000
		case 6: // both
			p.Z[0], p.GPSTime[1] = 0, -1
		}
	})
	f, err := copc.Open(ctx, storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := f.Nodes(ctx, copc.Query{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range nodes {
		if e.Key == copc.RootKey.Child(4) { // the size of a layer is absurd
			binary.LittleEndian.PutUint32(data[e.Offset+34:], math.MaxInt32)
		}
	}
	want := &copc.Report{
		Nodes: 8, Points: 400,
		Errors: []string{
			"node 1-0-1-0: 2 of 50 points outside its cube",
			"node 1-0-0-1: copc: f: node 1-0-0-1: codec: chunk cut short: unexpected EOF",
			"node 1-0-1-1: 1 of 50 points outside its cube",
		},
		Warnings: []string{
			"node 1-1-1-0: points not in order of GPS time",
			"node 1-0-1-1: points not in order of GPS time",
			"the info record's GPS times NaN to NaN are not the points' NaN to NaN",
		},
	}
	for _, concurrency := range []int{1, 3, 100} {
		f, err := copc.Open(ctx, storeWith(t, data), "f", &copc.Options{Concurrency: concurrency})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := f.Validate(ctx, true); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%d nodes at once: %v\n%q\n%q", concurrency, err, got.Errors, got.Warnings)
		}
	}
}

// With deep, Validate reads as many nodes at once as Options.Concurrency says, and fewer if
// the limit on decoded memory doesn't hold as many.
func TestValidateNodesAtOnce(t *testing.T) {
	data := octants(t, 50, nil)
	const node = 50 * (3*4 + 8 + 30) // bytes: a node's XYZ, GPS times and records
	for _, c := range []struct {
		opts copc.Options
		want int
	}{
		{copc.Options{Concurrency: 1}, 1},
		{copc.Options{Concurrency: 3}, 3},
		{copc.Options{Concurrency: 100}, 8},
		{copc.Options{Concurrency: 8, MaxDecodedBytes: 2 * node}, 2},
		{copc.Options{Concurrency: 8, MaxDecodedBytes: node}, 1},
	} {
		synctest.Test(t, func(t *testing.T) {
			nodes := map[int64]bool{}
			gs := &gateStore{Store: storeWith(t, data), gate: make(chan struct{}), held: func(r zarr.ByteRange) bool { return nodes[r.Offset] }}
			f, err := copc.Open(t.Context(), gs, "f", &c.opts)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := f.Nodes(t.Context(), copc.Query{})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				nodes[int64(e.Offset)] = true
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				if report, err := f.Validate(t.Context(), true); err != nil || len(report.Errors)+len(report.Warnings) > 0 {
					t.Errorf("%+v: %v, %+v", c.opts, err, report)
				}
			})
			synctest.Wait()
			gs.mu.Lock()
			if len(gs.reads) != c.want {
				t.Errorf("%+v: %d nodes at once, want %d", c.opts, len(gs.reads), c.want)
			}
			gs.mu.Unlock()
			close(gs.gate)
			wg.Wait()
		})
	}
}

// stopStore ends a context at one of its reads, and then reads nothing more, as stores over
// a network do.
type stopStore struct {
	zarr.Store
	reads, at atomic.Int64
	stop      func()
}

func (s *stopStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if s.reads.Add(1) == s.at.Load() {
		s.stop()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return s.Store.Get(ctx, key, r)
}

// A check that is stopped, at whichever read, says nothing about the file: Validate returns
// the context's error and no report of errors that the file doesn't have.
func TestValidateStopped(t *testing.T) {
	data := octants(t, 50, nil)
	for _, deep := range []bool{false, true} {
		for _, concurrency := range []int{1, 3} {
			reads := int64(1)
			for at := int64(0); at <= reads; at++ {
				ctx, cancel := context.WithCancel(t.Context())
				st := &stopStore{Store: storeWith(t, data), stop: cancel}
				f, err := copc.Open(ctx, st, "f", &copc.Options{Concurrency: concurrency})
				if err != nil {
					t.Fatal(err)
				}
				opened := st.reads.Load()
				if at > 0 { // the first time, the check goes to its end
					st.at.Store(opened + at)
				}
				report, err := f.Validate(ctx, deep)
				switch {
				case at == 0:
					if reads = st.reads.Load() - opened; err != nil || len(report.Errors) > 0 || reads < 4 {
						t.Fatalf("a good file: %v, %+v, %d reads", err, report, reads)
					}
				case !errors.Is(err, context.Canceled) || report != nil:
					t.Errorf("deep %v, %d nodes at once, stopped at read %d of %d: %v, %+v", deep, concurrency, at, reads, err, report)
				}
				cancel()
			}
		}
	}
	f, err := copc.Open(t.Context(), storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	if report, err := f.Validate(ctx, true); !errors.Is(err, context.DeadlineExceeded) || report != nil {
		t.Errorf("past its deadline: %v, %+v", err, report)
	}
}

func TestCancel(t *testing.T) {
	data, _ := lazFile(t, 7, 100, []int{5000}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := copc.OpenLAZ(ctx, storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := r.ReadAll(ctx, las.All); !errors.Is(err, context.Canceled) {
		t.Errorf("after cancelling: %v", err)
	}
}

func TestNotCOPC(t *testing.T) {
	ctx := context.Background()
	data, _ := lazFile(t, 7, 100, []int{100}, nil)
	if _, err := copc.Open(ctx, storeWith(t, data), "f", nil); !errors.Is(err, copc.ErrNotCOPC) {
		t.Errorf("a plain LAZ file: %v", err)
	}
}

func TestInfoAndKeys(t *testing.T) {
	info := copc.Info{CenterX: 1, CenterY: 2, CenterZ: 3, HalfSize: 4, Spacing: 5, RootHierOffset: 6, RootHierSize: 7, GPSTimeMin: 8, GPSTimeMax: 9}
	got, err := copc.ParseInfo(info.Marshal())
	if err != nil || got != info {
		t.Errorf("round trip: %+v, %v", got, err)
	}
	if _, err := copc.ParseInfo(make([]byte, 159)); err == nil {
		t.Error("a short info record was accepted")
	}
	k := copc.Key{Level: 3, X: 1, Y: 2, Z: 3}
	for i := range 8 {
		if c := k.Child(i); c.Parent() != k {
			t.Errorf("child %d (%v) has parent %v", i, c, c.Parent())
		}
	}
	if s := k.String(); s != "3-1-2-3" {
		t.Errorf("String: %s", s)
	}
	c := copc.Info{CenterX: 8, CenterY: 8, CenterZ: 8, HalfSize: 8}.Cube(copc.Key{Level: 1, X: 1, Y: 0, Z: 1})
	if (c != las.Bounds{MinX: 8, MaxX: 16, MinY: 0, MaxY: 8, MinZ: 8, MaxZ: 16}) {
		t.Errorf("cube %+v", c)
	}
}

// writeNodes writes a small COPC file through the low-level Writer.
func writeNodes(t *testing.T, nodes map[copc.Key]int, pageEntries int) ([]byte, *las.Points) {
	t.Helper()
	rng := rand.New(rand.NewPCG(5, 6))
	out := &las.MemoryOutput{}
	info := copc.Info{CenterX: 50, CenterY: 50, CenterZ: 50, HalfSize: 50, Spacing: 1}
	vlrs := []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("WKT\x00")}}
	w, err := copc.NewWriter(out, header(6), info, &copc.WriterOptions{VLRs: vlrs, PageEntries: pageEntries})
	if err != nil {
		t.Fatal(err)
	}
	all := las.NewPoints(6, 0, las.All, 0)
	for k, n := range nodes {
		p := randomPoints(rng, 6, n)
		cube := info.Cube(k)
		for i := range n {
			p.X[i] = int32((cube.MinX + rng.Float64()*(cube.MaxX-cube.MinX)) * 100)
			p.Y[i] = int32((cube.MinY + rng.Float64()*(cube.MaxY-cube.MinY)) * 100)
			p.Z[i] = int32((cube.MinZ + rng.Float64()*(cube.MaxZ-cube.MinZ)) * 100)
		}
		records, err := p.Pack(nil, 0, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WriteNode(k, records, n); err != nil {
			t.Fatal(err)
		}
		if err := all.AppendPoints(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.WriteNode(copc.Key{Level: 40}, make([]byte, 30), 1); err == nil {
		t.Error("a node at level 40 was accepted")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Data, all
}

func TestWriterHierarchy(t *testing.T) {
	ctx := context.Background()
	nodes := map[copc.Key]int{{Level: 1, X: 1, Y: 1, Z: 1}: 50, {Level: 3, X: 7, Y: 0, Z: 2}: 20, {Level: 3, X: 1, Y: 5, Z: 6}: 30}
	for _, entries := range []int{9, 4096} {
		data, _ := writeNodes(t, nodes, entries)
		f, err := copc.Open(ctx, storeWith(t, data), "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		if f.Header().PointCount != 100 || f.CRS() != "WKT" {
			t.Errorf("%d points, CRS %q", f.Header().PointCount, f.CRS())
		}
		seen := map[copc.Key]int32{}
		if err := f.Walk(ctx, func(e copc.Entry) error {
			seen[e.Key] = e.PointCount
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Every node is there, and the ancestors that link them, empty.
		for k, n := range nodes {
			if seen[k] != int32(n) {
				t.Errorf("node %v holds %d points, want %d", k, seen[k], n)
			}
			for a := k; a.Level > 0; {
				a = a.Parent()
				if _, ok := seen[a]; !ok {
					t.Errorf("no entry for %v, the ancestor of %v", a, k)
				}
			}
		}
		if n, ok := seen[copc.RootKey]; !ok || n != 0 {
			t.Errorf("root: %d, %v", n, ok)
		}
		rep, err := f.Validate(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Errors) > 0 || rep.Nodes != 3 || rep.Points != 100 {
			t.Errorf("validate: %+v", rep)
		}
		// A node can be read alone, and a query reaches only the nodes it needs.
		cube := f.Info().Cube(copc.Key{Level: 1, X: 1, Y: 1, Z: 1})
		q := copc.Query{Bounds: cube, Fields: las.XYZ}
		p, err := f.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if p.Len() < 50 || p.Intensity != nil {
			t.Errorf("query of a node's cube: %d points", p.Len())
		}
		for i := range p.Len() {
			if !cube.Contains(p.RealX(i), p.RealY(i), p.RealZ(i)) {
				t.Fatalf("point %d is outside the query", i)
			}
		}
		// A resolution coarser than the root's spacing stops at the root, which is empty.
		if p, err := f.Query(ctx, copc.Query{Resolution: 10}); err != nil || p.Len() != 0 {
			t.Errorf("resolution 10: %d points, %v", p.Len(), err)
		}
		// A resolution of half the spacing reaches level 1.
		if p, err := f.Query(ctx, copc.Query{Resolution: 0.5}); err != nil || p.Len() != 50 {
			t.Errorf("resolution 0.5: %d points, %v", p.Len(), err)
		}
		if _, err := f.Query(ctx, copc.Query{Resolution: -1}); err == nil {
			t.Error("a negative resolution was accepted")
		}
		// Limits apply.
		if f2, err := copc.Open(ctx, storeWith(t, data), "f", &copc.Options{MaxPoints: 10}); err != nil {
			t.Fatal(err)
		} else if _, err := f2.Query(ctx, copc.Query{}); err == nil {
			t.Error("MaxPoints did not stop a query")
		}
	}
}

// All hierarchy pages together have a limit: they can overlap in a file, so a small file
// could otherwise fill memory with copies of itself.
func TestHierarchyBudget(t *testing.T) {
	ctx := context.Background()
	nodes := map[copc.Key]int{{Level: 1, X: 1, Y: 1, Z: 1}: 50, {Level: 3, X: 7, Y: 0, Z: 2}: 20, {Level: 3, X: 1, Y: 5, Z: 6}: 30}
	data, _ := writeNodes(t, nodes, 9)
	f, err := copc.Open(ctx, storeWith(t, data), "f", &copc.Options{MaxHierarchyBytes: 32})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Walk(ctx, func(copc.Entry) error { return nil }); err == nil {
		t.Error("the hierarchy passed a limit of one entry")
	}
	f, err = copc.Open(ctx, storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Walk(ctx, func(copc.Entry) error { return nil }); err != nil {
		t.Error(err)
	}
}

func TestWriterRefuses(t *testing.T) {
	info := copc.Info{HalfSize: 1, Spacing: 1}
	wkt := &copc.WriterOptions{VLRs: []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("WKT")}}}
	for name, f := range map[string]func() error{
		"format 3": func() error {
			_, err := copc.NewWriter(&las.MemoryOutput{}, header(3), info, wkt)
			return err
		},
		"LAS 1.2": func() error {
			h := header(6)
			h.VersionMinor = 2
			_, err := copc.NewWriter(&las.MemoryOutput{}, h, info, wkt)
			return err
		},
		"no WKT bit": func() error {
			h := header(6)
			h.GlobalEncoding = 0
			_, err := copc.NewWriter(&las.MemoryOutput{}, h, info, wkt)
			return err
		},
		"user data in the header": func() error {
			h := header(6)
			h.UserHeaderData = []byte{1}
			_, err := copc.NewWriter(&las.MemoryOutput{}, h, info, wkt)
			return err
		},
		"no WKT record": func() error {
			_, err := copc.NewWriter(&las.MemoryOutput{}, header(6), info, nil)
			return err
		},
		"no cube": func() error {
			_, err := copc.NewWriter(&las.MemoryOutput{}, header(6), copc.Info{}, wkt)
			return err
		},
		"tiny pages": func() error {
			_, err := copc.NewWriter(&las.MemoryOutput{}, header(6), info, &copc.WriterOptions{VLRs: wkt.VLRs, PageEntries: 2})
			return err
		},
		"a node twice": func() error {
			w, err := copc.NewWriter(&las.MemoryOutput{}, header(6), info, wkt)
			if err != nil {
				return nil // not this failure
			}
			records := make([]byte, 30)
			if err := w.WriteNode(copc.RootKey, records, 1); err != nil {
				return nil
			}
			return w.WriteNode(copc.RootKey, records, 1)
		},
	} {
		if err := f(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func ExampleOpen() {
	ctx := context.Background()
	store := zarr.NewLocalStoreReadOnly("consistency/testdata/corpus")
	f, err := copc.Open(ctx, store, "terrain_pf7.copc.laz", nil)
	if err != nil {
		panic(err)
	}
	h := f.Header()
	fmt.Println(h.PointCount, h.Format, f.CRS() != "")
	p, err := f.Query(ctx, copc.Query{
		Bounds:     las.Bounds{MinX: 2000, MinY: 4000, MinZ: -1e9, MaxX: 2050, MaxY: 4050, MaxZ: 1e9},
		Resolution: f.Info().Spacing,
		Fields:     las.XYZ | las.Classification,
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(p.Len() > 0, p.Intensity == nil)
	// Output:
	// 40000 7 true
	// true true
}

// gateStore holds reads of some ranges until its gate opens, and can fail them.
type gateStore struct {
	zarr.Store
	gate  chan struct{}
	held  func(zarr.ByteRange) bool
	mu    sync.Mutex
	fail  error
	reads []zarr.ByteRange // of the ranges held
}

func (s *gateStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if s.held(r) {
		s.mu.Lock()
		s.reads = append(s.reads, r)
		s.mu.Unlock()
		select {
		case <-s.gate:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		s.mu.Lock()
		err := s.fail
		s.mu.Unlock()
		if err != nil {
			return nil, true, err
		}
	}
	return s.Store.Get(ctx, key, r)
}

// Queries at the same time share the hierarchy's limits, and a page they both need
// is read once.
func TestHierarchyLimitsAtOnce(t *testing.T) {
	// A root page, and a page for each of two octants.
	nodes := map[copc.Key]int{}
	a, b := copc.Key{Level: 1}, copc.Key{Level: 1, X: 1, Y: 1, Z: 1}
	for _, k := range []copc.Key{a, b} {
		for i := range 8 {
			nodes[k.Child(i)] = 10
		}
	}
	data, _ := writeNodes(t, nodes, 9)
	rs := &rangeStore{Store: storeWith(t, data)}
	f, err := copc.Open(context.Background(), rs, "f", &copc.Options{MergeGap: -1}) // a request for each page
	if err != nil {
		t.Fatal(err)
	}
	opened := len(rs.ranges)
	if err := f.Walk(context.Background(), func(copc.Entry) error { return nil }); err != nil {
		t.Fatal(err)
	}
	pages := rs.ranges[opened:]
	if len(pages) != 3 || pages[1].Length != pages[2].Length {
		t.Fatalf("pages %v", pages)
	}
	root, page := pages[0].Length, pages[1].Length
	inA := copc.Query{Bounds: f.Info().Cube(a.Child(0))}
	inB := copc.Query{Bounds: f.Info().Cube(b.Child(7))}

	// run opens the file, reads its root page, and then makes two queries at once,
	// whose reads of child pages wait until both have gone as far as they can.
	run := func(t *testing.T, opts *copc.Options, fail error, queries ...copc.Query) (*gateStore, *copc.File, []error) {
		gs := &gateStore{Store: storeWith(t, data), gate: make(chan struct{}), fail: fail, held: func(r zarr.ByteRange) bool { return r.Length == page }}
		f, err := copc.Open(t.Context(), gs, "f", opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Nodes(t.Context(), copc.Query{Resolution: 1000}); err != nil {
			t.Fatal(err)
		}
		errs := make([]error, len(queries))
		var wg sync.WaitGroup
		for i, q := range queries {
			wg.Go(func() {
				es, err := f.Nodes(t.Context(), q)
				if err == nil && len(es) == 0 {
					err = errors.New("no nodes")
				}
				errs[i] = err
			})
		}
		synctest.Wait()
		close(gs.gate)
		wg.Wait()
		return gs, f, errs
	}

	t.Run("distinct pages", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gs, _, errs := run(t, &copc.Options{MaxHierarchyBytes: int64(root + page)}, nil, inA, inB)
			if (errs[0] == nil) == (errs[1] == nil) {
				t.Errorf("room for one page, and the queries said %v", errs)
			}
			if len(gs.reads) != 1 {
				t.Errorf("room for one page, and %d were read", len(gs.reads))
			}
		})
	})
	t.Run("the same page", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gs, _, errs := run(t, &copc.Options{MaxHierarchyPages: 2}, nil, inA, inA)
			if errs[0] != nil || errs[1] != nil {
				t.Errorf("room for the page both need, and the queries said %v", errs)
			}
			if len(gs.reads) != 1 {
				t.Errorf("one page, read %d times", len(gs.reads))
			}
		})
	})
	t.Run("a failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			boom := errors.New("503")
			gs, f, errs := run(t, &copc.Options{MaxHierarchyBytes: int64(root + page)}, boom, inA, inA)
			if !errors.Is(errs[0], boom) || !errors.Is(errs[1], boom) || len(gs.reads) != 1 {
				t.Errorf("one failed read: %d reads, and the queries said %v", len(gs.reads), errs)
			}
			gs.mu.Lock()
			gs.fail = nil
			gs.mu.Unlock()
			if es, err := f.Nodes(t.Context(), inA); err != nil || len(es) == 0 {
				t.Errorf("once the store is back: %d nodes, %v", len(es), err)
			}
		})
	})
}

// The last node of level 31 ends at the root's upper edge, though the index after
// it is no int32, and a query there reaches its points.
func TestDeepestCube(t *testing.T) {
	ctx := context.Background()
	last := int32(math.MaxInt32)
	info := copc.Info{CenterX: 1, CenterY: 1, CenterZ: 1, HalfSize: 1, Spacing: 1}
	side := 2 / math.Pow(2, 31)
	for _, k := range []copc.Key{{Level: 31, X: last}, {Level: 31, Y: last}, {Level: 31, Z: last}, {Level: 31, X: last, Y: last, Z: last}} {
		c := info.Cube(k)
		for axis, i := range []int32{k.X, k.Y, k.Z} {
			lo, hi := [3]float64{c.MinX, c.MinY, c.MinZ}[axis], [3]float64{c.MaxX, c.MaxY, c.MaxZ}[axis]
			want := float64(i) * side
			if lo != want || hi != want+side {
				t.Errorf("%v: axis %d from %v to %v, want %v to %v", k, axis, lo, hi, want, want+side)
			}
		}
	}
	// A point on the upper corner, in the last node.
	k := copc.Key{Level: 31, X: last, Y: last, Z: last}
	p := las.NewPoints(6, 0, las.All, 1)
	p.X[0], p.Y[0], p.Z[0] = 200, 200, 200
	records, err := p.Pack(nil, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	out := &las.MemoryOutput{}
	w, err := copc.NewWriter(out, header(6), info, &copc.WriterOptions{VLRs: []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("WKT\x00")}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteNode(k, records, 1); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := copc.Open(ctx, storeWith(t, out.Data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.Query(ctx, copc.Query{Bounds: las.Bounds{MinX: 1.5, MinY: 1.5, MinZ: 1.5, MaxX: 2, MaxY: 2, MaxZ: 2}})
	if err != nil || got.Len() != 1 {
		t.Errorf("a query at the upper edge: %v, %v", got, err)
	}
	if rep, err := f.Validate(ctx, true); err != nil || len(rep.Errors) > 0 {
		t.Errorf("validate: %v, %+v", err, rep)
	}
}
