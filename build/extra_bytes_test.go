package build_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/build"
	"github.com/solomonsealed/copc-go/las"
)

// Tiles of a survey have the same extra bytes, and each records the minimum and maximum of
// its own points. They build together, and the output records no limits that aren't its
// own. What says how to read the bytes has to agree.
func TestExtraByteLimits(t *testing.T) {
	const minMax = las.ExtraOptionMin | las.ExtraOptionMax
	double := func(v float64) (b [8]byte) {
		binary.LittleEndian.PutUint64(b[:], math.Float64bits(v))
		return b
	}
	reflectance := las.ExtraDim{Name: "reflectance", Type: las.ExtraFloat32, Options: minMax | las.ExtraOptionNoData, NoData: double(-99), Min: double(-3), Max: double(2)}
	width := las.ExtraDim{Name: "width", Type: las.ExtraInt16, Options: minMax | las.ExtraOptionScale | las.ExtraOptionOffset, Min: [8]byte{1}, Max: [8]byte{9}, Scale: 0.1, Offset: 3}
	normal := las.ExtraDim{Name: "normal", Type: 24, Options: minMax | las.ExtraOptionScale, Scale: 0.5, Min: [8]byte{1}, Max: [8]byte{9}, // three int16
		Rest: [2]las.ExtraElement{{Scale: 0.25, Min: [8]byte{2}, Max: [8]byte{8}}, {Scale: 0.125, Min: [8]byte{3}, Max: [8]byte{7}}}}
	raw := las.ExtraDim{Name: "raw", Type: las.ExtraUndocumented, Options: 6} // bytes, which are the bits of minMax
	with := func(d las.ExtraDim, change func(d *las.ExtraDim)) las.ExtraDim {
		change(&d)
		return d
	}
	noLimits := func(d las.ExtraDim) las.ExtraDim {
		d.Options &^= minMax
		d.Min, d.Max, d.Rest[0].Min, d.Rest[0].Max, d.Rest[1].Min, d.Rest[1].Max = [8]byte{}, [8]byte{}, [8]byte{}, [8]byte{}, [8]byte{}, [8]byte{}
		return d
	}
	for _, c := range []struct {
		name string
		a, b []las.ExtraDim
		want []las.ExtraDim // or nil if the inputs don't go together
	}{
		{"other limits", []las.ExtraDim{reflectance}, []las.ExtraDim{with(reflectance, func(d *las.ExtraDim) { d.Min, d.Max = double(-1), double(5) })}, []las.ExtraDim{noLimits(reflectance)}},
		{"the same limits", []las.ExtraDim{reflectance, width}, []las.ExtraDim{reflectance, width}, []las.ExtraDim{reflectance, width}},
		{"limits in one input", []las.ExtraDim{noLimits(width)}, []las.ExtraDim{width}, []las.ExtraDim{noLimits(width)}},
		{"other limits in one dimension", []las.ExtraDim{raw, reflectance, width}, []las.ExtraDim{raw, reflectance, with(width, func(d *las.ExtraDim) { d.Max = [8]byte{8} })}, []las.ExtraDim{raw, reflectance, noLimits(width)}},
		{"other limits of a third value", []las.ExtraDim{normal}, []las.ExtraDim{with(normal, func(d *las.ExtraDim) { d.Rest[1].Max = [8]byte{6} })}, []las.ExtraDim{noLimits(normal)}},
		{"another name", []las.ExtraDim{width}, []las.ExtraDim{with(width, func(d *las.ExtraDim) { d.Name = "depth" })}, nil},
		{"another type", []las.ExtraDim{width}, []las.ExtraDim{with(width, func(d *las.ExtraDim) { d.Type = las.ExtraUint16 })}, nil},
		{"another scale", []las.ExtraDim{width}, []las.ExtraDim{with(width, func(d *las.ExtraDim) { d.Scale = 0.2 })}, nil},
		{"another offset", []las.ExtraDim{width}, []las.ExtraDim{with(width, func(d *las.ExtraDim) { d.Offset = 0 })}, nil},
		{"another no-data value", []las.ExtraDim{reflectance}, []las.ExtraDim{with(reflectance, func(d *las.ExtraDim) { d.NoData = double(-9) })}, nil},
		{"another scale of a second value", []las.ExtraDim{normal}, []las.ExtraDim{with(normal, func(d *las.ExtraDim) { d.Rest[0].Scale = 1 })}, nil},
		{"other sizes", []las.ExtraDim{raw, width}, []las.ExtraDim{with(raw, func(d *las.ExtraDim) { d.Options = 4 }), reflectance}, nil},
		{"another order", []las.ExtraDim{width, reflectance}, []las.ExtraDim{reflectance, width}, nil},
		{"one dimension more", []las.ExtraDim{raw}, []las.ExtraDim{width, reflectance}, nil},
	} {
		ctx := context.Background()
		store := zarr.NewMemoryStore()
		opts := build.Options{}
		var want [][]byte // each point's extra bytes, sorted
		for i, dims := range [][]las.ExtraDim{c.a, c.b} {
			described, err := las.ParseExtraBytes(las.MarshalExtraBytes(dims))
			if err != nil {
				t.Fatal(err)
			}
			last := described[len(described)-1]
			p := las.NewPoints(6, last.Start+last.Size, las.All, 50)
			p.Scale = [3]float64{0.01, 0.01, 0.01}
			rng := rand.New(rand.NewPCG(uint64(i), 0))
			for j := range p.Extra {
				p.Extra[j] = byte(rng.IntN(256))
			}
			for j := range p.Len() {
				p.X[j] = int32(1000*i + j)
				want = append(want, p.Extra[j*p.ExtraSize:(j+1)*p.ExtraSize])
			}
			key := string(rune('a' + i))
			file := writeLAS(t, p, "WKT", las.VLR{UserID: las.SpecUserID, RecordID: las.ExtraBytesRecordID, Data: las.MarshalExtraBytes(dims)})
			if err := store.Set(ctx, key, file); err != nil {
				t.Fatal(err)
			}
			opts.Inputs = append(opts.Inputs, copc.Input{Store: store, Key: key})
		}
		var out las.MemoryOutput
		err := build.Run(ctx, opts, &out)
		if c.want == nil {
			if err == nil || !strings.Contains(err.Error(), "b has other extra bytes than a") {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if err := store.Set(ctx, "out", out.Data); err != nil {
			t.Fatal(err)
		}
		f, err := copc.Open(ctx, store, "out", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := las.MarshalExtraBytes(f.ExtraDims()); !bytes.Equal(got, las.MarshalExtraBytes(c.want)) {
			t.Errorf("%s: the output has %+v, want %+v", c.name, f.ExtraDims(), c.want)
		}
		p, err := f.Query(ctx, copc.Query{})
		if err != nil {
			t.Fatal(err)
		}
		var got [][]byte
		for j := range p.Len() {
			got = append(got, p.Extra[j*p.ExtraSize:(j+1)*p.ExtraSize])
		}
		slices.SortFunc(got, bytes.Compare)
		slices.SortFunc(want, bytes.Compare)
		if !slices.EqualFunc(got, want, bytes.Equal) {
			t.Errorf("%s: the points' extra bytes changed", c.name)
		}
	}
}
