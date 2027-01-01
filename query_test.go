package copc_test

import (
	"encoding/binary"
	"math"
	"reflect"
	"testing"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
)

// A small box selects few of the points in the nodes that it reaches. Its answer, and each
// batch of QueryChunks, holds the memory of those and not of all that were decoded, and is
// the same as if all of them had stayed.
func TestAnswersOfTheirOwnSize(t *testing.T) {
	nodes := map[copc.Key]int{copc.RootKey: 3000}
	for i := range 8 {
		nodes[copc.RootKey.Child(i)] = 2000
	}
	data, _ := writeNodes(t, nodes, 0)
	f, err := copc.Open(t.Context(), storeWith(t, data), "f", &copc.Options{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	// check compares an answer to the points that a box selects of those decoded for it.
	check := func(name string, got, decoded *las.Points, b las.Bounds, fields las.Field) {
		t.Helper()
		mask := make([]bool, decoded.Len())
		n := 0
		for i := range mask {
			if mask[i] = b.Contains(decoded.RealX(i), decoded.RealY(i), decoded.RealZ(i)); mask[i] {
				n++
			}
		}
		decoded.Keep(mask)
		if fields&las.XYZ == 0 {
			decoded.X, decoded.Y, decoded.Z = nil, nil, nil
			decoded.Fields &^= las.XYZ
		}
		// DeepEqual tells a column that is nil from one without points.
		if !reflect.DeepEqual(got, decoded) {
			t.Errorf("%s: %d points, want %d, or others", name, got.Len(), n)
		}
		if room := cap(got.Classification); room > 2*n+64 {
			t.Errorf("%s: room for %d points in an answer of %d", name, room, n)
		}
	}
	for _, c := range []struct {
		name   string
		bounds las.Bounds
		fields las.Field
	}{
		{"a small box", las.Bounds{MinX: 20, MinY: 30, MinZ: 0, MaxX: 25, MaxY: 35, MaxZ: 100}, las.XYZ | las.Classification},
		{"a small box without XYZ", las.Bounds{MinX: 20, MinY: 30, MinZ: 0, MaxX: 25, MaxY: 35, MaxZ: 100}, las.GPSTime | las.Classification},
		{"all fields", las.Bounds{MinX: 20, MinY: 30, MinZ: 0, MaxX: 25, MaxY: 35, MaxZ: 100}, las.All},
		{"no points", las.Bounds{MinX: 20.001, MinY: 30.001, MinZ: 0, MaxX: 20.002, MaxY: 30.002, MaxZ: 100}, las.XYZ | las.Classification},
		{"most of the points", las.Bounds{MinX: 1, MinY: 1, MinZ: 0, MaxX: 99, MaxY: 99, MaxZ: 100}, las.XYZ | las.Classification},
	} {
		q := copc.Query{Bounds: c.bounds, Fields: c.fields}
		entries, err := f.Nodes(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		// decoded returns the points of some nodes, in the order of a query.
		decoded := func(entries []copc.Entry) *las.Points {
			var all *las.Points
			for _, e := range entries {
				p, err := f.ReadNode(t.Context(), e, c.fields|las.XYZ)
				if err != nil {
					t.Fatal(err)
				}
				if all == nil {
					all = p
				} else if err := all.AppendPoints(p); err != nil {
					t.Fatal(err)
				}
			}
			return all
		}
		got, err := f.Query(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		check(c.name, got, decoded(entries), c.bounds, c.fields)
		for p, err := range f.QueryChunks(t.Context(), q) { // eight nodes at a time
			if err != nil {
				t.Fatal(err)
			}
			batch := entries[:min(8, len(entries))]
			entries = entries[len(batch):]
			check(c.name+", a batch", p, decoded(batch), c.bounds, c.fields)
		}
		if len(entries) > 0 {
			t.Errorf("%s: %d nodes are left", c.name, len(entries))
		}
	}
}

// Bounds select no points of a file whose header has a scale that is not a number. That is
// an answer, not an error.
func TestQueryWithoutAScale(t *testing.T) {
	data, _ := writeNodes(t, map[copc.Key]int{copc.RootKey: 100}, 0)
	binary.LittleEndian.PutUint64(data[131:], math.Float64bits(math.NaN()))
	f, err := copc.Open(t.Context(), storeWith(t, data), "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	q := copc.Query{Bounds: las.Bounds{MinX: 10, MinY: 10, MinZ: 0, MaxX: 90, MaxY: 90, MaxZ: 100}}
	if p, err := f.Query(t.Context(), q); err != nil || p.Len() != 0 || !math.IsNaN(p.Scale[0]) {
		t.Errorf("%v, %v", p, err)
	}
}
