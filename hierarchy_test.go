package copc_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
)

// flatTree returns a COPC file with the octree of a survey, whose points lie on a surface:
// each node has four children, down to a level. A node holds one point, since only the
// hierarchy matters here.
func flatTree(t *testing.T, levels int32, pageEntries int) []byte {
	t.Helper()
	out := &las.MemoryOutput{}
	w, err := copc.NewWriter(out, header(6), copc.Info{CenterX: 512, CenterY: 512, CenterZ: 512, HalfSize: 512, Spacing: 8}, &copc.WriterOptions{
		VLRs:        []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("WKT\x00")}},
		PageEntries: pageEntries,
	})
	if err != nil {
		t.Fatal(err)
	}
	enc, err := copc.NewChunkEncoder(6, 0)
	if err != nil {
		t.Fatal(err)
	}
	record := make([]byte, 30)
	chunk, err := enc.EncodeRecords(nil, record, 1)
	if err != nil {
		t.Fatal(err)
	}
	inv := las.Inventory{Format: 6}
	inv.AddRecords(record, 1, 30)
	for level := range levels {
		for x := range int32(1) << level {
			for y := range int32(1) << level {
				if err := w.WriteChunk(copc.Key{Level: level, X: x, Y: y}, chunk, &inv); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Data
}

// square is a query of a square, at every height.
func square(minX, minY, side float64) copc.Query {
	return copc.Query{Bounds: las.Bounds{MinX: minX, MinY: minY, MinZ: -1e9, MaxX: minX + side, MaxY: minY + side, MaxZ: 1e9}}
}

// walkOrder returns the nodes of a file that a query reaches, in the order in which a walk
// down the octree meets them: a node, and then what is below each of its children.
func walkOrder(t *testing.T, f *copc.File, q copc.Query) (nodes []copc.Entry) {
	t.Helper()
	all := map[copc.Key]copc.Entry{}
	if err := f.Walk(t.Context(), func(e copc.Entry) error {
		all[e.Key] = e
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var visit func(k copc.Key)
	visit = func(k copc.Key) {
		e, ok := all[k]
		if !ok || q.Bounds != (las.Bounds{}) && !f.Info().Cube(k).Overlaps(q.Bounds) {
			return
		}
		if e.PointCount > 0 {
			nodes = append(nodes, e)
		}
		for i := range 8 {
			visit(k.Child(i))
		}
	}
	visit(copc.RootKey)
	return nodes
}

// The links of a hierarchy page are known together, so the pages they point to don't wait
// for one another: a query waits once for the root page, and once for each level of pages
// below it. It reads only the pages it needs, and little of what lies between them.
func TestPagesTogether(t *testing.T) {
	// The pages of 25 entries are three deep. Those of the usual size are two.
	deep, wide := flatTree(t, 6, 25), flatTree(t, 7, 0)
	for _, c := range []struct {
		name  string
		data  []byte
		q     copc.Query
		pages int   // that it needs
		want  []int // the requests of each round
	}{
		{"all of a deep hierarchy", deep, copc.Query{}, 245, []int{1, 1, 1}},
		{"a quarter of a deep hierarchy", deep, square(1, 1, 510), 53, []int{1, 1, 1}},
		{"a small box in a deep hierarchy", deep, square(300, 300, 1), 2, []int{1, 1}},
		{"all of a wide hierarchy", wide, copc.Query{}, 343, []int{1, 1}},
		{"a box in a wide hierarchy", wide, square(800, 800, 100), 26, []int{1, 1}},
		{"a small box in a wide hierarchy", wide, square(900, 900, 1), 2, []int{1, 1}},
		{"the first levels", wide, copc.Query{Resolution: 1}, 1, []int{1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := &roundStore{Store: storeWith(t, c.data)}
				// Room for the pages it needs, and for no other.
				f, err := copc.Open(t.Context(), st, "f", &copc.Options{MaxHierarchyPages: c.pages, Concurrency: 1})
				if err != nil {
					t.Fatal(err)
				}
				var nodes []copc.Entry
				got := st.rounds(t, func() {
					if nodes, err = f.Nodes(t.Context(), c.q); err != nil {
						t.Error(err)
					}
				})
				if !slices.Equal(got, c.want) {
					t.Errorf("requests in each round: %v, want %v", got, c.want)
				}
				if c.q.Resolution == 0 {
					full, err := copc.Open(t.Context(), st, "f", nil)
					if err != nil {
						t.Fatal(err)
					}
					if want := walkOrder(t, full, c.q); !slices.Equal(nodes, want) {
						t.Errorf("%d nodes, and a walk meets %d, or in another order", len(nodes), len(want))
					}
				}
				few, err := copc.Open(t.Context(), st, "f", &copc.Options{MaxHierarchyPages: c.pages - 1})
				if err != nil {
					t.Fatal(err)
				}
				if c.pages > 1 {
					if _, err := few.Nodes(t.Context(), c.q); err == nil {
						t.Errorf("%d pages passed a limit of %d", c.pages, c.pages-1)
					}
				}
			})
		})
	}
}

// pagesOf returns where the hierarchy pages of a file are, the root's first and then the
// others in the order of the file.
func pagesOf(t *testing.T, data []byte) []zarr.ByteRange {
	t.Helper()
	rs := &rangeStore{Store: storeWith(t, data)}
	f, err := copc.Open(t.Context(), rs, "f", &copc.Options{MergeGap: -1, Requests: 1})
	if err != nil {
		t.Fatal(err)
	}
	opened := len(rs.ranges)
	if err := f.Walk(t.Context(), func(copc.Entry) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return rs.ranges[opened:]
}

// If pages can't be read together, a walk reads them one at a time and ends at the first
// that fails, in its own order and not in that of the file. What it has read is kept.
func TestPagesThatFail(t *testing.T) {
	data := flatTree(t, 3, 9)
	pages := pagesOf(t, data)
	if len(pages) != 4 {
		t.Fatalf("pages %v", pages)
	}
	root, a, b, c := pages[0], pages[1], pages[2], pages[3]
	all := zarr.ByteRange{Offset: a.Offset, Length: c.Offset + c.Length - a.Offset}
	holds := func(r, page zarr.ByteRange) bool { return r.Offset <= page.Offset && page.Offset < r.Offset+r.Length }
	rs := &rangeStore{Store: storeWith(t, data)}
	f, err := copc.Open(t.Context(), rs, "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		interrupt func(r zarr.ByteRange) bool
		want      []zarr.ByteRange
	}{
		// The walk needs b, a and c, in this order.
		{func(r zarr.ByteRange) bool { return holds(r, a) || holds(r, c) }, []zarr.ByteRange{root, all, b, a}},
		{func(r zarr.ByteRange) bool { return holds(r, c) }, []zarr.ByteRange{all, a, c}},
		{nil, []zarr.ByteRange{c}},
		{nil, nil},
	} {
		rs.ranges, rs.interrupt = nil, step.interrupt
		nodes, err := f.Nodes(t.Context(), copc.Query{})
		if step.interrupt == nil && (err != nil || len(nodes) != 21) || step.interrupt != nil && !errors.Is(err, errInterrupted) {
			t.Errorf("%d nodes, %v", len(nodes), err)
		}
		if !slices.Equal(rs.ranges, step.want) {
			t.Errorf("read %v, want %v", rs.ranges, step.want)
		}
	}
}

// Queries at the same time don't read a page twice. If the one that reads the pages gives
// up, the other reads them itself.
func TestPagesForTwoQueries(t *testing.T) {
	data := flatTree(t, 3, 9)
	pages := pagesOf(t, data)
	for _, giveUp := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			st := &failStore{Store: storeWith(t, data), gate: make(chan struct{}), hold: func(offset int64) bool { return offset >= pages[1].Offset }}
			f, err := copc.Open(t.Context(), st, "f", nil)
			if err != nil {
				t.Fatal(err)
			}
			opened := len(st.offsets)
			query := func(ctx context.Context) chan error {
				done := make(chan error, 1)
				go func() {
					nodes, err := f.Nodes(ctx, copc.Query{})
					if err == nil && len(nodes) != 21 {
						t.Errorf("%d nodes", len(nodes))
					}
					done <- err
				}()
				synctest.Wait()
				return done
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first, second := query(ctx), query(t.Context())
			// The root page, and the others with one request for both queries.
			want := 2
			if giveUp {
				cancel()
				if err := <-first; !errors.Is(err, context.Canceled) {
					t.Errorf("the query that gave up: %v", err)
				}
				// The page that the second waited for, and then the other two.
				want = 4
			}
			close(st.gate)
			if err := <-second; err != nil {
				t.Errorf("the other query: %v", err)
			}
			if !giveUp {
				if err := <-first; err != nil {
					t.Error(err)
				}
			}
			if got := len(st.offsets) - opened; got != want {
				t.Errorf("the first gave up %v: %d requests, want %d", giveUp, got, want)
			}
		})
	}
}

// Walk loads no other pages for a caller that stops it on the root page.
func TestWalkStopsEarly(t *testing.T) {
	data := flatTree(t, 3, 9)
	st := &countStore{Store: storeWith(t, data)}
	f, err := copc.Open(t.Context(), st, "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	before := st.requests.Load()
	stop := errors.New("enough")
	if err := f.Walk(t.Context(), func(copc.Entry) error { return stop }); !errors.Is(err, stop) {
		t.Error(err)
	}
	if n := st.requests.Load() - before; n != 1 {
		t.Errorf("%d requests", n)
	}
}
