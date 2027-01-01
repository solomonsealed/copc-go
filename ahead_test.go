package copc_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// slowReads takes 50 ms for each read, and as long to stop one that is cancelled.
type slowReads struct {
	zarr.Store
	mu       sync.Mutex
	ranges   []zarr.ByteRange
	underWay int
}

func (s *slowReads) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.mu.Lock()
	s.ranges = append(s.ranges, r)
	s.underWay++
	s.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	s.mu.Lock()
	s.underWay--
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return s.Store.Get(ctx, key, r)
}

// inHundreds returns 4,000 points as a LAS or a LAZ file, and options with which Chunks gives
// them a hundred at a time.
func inHundreds(t *testing.T, compressed bool) ([]byte, *las.Points, copc.Options) {
	t.Helper()
	p := randomPoints(rand.New(rand.NewPCG(1, 2)), 6, 4000)
	p.Scale = [3]float64{0.01, 0.01, 0.01}
	out := &las.MemoryOutput{}
	var w interface {
		WritePoints(*las.Points) error
		Close() error
	}
	var err error
	opts := copc.Options{Concurrency: 2}
	if compressed {
		w, err = laz.NewWriter(out, header(6), nil, &laz.WriterOptions{ChunkSize: 100})
	} else {
		w, err = las.NewWriter(out, header(6), nil, nil)
		opts.MaxChunkBytes = 100 * 30
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WritePoints(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Data, p, opts
}

// slowly opens a file from a store that takes 50 ms for each read, and reads its chunk table.
func slowly(t *testing.T, data []byte, opts copc.Options) (*copc.Reader, *slowReads) {
	t.Helper()
	st := &slowReads{Store: storeWith(t, data)}
	r, err := copc.OpenLAZ(t.Context(), st, "f", &opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ChunkTable(t.Context()); err != nil {
		t.Fatal(err)
	}
	st.ranges = nil
	return r, st
}

// Chunks knows where the next points are while its caller works on the last ones. A caller
// that takes 10 ms for each chunk waits for the first read, and for uncompressed files, which
// start with a single batch, for one more.
func TestChunksAheadOfTheCaller(t *testing.T) {
	for _, c := range []struct {
		name     string
		laz      bool
		waits    int
		requests int
	}{{"LAZ", true, 1, 5}, {"LAS", false, 2, 12}} {
		synctest.Test(t, func(t *testing.T) {
			data, want, opts := inHundreds(t, c.laz)
			r, st := slowly(t, data, opts)
			got := las.NewPoints(6, 0, las.All, 0)
			start := time.Now()
			for p, err := range r.Chunks(t.Context(), las.All) {
				if err != nil {
					t.Fatal(err)
				}
				if p.Len() != 100 {
					t.Errorf("%s: a chunk of %d points", c.name, p.Len())
				}
				time.Sleep(10 * time.Millisecond)
				if err := got.AppendPoints(p); err != nil {
					t.Fatal(err)
				}
			}
			waited := time.Since(start) - 40*10*time.Millisecond
			if waited != time.Duration(c.waits)*50*time.Millisecond {
				t.Errorf("%s: the caller waited %v, want %d times 50 ms", c.name, waited, c.waits)
			}
			if len(st.ranges) != c.requests {
				t.Errorf("%s: %d requests, want %d", c.name, len(st.ranges), c.requests)
			}
			a, _ := got.Pack(nil, 0, got.Len())
			b, _ := want.Pack(nil, 0, want.Len())
			if !slices.Equal(a, b) {
				t.Errorf("%s: other points, or in another order", c.name)
			}
		})
	}
}

// A caller that stops at the first chunk costs only the first request. Whenever it stops, and
// however, nothing reads from the store after that.
func TestChunksStop(t *testing.T) {
	for _, compressed := range []bool{true, false} {
		for _, at := range []int{1, 2, 3, 10, 39} {
			for _, how := range []string{"break", "panic", "cancel"} {
				synctest.Test(t, func(t *testing.T) {
					data, _, opts := inHundreds(t, compressed)
					r, st := slowly(t, data, opts)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					n := 0
					func() {
						defer func() { recover() }()
						for _, err := range r.Chunks(ctx, las.XYZ) {
							if err != nil {
								if how != "cancel" || !errors.Is(err, context.Canceled) || n != at {
									t.Errorf("compressed %v, %s at %d: after %d chunks, %v", compressed, how, at, n, err)
								}
								continue
							}
							if n++; n < at {
								time.Sleep(10 * time.Millisecond)
								continue
							}
							switch how {
							case "break":
								return
							case "panic":
								panic("stop")
							}
							cancel()
						}
					}()
					if st.underWay != 0 {
						t.Errorf("compressed %v, %s at %d: %d reads are under way after the loop", compressed, how, at, st.underWay)
					}
					if at == 1 && len(st.ranges) != 1 {
						t.Errorf("compressed %v, %s at the first chunk: %d requests", compressed, how, len(st.ranges))
					}
				})
			}
		}
	}
}

// An error comes after all the chunks before the one that it is about, however many
// goroutines there are, and is the one that this chunk gives alone.
func TestChunksBeforeAnError(t *testing.T) {
	ctx := context.Background()
	for _, concurrency := range []int{1, 2, 9} {
		for _, c := range []struct {
			name   string
			laz    bool
			spoil  func(data []byte, chunk func(i int) laz.Chunk) []byte
			want   string // of the error, with the chunk's offset
			chunks int
		}{
			{"a file cut short", false, func(data []byte, chunk func(int) laz.Chunk) []byte {
				return data[:chunk(23).Offset+1000]
			}, "bytes %d-%d outside a value", 23},
			{"a damaged chunk", true, func(data []byte, chunk func(int) laz.Chunk) []byte {
				data[chunk(13).Offset+34+3] = 0x7f // its first layer is 2 GB long
				return data
			}, "chunk at byte %d", 13},
		} {
			data, _, opts := inHundreds(t, c.laz)
			opts.Concurrency = concurrency
			whole, err := copc.OpenLAZ(ctx, storeWith(t, data), "f", &opts)
			if err != nil {
				t.Fatal(err)
			}
			table, err := whole.ChunkTable(ctx)
			if err != nil {
				t.Fatal(err)
			}
			chunk := func(i int) laz.Chunk {
				if c.laz {
					return table[i]
				}
				return laz.Chunk{Offset: int64(whole.Header().OffsetToPoints) + int64(i)*3000, Size: 3000}
			}
			r, err := copc.OpenLAZ(ctx, storeWith(t, c.spoil(data, chunk)), "f", &opts)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, err = range r.Chunks(ctx, las.All) {
				if err == nil {
					n++
				}
			}
			bad := chunk(c.chunks)
			want := fmt.Sprintf(c.want, bad.Offset)
			if strings.Contains(c.want, "%d-%d") {
				want = fmt.Sprintf(c.want, bad.Offset, bad.Offset+bad.Size-1)
			}
			if n != c.chunks || err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s, %d goroutines: %d chunks, want %d, and then %v, want %q", c.name, concurrency, n, c.chunks, err, want)
			}
		}
	}
}

// Batches that are on their way count against the limit on decoded memory, as the records of
// an uncompressed file take as much as its points.
func TestChunksAheadWithinTheLimit(t *testing.T) {
	// Columns and records of all fields take 62 bytes a point.
	const batch = 100 * 62
	for _, c := range []struct {
		limit int64
		ahead int // the most batches that are asked for while the caller works on one, with that
	}{{batch - 1, 0}, {batch, 1}, {3*batch - 1, 2}, {3 * batch, 3}, {6 * batch, 6}, {1 << 30, 12}} {
		synctest.Test(t, func(t *testing.T) {
			data, _, opts := inHundreds(t, false)
			opts.MaxDecodedBytes = c.limit
			r, st := slowly(t, data, opts)
			n, most := 0, 0
			var err error
			for _, err = range r.Chunks(t.Context(), las.All) {
				if err != nil {
					break
				}
				time.Sleep(time.Second)
				asked := 0
				st.mu.Lock()
				for _, r := range st.ranges {
					asked += int(r.Length) / 3000
				}
				st.mu.Unlock()
				most = max(most, asked-n)
				n++
			}
			if (err == nil) != (c.ahead > 0) || most != c.ahead {
				t.Errorf("a limit of %d bytes: at most %d batches asked for, want %d: %v", c.limit, most, c.ahead, err)
			}
		})
	}
}
