package copc_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
)

// chunksInARow returns a COPC file of n nodes of 100 points, its nodes in the order of the
// file, and the size of the largest one's chunk.
func chunksInARow(t *testing.T, n int) (data []byte, entries []copc.Entry, largest int64) {
	t.Helper()
	nodes := map[copc.Key]int{}
	for i := range int32(n) {
		nodes[copc.Key{Level: 3, X: i & 7, Y: i >> 3 & 7, Z: i >> 6}] = 100
	}
	data, _ = writeNodes(t, nodes, 0)
	f, err := copc.Open(t.Context(), storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err = f.Nodes(t.Context(), copc.Query{}); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(entries, func(a, b copc.Entry) int { return int(a.Offset) - int(b.Offset) })
	for _, e := range entries {
		largest = max(largest, int64(e.Size))
	}
	return data, entries, largest
}

// A query knows all of its requests before it makes the first one. They don't wait for one
// another, nor for the chunks of others to be decoded, up to the limits of Options.
func TestRequestsAtOnce(t *testing.T) {
	data, _, largest := chunksInARow(t, 40)
	for _, c := range []struct {
		name string
		opts copc.Options
		want []int // the requests of each round
	}{
		{"one goroutine", copc.Options{Concurrency: 1, MergeGap: -1}, []int{6, 6, 6, 6, 6, 6, 4}},
		{"nine goroutines", copc.Options{Concurrency: 9, MergeGap: -1}, []int{9, 9, 9, 9, 4}},
		{"a limit on requests", copc.Options{Concurrency: 9, Requests: 15, MergeGap: -1}, []int{15, 15, 10}},
		{"one request at a time", copc.Options{Concurrency: 1, Requests: 1, MergeGap: -1}, slices.Repeat([]int{1}, 40)},
		// Ten requests of four chunks. One goroutine holds two, and more hold four.
		{"large requests", copc.Options{Concurrency: 1, MaxRequestBytes: 4 * largest}, []int{2, 2, 2, 2, 2}},
		{"large requests, five goroutines", copc.Options{Concurrency: 5, MaxRequestBytes: 4 * largest}, []int{4, 4, 2}},
		// Each goroutine gets a chunk, whatever it takes.
		{"larger chunks than requests may be", copc.Options{Concurrency: 1, MaxRequestBytes: 1}, slices.Repeat([]int{1}, 40)},
		{"larger chunks than requests may be, nine goroutines", copc.Options{Concurrency: 9, MaxRequestBytes: 1}, []int{9, 9, 9, 9, 4}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := &roundStore{Store: storeWith(t, data)}
				f, err := copc.Open(t.Context(), st, "f", &c.opts)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.Nodes(t.Context(), copc.Query{}); err != nil {
					t.Fatal(err)
				}
				got := st.rounds(t, func() {
					if p, err := f.Query(t.Context(), copc.Query{}); err != nil || p.Len() != 4000 {
						t.Errorf("%v, %v", p, err)
					}
				})
				if !slices.Equal(got, c.want) {
					t.Errorf("requests in each round: %v, want %v", got, c.want)
				}
			})
		})
	}
}

// failStore fails the reads of some offsets, and holds back others until its gate opens or,
// if they are cancelled, for a second more.
type failStore struct {
	zarr.Store
	fail, hold func(offset int64) bool
	gate       chan struct{}
	mu         sync.Mutex
	offsets    []int64
	underWay   atomic.Int64
}

var errUnavailable = errors.New("503")

func (s *failStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.mu.Lock()
	s.offsets = append(s.offsets, r.Offset)
	s.mu.Unlock()
	s.underWay.Add(1)
	defer s.underWay.Add(-1)
	if s.fail != nil && s.fail(r.Offset) {
		return nil, false, errUnavailable
	}
	if s.hold != nil && s.hold(r.Offset) {
		select {
		case <-s.gate:
		case <-ctx.Done():
			time.Sleep(time.Second)
			return nil, false, ctx.Err()
		}
	}
	return s.Store.Get(ctx, key, r)
}

// After a failure no request starts, and a query returns once those under way have ended.
// With one goroutine the error is the first in the order of the file, though a later request
// failed before it.
func TestRequestsAfterAFailure(t *testing.T) {
	data, entries, _ := chunksInARow(t, 40)
	at := func(i int) int64 { return int64(entries[i].Offset) }
	for _, damaged := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			bytes := slices.Clone(data)
			if damaged {
				bytes[at(1)+34+3] = 0x7f // the first layer of the second chunk is 2 GB long
			}
			st := &failStore{
				Store: storeWith(t, bytes), gate: make(chan struct{}),
				hold: func(offset int64) bool { return offset == at(0) || offset == at(1) || offset == at(3) },
				fail: func(offset int64) bool { return offset == at(2) },
			}
			f, err := copc.Open(t.Context(), st, "f", &copc.Options{Concurrency: 1, Requests: 4, MergeGap: -1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Nodes(t.Context(), copc.Query{}); err != nil {
				t.Fatal(err)
			}
			before := len(st.offsets)
			var wg sync.WaitGroup
			wg.Go(func() {
				_, err := f.Query(t.Context(), copc.Query{})
				if n := st.underWay.Load(); n != 0 {
					t.Errorf("%d requests are under way after the query", n)
				}
				if errors.Is(err, errUnavailable) == damaged || damaged && !strings.Contains(err.Error(), "node "+entries[1].Key.String()) {
					t.Errorf("a damaged chunk %v: %v", damaged, err)
				}
			})
			synctest.Wait()
			close(st.gate)
			wg.Wait()
			// The fourth starts at the same time as the third, or not at all if that has
			// failed already.
			if got := st.offsets[before:]; len(got) < 3 || len(got) > 4 {
				t.Errorf("%d requests, though the third failed: %v", len(got), got)
			}
		})
	}
}

// A query whose context ends stops waiting for its requests, and leaves none behind.
func TestCancelRequests(t *testing.T) {
	data, entries, _ := chunksInARow(t, 40)
	for _, concurrency := range []int{1, 4} {
		synctest.Test(t, func(t *testing.T) {
			first, last := int64(entries[2].Offset), int64(entries[39].Offset)
			st := &failStore{Store: storeWith(t, data), gate: make(chan struct{}), hold: func(offset int64) bool { return first <= offset && offset <= last }}
			f, err := copc.Open(t.Context(), st, "f", &copc.Options{Concurrency: concurrency, MergeGap: -1})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			start := time.Now()
			if _, err := f.Query(ctx, copc.Query{Fields: las.XYZ}); !errors.Is(err, context.DeadlineExceeded) {
				t.Error(err)
			}
			if d := time.Since(start); d != time.Minute+time.Second {
				t.Errorf("the query took %v", d)
			}
			if n := st.underWay.Load(); n != 0 {
				t.Errorf("%d requests are under way after the query", n)
			}
		})
	}
}
