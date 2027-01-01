package copc_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"runtime"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// shared is a store of one value that hands out parts of it, so that a test counts only the
// memory that the reader allocates.
type shared []byte

func (s shared) Get(_ context.Context, _ string, r zarr.ByteRange) ([]byte, bool, error) {
	part, err := r.Slice(s)
	return part[:len(part):len(part)], true, err
}

// allocated returns the bytes that a function allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// ReadAll knows how many points it will return before it reads the first one. It allocates
// their columns once if it also knows where each chunk's points go, and otherwise as the
// points come, a few times larger each time.
func TestReadAllAllocates(t *testing.T) {
	const n = 150_000
	points := randomPoints(rand.New(rand.NewPCG(1, 2)), 6, n)
	records, err := points.Pack(nil, 0, n)
	if err != nil {
		t.Fatal(err)
	}
	file := func(compressed bool) []byte {
		out := &las.MemoryOutput{}
		var w interface {
			WriteRecords([]byte, int) error
			Close() error
		}
		if compressed {
			w, err = laz.NewWriter(out, header(6), nil, &laz.WriterOptions{ChunkSize: 10_000})
		} else {
			w, err = las.NewWriter(out, header(6), nil, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WriteRecords(records, n); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	compressed := file(true)
	// Without a chunk table, only reading a chunk says where the next one is.
	inTurn := bytes.Clone(compressed)
	start := binary.LittleEndian.Uint32(inTurn[96:])
	binary.LittleEndian.PutUint64(inTurn[start:], uint64(start))
	var columns *las.Points
	once := float64(allocated(func() { columns = las.NewPoints(6, 0, las.All, n) }))
	for _, c := range []struct {
		name string
		data []byte
		most float64 // times what the columns take
	}{
		{"LAZ", compressed, 2}, // with a decoder's models
		{"LAS", file(false), 1.1},
		{"LAZ without a chunk table", inTurn, 3.5},
	} {
		r, err := copc.OpenLAZ(t.Context(), shared(c.data), "f", &copc.Options{Concurrency: 1})
		if err != nil {
			t.Fatal(err)
		}
		var p *las.Points
		used := allocated(func() { p, err = r.ReadAll(t.Context(), las.All) })
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if times := float64(used) / once; times > c.most {
			t.Errorf("%s: ReadAll allocated %.2f times the memory of its answer, want at most %v", c.name, times, c.most)
		}
		if room := cap(p.GPSTime); room > cap(columns.GPSTime) {
			t.Errorf("%s: room for %d points in an answer of %d", c.name, room, n)
		}
		if got, err := p.Pack(nil, 0, p.Len()); err != nil || !bytes.Equal(got, records) {
			t.Errorf("%s: other points, or in another order: %v", c.name, err)
		}
	}
}

// A header can promise any number of points. ReadAll takes memory for those that a file has.
func TestReadAllOfAShortFile(t *testing.T) {
	const n = 60_000
	out := &las.MemoryOutput{}
	w, err := las.NewWriter(out, header(6), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WritePoints(randomPoints(rand.New(rand.NewPCG(1, 2)), 6, n)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint64(out.Data[247:], 100*n)
	for _, most := range []int64{0, 1 << 20} { // all of its points in a request, or in many
		r, err := copc.OpenLAZ(t.Context(), shared(out.Data), "f", &copc.Options{MaxRequestBytes: most})
		if err != nil {
			t.Fatal(err)
		}
		used := allocated(func() { _, err = r.ReadAll(t.Context(), las.All) })
		if !errors.Is(err, zarr.ErrOutOfRange) {
			t.Errorf("%d points in place of %d: %v", n, 100*n, err)
		}
		if columns := uint64(n * las.ColumnBytes(6, 0, las.All)); used > 10*columns {
			t.Errorf("%d points in place of %d: ReadAll allocated %d MB, and their columns take %d", n, 100*n, used>>20, columns>>20)
		}
	}
}

// A scale that is not a number, in a damaged header, is no reason to refuse the points.
// ReadAll once compared the scale of each chunk's points with the file's, and a NaN is not
// equal to itself.
func TestReadAllWithoutAScale(t *testing.T) {
	data, want := lazFile(t, 7, 100, []int{500}, nil)
	binary.LittleEndian.PutUint64(data[131:], math.Float64bits(math.NaN()))
	r, err := copc.OpenLAZ(t.Context(), storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.ReadAll(t.Context(), las.All)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := p.Pack(nil, 0, p.Len())
	b, _ := want.Pack(nil, 0, want.Len())
	if !bytes.Equal(a, b) || !math.IsNaN(p.Scale[0]) {
		t.Errorf("%d points with scale %v", p.Len(), p.Scale)
	}
}
