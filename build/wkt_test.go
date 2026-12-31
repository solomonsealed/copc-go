package build_test

import (
	"context"
	"strings"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/build"
	"github.com/solomonsealed/copc-go/las"
)

// An input's WKT counts wherever LAS 1.4 lets it be, in a VLR or in an EVLR.
func TestWKTInEVLR(t *testing.T) {
	ctx := context.Background()
	store := zarr.NewMemoryStore()
	record := func(wkt string) []las.VLR {
		return []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte(wkt + "\x00")}}
	}
	for key, records := range map[string][2][]las.VLR{ // VLRs and EVLRs
		"vlr.las":   {record("here"), nil},
		"evlr.las":  {nil, record("here")},
		"other.las": {nil, record("there")},
		"none.las":  {nil, {{UserID: "someone", RecordID: 1, Data: []byte("else")}}},
	} {
		p := las.NewPoints(6, 0, las.All, 100)
		for i := range p.Len() {
			p.X[i] = int32(i)
		}
		h := &las.Header{VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: 30, Scale: [3]float64{1, 1, 1}, GlobalEncoding: las.EncodingWKT}
		var file las.MemoryOutput
		w, err := las.NewWriter(&file, h, records[0], records[1])
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WritePoints(p); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := store.Set(ctx, key, file.Data); err != nil {
			t.Fatal(err)
		}
	}
	const different, missing = "different coordinate reference systems", "no WKT record"
	for _, c := range []struct{ inputs, wkt, err string }{
		{"evlr.las", "here", ""},
		{"evlr.las vlr.las", "here", ""},
		{"vlr.las evlr.las", "here", ""},
		{"evlr.las other.las", "", different},
		{"vlr.las none.las", "", different},
		{"none.las", "", missing},
	} {
		opts := build.Options{}
		for _, key := range strings.Fields(c.inputs) {
			opts.Inputs = append(opts.Inputs, copc.Input{Store: store, Key: key})
		}
		var out las.MemoryOutput
		if err := build.Run(ctx, opts, &out); err != nil {
			if c.err == "" || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: %v", c.inputs, err)
			}
			continue
		}
		if err := store.Set(ctx, "out", out.Data); err != nil {
			t.Fatal(err)
		}
		f, err := copc.Open(ctx, store, "out", nil)
		if err != nil {
			t.Fatal(err)
		}
		if f.CRS() != c.wkt || c.err != "" {
			t.Errorf("%s: built with WKT %q", c.inputs, f.CRS())
		}
	}
}
