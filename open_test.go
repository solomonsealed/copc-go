package copc_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// Each request before the first points of a file waits for the answer to the one before it,
// so opening a file and finding its chunks takes as few as it can: one for the header, the
// VLRs and where the chunk table is, and one for the table, or two if the file ends with it,
// because only the store knows where that is.
func TestRequestsBeforeThePoints(t *testing.T) {
	const first, table = 16 << 10, 64 << 10 // what the first request and that for a table ask for
	evlrs := []las.VLR{{UserID: "e", RecordID: 1, Data: make([]byte, 100)}}
	between := func(from, to int64) zarr.ByteRange { return zarr.ByteRange{Offset: from, Length: to - from} }
	for _, c := range []struct {
		name  string
		vlrs  int // bytes of VLRs that nobody needs
		evlrs []las.VLR
		want  func(points, table, end int64) []zarr.ByteRange
	}{
		{"with EVLRs", 1000, evlrs, func(points, at, end int64) []zarr.ByteRange {
			return []zarr.ByteRange{between(0, first), between(at, end)}
		}},
		{"without EVLRs", 1000, nil, func(points, at, end int64) []zarr.ByteRange {
			return []zarr.ByteRange{between(0, first), between(at, at+table), between(at, end)}
		}},
		{"with large VLRs", 40000, evlrs, func(points, at, end int64) []zarr.ByteRange {
			return []zarr.ByteRange{between(0, first), between(first, points), between(points, points+8), between(at, end)}
		}},
	} {
		out := &las.MemoryOutput{}
		w, err := laz.NewWriter(out, header(7), []las.VLR{{UserID: "v", RecordID: 1, Data: make([]byte, c.vlrs)}}, &laz.WriterOptions{ChunkSize: 100, EVLRs: c.evlrs})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WritePoints(randomPoints(rand.New(rand.NewPCG(1, 2)), 7, 5000)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		rs := &rangeStore{Store: storeWith(t, out.Data)}
		r, err := copc.OpenLAZ(t.Context(), rs, "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		if chunks, err := r.ChunkTable(t.Context()); err != nil || len(chunks) != 50 {
			t.Fatalf("%s: %d chunks, %v", c.name, len(chunks), err)
		}
		points := int64(r.Header().OffsetToPoints)
		end := int64(len(out.Data))
		if c.evlrs != nil {
			end = int64(r.Header().EVLRStart)
		}
		if want := c.want(points, int64(binary.LittleEndian.Uint64(out.Data[points:])), end); !slices.Equal(rs.ranges, want) {
			t.Errorf("%s: read %v, want %v", c.name, rs.ranges, want)
		}
		if vlrs := r.VLRs(); len(vlrs) != 2 || len(vlrs[0].Data)+len(vlrs[1].Data) < c.vlrs {
			t.Errorf("%s: %d VLRs", c.name, len(vlrs))
		}
	}

	// A COPC file: the root hierarchy page comes next, and says where all the points are.
	data, _ := writeNodes(t, map[copc.Key]int{{Level: 1}: 2000, {Level: 1, X: 1}: 2000}, 0)
	rs := &rangeStore{Store: storeWith(t, data)}
	f, err := copc.Open(t.Context(), rs, "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	if nodes, err := f.Nodes(t.Context(), copc.Query{}); err != nil || len(nodes) != 2 {
		t.Fatalf("%d nodes, %v", len(nodes), err)
	}
	page := zarr.ByteRange{Offset: int64(f.Info().RootHierOffset), Length: int64(f.Info().RootHierSize)}
	if want := []zarr.ByteRange{between(0, first), page}; !slices.Equal(rs.ranges, want) {
		t.Errorf("COPC: read %v, want %v", rs.ranges, want)
	}
}

// partsStore serves a value of which only some parts are there, and the rest is zeros.
type partsStore struct {
	parts  map[int64][]byte // by offset
	size   int64
	ranges []zarr.ByteRange
}

func (s *partsStore) Get(_ context.Context, _ string, r zarr.ByteRange) ([]byte, bool, error) {
	s.ranges = append(s.ranges, r)
	if r.Offset < 0 || r.Offset+r.Length > s.size {
		return nil, true, &zarr.RangeError{Range: r, Size: s.size}
	}
	out := make([]byte, r.Length)
	for at, part := range s.parts {
		if from := max(r.Offset, at); from < min(r.Offset+r.Length, at+int64(len(part))) {
			copy(out[from-r.Offset:], part[from-at:])
		}
	}
	return out, true, nil
}

// A chunk table that doesn't fit the first read is read whole, as before.
func TestLongChunkTable(t *testing.T) {
	small, _ := lazFile(t, 7, laz.VariableChunkSize, []int{10}, nil)
	first := int64(binary.LittleEndian.Uint32(small[96:])) + 8
	rng := rand.New(rand.NewPCG(1, 2))
	var chunks []laz.Chunk
	at, points := first, uint64(0)
	for range 50_000 {
		c := laz.Chunk{Offset: at, Size: 1 + rng.Int64N(1<<20), FirstPoint: points, Points: 1 + rng.Uint64N(1<<16)}
		chunks = append(chunks, c)
		at, points = at+c.Size, points+c.Points
	}
	table, err := laz.AppendChunkTable(nil, chunks, true)
	if err != nil {
		t.Fatal(err)
	}
	head := bytes.Clone(small[:first])
	binary.LittleEndian.PutUint64(head[first-8:], uint64(at))
	binary.LittleEndian.PutUint64(head[247:], points)
	most := int64(64 << 10) // of the first read
	whole := zarr.ByteRange{Offset: at, Length: int64(len(table))}
	for _, evlrs := range []uint32{0, 1} {
		binary.LittleEndian.PutUint64(head[235:], uint64(at)+uint64(len(table)))
		binary.LittleEndian.PutUint32(head[243:], evlrs)
		st := &partsStore{parts: map[int64][]byte{0: head, at: table}, size: at + int64(len(table)) + int64(evlrs)*1000}
		r, err := copc.OpenLAZ(t.Context(), st, "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.ChunkTable(t.Context())
		if err != nil || !slices.Equal(got, chunks) {
			t.Errorf("%d chunks of %d, %v", len(got), len(chunks), err)
		}
		if n := len(st.ranges); st.ranges[1] != (zarr.ByteRange{Offset: at, Length: most}) || st.ranges[n-1] != whole || n > 4 {
			t.Errorf("%d EVLRs: read %v for a table at %v", evlrs, st.ranges, whole)
		}
	}
}

// A file that ends within the header of its chunk table gives an error that says so.
func TestChunkTableCutShort(t *testing.T) {
	data, _ := lazFile(t, 7, 100, []int{500}, nil)
	start := binary.LittleEndian.Uint32(data[96:])
	table := binary.LittleEndian.Uint64(data[start:])
	for _, n := range []uint64{table, table + 1, table + 7} {
		r, err := copc.OpenLAZ(t.Context(), storeWith(t, data[:n]), "f", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.ChunkTable(t.Context()); !errors.Is(err, zarr.ErrOutOfRange) {
			t.Errorf("a file of %d bytes with its table at %d: %v", n, table, err)
		}
	}
}
