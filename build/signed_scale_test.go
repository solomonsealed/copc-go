package build_test

import (
	"context"
	"fmt"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/build"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

func TestBuildWithSignedScales(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scale [3]float64
	}{
		{"positive", [3]float64{0.125, 0.25, 0.5}},
		{"negative x", [3]float64{-0.125, 0.25, 0.5}},
		{"negative y and z", [3]float64{0.125, -0.25, -0.5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const n = 7
			offset := [3]float64{50, 100, 200}
			p := las.NewPoints(6, 0, las.All, n)
			p.Scale, p.Offset = tc.scale, offset
			want := make(map[[3]int32]int, n)
			lo, hi := offset, offset
			for i := range n {
				p.X[i], p.Y[i], p.Z[i] = 80*int32(i), 20*int32(i), 12*int32(i)
				p.ReturnNumber[i], p.NumberOfReturns[i] = 1, 1
				want[[3]int32{p.X[i], p.Y[i], p.Z[i]}]++
				for axis, raw := range [3]int32{p.X[i], p.Y[i], p.Z[i]} {
					v := las.Real(raw, tc.scale[axis], offset[axis])
					lo[axis], hi[axis] = min(lo[axis], v), max(hi[axis], v)
				}
			}
			lasData := writeLAS(t, p, "test")
			lasHeader, _, err := las.ParseHeader(lasData)
			if err != nil {
				t.Fatal(err)
			}
			if lasHeader.Min != lo || lasHeader.Max != hi {
				t.Errorf("LAS header bounds = %v to %v, want %v to %v", lasHeader.Min, lasHeader.Max, lo, hi)
			}
			lazOut := &las.MemoryOutput{}
			lazHeaderIn := &las.Header{VersionMajor: 1, VersionMinor: 4, Format: 6,
				RecordLength: 30, Scale: tc.scale, Offset: offset}
			lazWriter, err := laz.NewWriter(lazOut, lazHeaderIn, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := lazWriter.WritePoints(p); err != nil {
				t.Fatal(err)
			}
			if err := lazWriter.Close(); err != nil {
				t.Fatal(err)
			}
			lazHeader, _, err := las.ParseHeader(lazOut.Data)
			if err != nil {
				t.Fatal(err)
			}
			if lazHeader.Min != lo || lazHeader.Max != hi {
				t.Errorf("LAZ header bounds = %v to %v, want %v to %v", lazHeader.Min, lazHeader.Max, lo, hi)
			}
			// LASzip and laspy store the coordinates of the raw extrema, so their box is
			// inside out on an axis with a negative scale.
			inverted := editHeader(t, lasData, func(h *las.Header) {
				for axis, s := range tc.scale {
					if s < 0 {
						h.Min[axis], h.Max[axis] = h.Max[axis], h.Min[axis]
					}
				}
			})
			store := zarr.NewMemoryStore()
			for key, data := range map[string][]byte{"ordered.las": lasData, "inverted.las": inverted} {
				if err := store.Set(ctx, key, data); err != nil {
					t.Fatal(err)
				}
			}
			for _, key := range []string{"ordered.las", "inverted.las"} {
				for _, scan := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/scan=%t", key, scan), func(t *testing.T) {
						f := buildAndOpen(t, store, build.Options{
							Inputs:     []copc.Input{{Store: store, Key: key}},
							ScanBounds: scan, Concurrency: 1, MaxMemory: 8 << 20,
						})
						hdr := f.Header()
						if hdr.Min != lo || hdr.Max != hi || hdr.Scale != tc.scale || hdr.Offset != offset || hdr.PointCount != n {
							t.Fatalf("COPC header bounds %v to %v, scale %v, offset %v, point count %d", hdr.Min, hdr.Max, hdr.Scale, hdr.Offset, hdr.PointCount)
						}
						checkPoints(t, f, want)
					})
				}
			}
		})
	}
}

// A header's bounds may be up to a raw unit of its own scale off its points'. When an
// input's scale is coarser than the output's, the cube must allow for that unit.
func TestBuildCoarserInputHeader(t *testing.T) {
	ctx := context.Background()
	fine := las.NewPoints(6, 0, las.All, 1)
	fine.Scale = [3]float64{0.001, 0.001, 0.001}
	fine.ReturnNumber[0], fine.NumberOfReturns[0] = 1, 1
	coarse := las.NewPoints(6, 0, las.All, 2)
	coarse.Scale = [3]float64{0.01, 0.01, 0.01}
	for i := range 2 {
		coarse.X[i], coarse.Y[i], coarse.Z[i] = 50*int32(i+1), 50, 50
		coarse.ReturnNumber[i], coarse.NumberOfReturns[i] = 1, 1
	}
	store := zarr.NewMemoryStore()
	if err := store.Set(ctx, "fine.las", writeLAS(t, fine, "test")); err != nil {
		t.Fatal(err)
	}
	// Short of the point by 0.009: less than a raw unit of 0.01, but more than one of
	// the output's 0.001.
	off := editHeader(t, writeLAS(t, coarse, "test"), func(h *las.Header) { h.Max[0] -= 0.009 })
	if err := store.Set(ctx, "coarse.las", off); err != nil {
		t.Fatal(err)
	}
	f := buildAndOpen(t, store, build.Options{
		Inputs:      []copc.Input{{Store: store, Key: "fine.las"}, {Store: store, Key: "coarse.las"}},
		Concurrency: 1, MaxMemory: 8 << 20,
	})
	checkPoints(t, f, map[[3]int32]int{{0, 0, 0}: 1, {500, 500, 500}: 1, {1000, 500, 500}: 1})
}

// editHeader returns a copy of a LAS file with its header changed.
func editHeader(t *testing.T, data []byte, edit func(*las.Header)) []byte {
	t.Helper()
	h, _, err := las.ParseHeader(data)
	if err != nil {
		t.Fatal(err)
	}
	edit(h)
	out := append([]byte(nil), data...)
	copy(out, h.Marshal())
	return out
}

// buildAndOpen builds a COPC file, opens it, and validates it deeply.
func buildAndOpen(t *testing.T, store *zarr.MemoryStore, opts build.Options) *copc.File {
	t.Helper()
	ctx := context.Background()
	out := &las.MemoryOutput{}
	if err := build.Run(ctx, opts, out); err != nil {
		t.Fatal(err)
	}
	key := t.Name() + ".copc.laz"
	if err := store.Set(ctx, key, out.Data); err != nil {
		t.Fatal(err)
	}
	f, err := copc.Open(ctx, store, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := f.Validate(ctx, true)
	if err != nil || len(rep.Errors) > 0 || len(rep.Warnings) > 0 {
		t.Errorf("validate: %v, %+v", err, rep)
	}
	return f
}

// checkPoints checks that a file has the points want counts, in raw coordinates.
func checkPoints(t *testing.T, f *copc.File, want map[[3]int32]int) {
	t.Helper()
	got, err := f.Query(context.Background(), copc.Query{Fields: las.All})
	if err != nil {
		t.Fatal(err)
	}
	missing := make(map[[3]int32]int, len(want))
	for key, count := range want {
		missing[key] = count
	}
	for i := range got.Len() {
		key := [3]int32{got.X[i], got.Y[i], got.Z[i]}
		if missing[key] == 0 {
			t.Errorf("unexpected or duplicate point %v", key)
			continue
		}
		if missing[key]--; missing[key] == 0 {
			delete(missing, key)
		}
	}
	if len(missing) != 0 {
		t.Errorf("missing points %v", missing)
	}
}
