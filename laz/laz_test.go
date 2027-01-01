package laz_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// records returns n random records of a format.
func records(format uint8, extra, n int, seed uint32) []byte {
	size := las.MinRecordLength(format) + extra
	data := make([]byte, n*size)
	x := seed | 1
	for i := range data {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		data[i] = byte(x)
	}
	return data
}

func TestRoundTrip(t *testing.T) {
	for format := uint8(0); format <= 10; format++ {
		for _, extra := range []int{0, 1, 8} {
			for _, n := range []int{1, 2, 100, 1000} {
				v, err := laz.NewVLR(format, extra, 0)
				if err != nil {
					t.Fatal(err)
				}
				in := records(format, extra, n, uint32(format)*1000+uint32(extra)*10+uint32(n))
				enc, err := laz.NewEncoder(v)
				if err != nil {
					t.Fatal(err)
				}
				chunk, err := enc.EncodeRecords(nil, in, n)
				if err != nil {
					t.Fatalf("format %d, %d extra bytes, %d points: %v", format, extra, n, err)
				}
				// The VLR survives its own bytes.
				data, err := v.Marshal()
				if err != nil {
					t.Fatal(err)
				}
				v2, err := laz.ParseVLR(data)
				if err != nil {
					t.Fatal(err)
				}
				dec, err := laz.NewDecoder(v2, las.All)
				if err != nil {
					t.Fatal(err)
				}
				out := make([]byte, len(in))
				used, err := dec.DecodeRecords(out, chunk, n)
				if err != nil {
					t.Fatalf("format %d, %d extra bytes, %d points: %v", format, extra, n, err)
				}
				if used != len(chunk) {
					t.Errorf("format %d, %d extra bytes, %d points: decoding took %d of %d bytes", format, extra, n, used, len(chunk))
				}
				if !bytes.Equal(out, in) {
					t.Errorf("format %d, %d extra bytes, %d points: records changed", format, extra, n)
				}
			}
		}
	}
}

// The encoder and the decoder keep no state across chunks that matters: reusing
// them gives what fresh ones give.
func TestReuse(t *testing.T) {
	for _, format := range []uint8{3, 8, 10} {
		v, _ := laz.NewVLR(format, 3, 0)
		enc, _ := laz.NewEncoder(v)
		dec, _ := laz.NewDecoder(v, las.All)
		for i := range 5 {
			in := records(format, 3, 50+i, uint32(i)+7)
			chunk, err := enc.EncodeRecords(nil, in, 50+i)
			if err != nil {
				t.Fatal(err)
			}
			fresh, _ := laz.NewEncoder(v)
			want, _ := fresh.EncodeRecords(nil, in, 50+i)
			if !bytes.Equal(chunk, want) {
				t.Errorf("format %d, chunk %d: a reused encoder wrote other bytes", format, i)
			}
			out := make([]byte, len(in))
			if _, err := dec.DecodeRecords(out, chunk, 50+i); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out, in) {
				t.Errorf("format %d, chunk %d: a reused decoder read other records", format, i)
			}
		}
	}
}

func TestColumns(t *testing.T) {
	v, _ := laz.NewVLR(7, 0, 0)
	in := records(7, 0, 200, 99)
	enc, _ := laz.NewEncoder(v)
	chunk, err := enc.EncodeRecords(nil, in, 200)
	if err != nil {
		t.Fatal(err)
	}
	want := las.NewPoints(7, 0, las.All, 200)
	if err := want.Unpack(0, in, 200, 36); err != nil {
		t.Fatal(err)
	}
	dec, _ := laz.NewDecoder(v, las.XYZ|las.Classification)
	got := las.NewPoints(7, 0, las.XYZ|las.Classification, 300)
	if _, err := dec.Decode(got, 100, chunk, 200); err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		if got.X[100+i] != want.X[i] || got.Z[100+i] != want.Z[i] || got.Classification[100+i] != want.Classification[i] {
			t.Fatalf("point %d differs", i)
		}
	}
	if got.Intensity != nil || got.GPSTime != nil {
		t.Error("columns nobody asked for were allocated")
	}
	if _, err := dec.Decode(got, 200, chunk, 200); err == nil {
		t.Error("decoding past the end of the columns was accepted")
	}
}

func TestChunkTable(t *testing.T) {
	first := int64(1000)
	sizes := []int64{500, 70, 1, 123456}
	points := []uint64{10, 20, 1, 7}
	var chunks []laz.Chunk
	offset, point := first, uint64(0)
	for i := range sizes {
		chunks = append(chunks, laz.Chunk{Offset: offset, Size: sizes[i], FirstPoint: point, Points: points[i]})
		offset += sizes[i]
		point += points[i]
	}
	v, _ := laz.NewVLR(6, 0, laz.VariableChunkSize)
	table, err := laz.AppendChunkTable(nil, chunks, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := laz.ParseChunkTable(table, v, first, offset, point, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(chunks) {
		t.Errorf("variable chunks: read %v, want %v", got, chunks)
	}

	fixed, _ := laz.NewVLR(1, 0, 10)
	for i := range chunks {
		chunks[i].FirstPoint, chunks[i].Points = uint64(10*i), 10
	}
	chunks[3].Points = 5
	table, err = laz.AppendChunkTable(nil, chunks, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err = laz.ParseChunkTable(table, fixed, first, offset, 35, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(chunks) {
		t.Errorf("fixed chunks: read %v, want %v", got, chunks)
	}

	// A table that can't be used lets a reader of fixed chunks carry on, and ends
	// any other.
	bad := bytes.Clone(table)
	binary.LittleEndian.PutUint32(bad, 1)
	if _, err := laz.ParseChunkTable(bad, fixed, first, offset, 35, 0); !errors.Is(err, laz.ErrBadChunkTable) {
		t.Errorf("wrong version: %v", err)
	}
	if _, err := laz.ParseChunkTable(table, fixed, first, offset, 41, 0); !errors.Is(err, laz.ErrBadChunkTable) {
		t.Errorf("too few chunks: %v", err)
	}
	if _, err := laz.ParseChunkTable(table, fixed, first, offset, 35, 2); err == nil || errors.Is(err, laz.ErrBadChunkTable) {
		t.Errorf("more chunks than the limit: %v", err)
	}
	// Entries past the points are not kept, but they are read: LASzip refuses a bad one.
	if c, err := laz.ParseChunkTable(table, fixed, first, offset, 20, 0); err != nil || len(c) != 2 {
		t.Errorf("a table with chunks past the points: %d chunks, %v", len(c), err)
	}
	if _, err := laz.ParseChunkTable(table[:6], fixed, first, offset, 35, 0); err == nil || errors.Is(err, laz.ErrBadChunkTable) {
		t.Errorf("cut short: %v", err)
	}
	if _, err := laz.ParseChunkTable(table, fixed, first, offset-10, 35, 0); err == nil || errors.Is(err, laz.ErrBadChunkTable) {
		t.Errorf("chunks past the table: %v", err)
	}
	huge := bytes.Clone(table)
	binary.LittleEndian.PutUint32(huge[4:], 1<<31)
	if _, err := laz.ParseChunkTable(huge, fixed, first, offset, 35, 0); err == nil || errors.Is(err, laz.ErrBadChunkTable) {
		t.Errorf("more chunks than bytes: %v", err)
	}
	if c, err := laz.ParseChunkTable(binary.LittleEndian.AppendUint64(nil, 0), fixed, first, first, 0, 0); err != nil || c != nil {
		t.Errorf("no chunks for no points: %v, %v", c, err)
	}
}

// A writer takes no points after it has written its table, which would leave a file that
// says more than it holds.
func TestWriterStages(t *testing.T) {
	v := records(6, 0, 1, 1)
	out := &las.MemoryOutput{}
	h := &las.Header{VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: 30, Scale: [3]float64{1, 1, 1}}
	w, err := laz.NewWriter(out, h, nil, &laz.WriterOptions{ChunkSize: laz.VariableChunkSize})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRecords(v, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := w.FinishPoints(); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRecords(v, 1); !errors.Is(err, laz.ErrFinished) {
		t.Errorf("WriteRecords after FinishPoints: %v", err)
	}
	if err := w.EndChunk(); !errors.Is(err, laz.ErrFinished) {
		t.Errorf("EndChunk after FinishPoints: %v", err)
	}
	inv := las.Inventory{Format: 6}
	if err := w.WriteChunk([]byte{1}, &inv); !errors.Is(err, laz.ErrFinished) {
		t.Errorf("WriteChunk after FinishPoints: %v", err)
	}
	if err := w.AddEVLR(las.VLR{UserID: "e"}); err != nil {
		t.Errorf("an EVLR after FinishPoints: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.AddEVLR(las.VLR{UserID: "e"}); !errors.Is(err, las.ErrClosed) {
		t.Errorf("AddEVLR after Close: %v", err)
	}
	if err := w.Close(); !errors.Is(err, las.ErrClosed) {
		t.Errorf("Close after Close: %v", err)
	}
	if err := w.WriteRecords(v, 1); !errors.Is(err, las.ErrClosed) {
		t.Errorf("WriteRecords after Close: %v", err)
	}
}

// A header copied from another file must not point at that file's EVLRs, and points
// with another scale must not go in as they are.
func TestWriterHeaderCopies(t *testing.T) {
	h := &las.Header{
		VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: 30, Scale: [3]float64{0.01, 0.01, 0.01},
		EVLRCount: 3, EVLRStart: 123456, WaveformStart: 99,
	}
	out := &las.MemoryOutput{}
	w, err := laz.NewWriter(out, h, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := las.NewPoints(6, 0, las.All, 1)
	p.Scale = [3]float64{1, 1, 1}
	if err := w.WritePoints(p); err == nil {
		t.Error("points with another scale were accepted")
	}
	p.Scale = h.Scale
	if err := w.WritePoints(p); err != nil {
		t.Error(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, _, err := las.ParseHeader(out.Data)
	if err != nil {
		t.Fatal(err)
	}
	if got.EVLRCount != 0 || got.EVLRStart != 0 || got.WaveformStart != 0 {
		t.Errorf("EVLRs %d at %d, waveform at %d", got.EVLRCount, got.EVLRStart, got.WaveformStart)
	}
}

func TestVLRRefuses(t *testing.T) {
	v, _ := laz.NewVLR(3, 2, 0)
	good, _ := v.Marshal()
	for name, edit := range map[string]func([]byte) []byte{
		"too short":        func(d []byte) []byte { return d[:33] },
		"misaligned items": func(d []byte) []byte { return d[:len(d)-1] },
		"item count":       func(d []byte) []byte { d[32]++; return d },
		"compressor":       func(d []byte) []byte { d[0] = 7; return d },
		"coder":            func(d []byte) []byte { d[2] = 1; return d },
		"item type":        func(d []byte) []byte { d[34] = 99; return d },
		"item size":        func(d []byte) []byte { d[36] = 21; return d },
		"item version":     func(d []byte) []byte { d[38] = 9; return d },
	} {
		if v, err := laz.ParseVLR(edit(bytes.Clone(good))); err == nil {
			t.Errorf("%s: accepted %+v", name, v)
		}
	}
	if _, err := laz.NewVLR(11, 0, 0); err == nil {
		t.Error("point format 11 was accepted")
	}
	if _, err := laz.NewVLR(1, 0, laz.VariableChunkSize); err == nil {
		t.Error("variable chunks in format 1 were accepted")
	}
}

// Compressors and items that don't go together fail at setup, and bad chunks as
// errors, never as panics.
func TestDecoderRefuses(t *testing.T) {
	layered, _ := laz.NewVLR(6, 0, 0)
	layered.Compressor = laz.CompressorPointwiseChunked
	if _, err := laz.NewDecoder(layered, las.All); err == nil {
		t.Error("format 6 items with a pointwise compressor were accepted")
	}
	pointwise, _ := laz.NewVLR(1, 0, 0)
	pointwise.Compressor = laz.CompressorLayeredChunked
	if _, err := laz.NewDecoder(pointwise, las.All); err == nil {
		t.Error("format 1 items with the layered compressor were accepted")
	}
	none, _ := laz.NewVLR(1, 0, 0)
	none.Compressor = laz.CompressorNone
	if _, err := laz.NewDecoder(none, las.All); err == nil {
		t.Error("no compressor was accepted")
	}
	v, _ := laz.NewVLR(6, 0, 0)
	dec, _ := laz.NewDecoder(v, las.All)
	dst := make([]byte, 30*5)
	if _, err := dec.DecodeRecords(dst, nil, 5); err == nil {
		t.Error("an empty chunk was accepted")
	}
	if _, err := dec.DecodeRecords(dst[:10], nil, 5); err == nil {
		t.Error("too small a buffer was accepted")
	}
}

type chunkSeed struct {
	format, extra, version uint8
	n                      uint16
	chunk                  []byte
}

// Formats 6 to 10 are decoded layer by layer, 512 points at a time. Chunks that end
// around a block, and change their scanner channel within one, come back as they were.
// Fields that were not asked for hold the value of the first point, also all of the
// extra bytes, whatever the version of the items.
func TestLayeredBlocks(t *testing.T) {
	fields := map[las.Field][2]int{ // where they are in a record
		las.XYZ: {0, 12}, las.Intensity: {12, 14}, las.Classification: {16, 17}, las.UserData: {17, 18},
		las.ScanAngle: {18, 20}, las.PointSourceID: {20, 22}, las.GPSTime: {22, 30},
	}
	const extra = 20
	for format := uint8(6); format <= 10; format++ {
		for _, n := range []int{2, 512, 513, 514, 1025, 1500} {
			for _, version := range []uint16{3, 4} {
				v, err := laz.NewVLR(format, extra, 0)
				if err != nil {
					t.Fatal(err)
				}
				for i := range v.Items {
					v.Items[i].Version = version
				}
				in := records(format, extra, n, uint32(n)+uint32(format))
				enc, err := laz.NewEncoder(v)
				if err != nil {
					t.Fatal(err)
				}
				chunk, err := enc.EncodeRecords(nil, in, n)
				if err != nil {
					t.Fatal(err)
				}
				size := v.RecordLength()
				decode := func(fields las.Field) []byte {
					t.Helper()
					dec, err := laz.NewDecoder(v, fields)
					if err != nil {
						t.Fatal(err)
					}
					out := make([]byte, n*size)
					for range 2 { // the second time with models that were used
						clear(out)
						if used, err := dec.DecodeRecords(out, chunk, n); err != nil || used != len(chunk) {
							t.Fatalf("format %d, version %d, %d points: %d of %d bytes, %v", format, version, n, used, len(chunk), err)
						}
					}
					return out
				}
				if !bytes.Equal(decode(las.All), in) {
					t.Errorf("format %d, version %d, %d points: records changed", format, version, n)
				}
				for field, at := range fields {
					out := decode(field)
					for i := range n {
						got, want := out[i*size:(i+1)*size], in[i*size:(i+1)*size]
						if !bytes.Equal(got[at[0]:at[1]], want[at[0]:at[1]]) {
							t.Fatalf("format %d, version %d, %d points, field %x: point %d changed", format, version, n, field, i)
						}
						if !bytes.Equal(got[size-extra:], in[size-extra:size]) {
							t.Fatalf("format %d, version %d, %d points, field %x: point %d has extra bytes %x", format, version, n, field, i, got[size-extra:])
						}
					}
				}
			}
		}
	}
}

// A LASzip record can list more than one POINT14 item. Each has its own layers, and what
// follows one takes its scanner channel.
func TestSeveralPointItems(t *testing.T) {
	const n = 700
	var items []laz.Item
	var first, sizes, layers, want []byte
	encode := func(format uint8, seed uint32) ([]byte, int) {
		v, err := laz.NewVLR(format, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i := range v.Items {
			v.Items[i].Version = 4
		}
		in := records(format, 0, n, seed)
		enc, err := laz.NewEncoder(v)
		if err != nil {
			t.Fatal(err)
		}
		chunk, err := enc.EncodeRecords(nil, in, n)
		if err != nil {
			t.Fatal(err)
		}
		size, count := v.RecordLength(), map[uint8]int{6: 9, 7: 10, 8: 11}[format]
		items = append(items, v.Items...)
		first = append(first, chunk[:size]...)
		sizes = append(sizes, chunk[size+4:size+4+4*count]...)
		layers = append(layers, chunk[size+4+4*count:]...)
		return in, size
	}
	a, sizeA := encode(7, 1)
	b, sizeB := encode(6, 2)
	c, sizeC := encode(8, 3)
	for i := range n {
		want = append(append(append(want, a[i*sizeA:][:sizeA]...), b[i*sizeB:][:sizeB]...), c[i*sizeC:][:sizeC]...)
	}
	v, err := laz.NewVLR(6, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	v.Items = items
	dec, err := laz.NewDecoder(v, las.All)
	if err != nil {
		t.Fatal(err)
	}
	chunk := slices.Concat(first, []byte{0xBC, 2, 0, 0}, sizes, layers)
	got := make([]byte, len(want))
	if used, err := dec.DecodeRecords(got, chunk, n); err != nil || used != len(chunk) || !bytes.Equal(got, want) {
		t.Errorf("%d of %d bytes, %v, or other records", used, len(chunk), err)
	}
}

// A layer begins with four bytes, so one of fewer is cut short, also if no point of the
// chunk uses it.
func TestShortLayer(t *testing.T) {
	v, err := laz.NewVLR(6, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := laz.NewEncoder(v)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := enc.EncodeRecords(nil, make([]byte, 2*30), 2)
	if err != nil {
		t.Fatal(err)
	}
	const sizes, gpsTime = 30 + 4, 8 // the ninth layer, and the last: both points have the same time
	if binary.LittleEndian.Uint32(chunk[sizes+4*gpsTime:]) != 0 {
		t.Fatal("there is a layer of GPS times")
	}
	for n := range 4 {
		short := append(bytes.Clone(chunk), make([]byte, n)...)
		short[sizes+4*gpsTime] = byte(n)
		dec, err := laz.NewDecoder(v, las.All)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dec.DecodeRecords(make([]byte, 2*30), short, 2); (n == 0) != (err == nil) || n > 0 && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("a layer of %d bytes: %v", n, err)
		}
	}
}

// Items in an order that no point format has are still read, by other readers, and hold
// the same values.
func TestItemsInOtherOrder(t *testing.T) {
	const n, extra = 900, 3
	v, err := laz.NewVLR(5, extra, 0)
	if err != nil {
		t.Fatal(err)
	}
	other := *v
	other.Items = []laz.Item{v.Items[0], v.Items[4], v.Items[2], v.Items[1], v.Items[3]}
	at := map[uint16][2]int{}
	pos := 0
	for _, it := range v.Items {
		at[it.Type] = [2]int{pos, pos + int(it.Size)}
		pos += int(it.Size)
	}
	in := records(5, extra, n, 68)
	var moved []byte
	for i := range n {
		for _, it := range other.Items {
			moved = append(moved, in[i*pos:][at[it.Type][0]:at[it.Type][1]]...)
		}
	}
	for _, c := range []struct {
		v  *laz.VLR
		in []byte
	}{{v, in}, {&other, moved}} {
		enc, err := laz.NewEncoder(c.v)
		if err != nil {
			t.Fatal(err)
		}
		chunk, err := enc.EncodeRecords(nil, c.in, n)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := laz.NewDecoder(c.v, las.All)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]byte, len(c.in))
		for range 2 {
			if used, err := dec.DecodeRecords(out, chunk, n); err != nil || used != len(chunk) || !bytes.Equal(out, c.in) {
				t.Errorf("%v: %d of %d bytes, %v, or other records", c.v.Items, used, len(chunk), err)
			}
		}
	}
}

// ModelBytes is what a decoder's models take once random records have reached all their
// contexts, or up to a quarter more. These three formats have every type of item.
func TestModelBytes(t *testing.T) {
	heap := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	const n = 5000
	for _, format := range []uint8{5, 7, 10} {
		for _, version := range []uint16{1, 2, 3, 4} { // 1 for other readers of version 2
			if las.IsExtended(format) != (version > 2) {
				continue
			}
			for _, extra := range []int{0, 100} {
				v, err := laz.NewVLR(format, extra, 0)
				if err != nil {
					t.Fatal(err)
				}
				for i := range v.Items {
					if v.Items[i].Type != laz.ItemWavePacket13 {
						v.Items[i].Version = max(version, 2)
					}
				}
				if version == 1 { // an order of no point format, which is read item by item
					v.Items[1], v.Items[2] = v.Items[2], v.Items[1]
				}
				enc, err := laz.NewEncoder(v)
				if err != nil {
					t.Fatal(err)
				}
				chunk, err := enc.EncodeRecords(nil, records(format, extra, n, 1), n)
				if err != nil {
					t.Fatal(err)
				}
				dst := make([]byte, n*v.RecordLength())
				before := heap()
				dec, err := laz.NewDecoder(v, las.All)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := dec.DecodeRecords(dst, chunk, n); err != nil {
					t.Fatal(err)
				}
				used := heap() - before
				if most := v.ModelBytes(); used > most || used < most*4/5 {
					t.Errorf("format %d, version %d, %d extra bytes: models take %d bytes, and ModelBytes is %d", format, version, extra, used, most)
				}
				runtime.KeepAlive(dec)
				runtime.KeepAlive(dst)
				runtime.KeepAlive(chunk)
			}
		}
	}
}

// corpusChunks returns the first chunks of the corpus's files, for the fuzzers.
func corpusChunks(tb testing.TB, match func(format uint8) bool) []chunkSeed {
	dir := filepath.Join("..", "consistency", "testdata", "corpus")
	entries, err := os.ReadDir(dir)
	if err != nil {
		tb.Fatal(err)
	}
	store := zarr.NewLocalStoreReadOnly(dir)
	ctx := context.Background()
	var seeds []chunkSeed
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".laz") || strings.HasPrefix(name, "trap_") {
			continue
		}
		r, err := copc.OpenLAZ(ctx, store, name, nil)
		if err != nil || r.LASzip() == nil {
			continue
		}
		h := r.Header()
		if !match(h.Format) || h.ExtraBytes() > 255 {
			continue
		}
		chunks, err := r.ChunkTable(ctx)
		if err != nil || len(chunks) == 0 || chunks[0].Size > 1<<16 || chunks[0].Points > 2000 {
			continue
		}
		data, _, err := store.Get(ctx, name, zarr.ByteRange{Offset: chunks[0].Offset, Length: chunks[0].Size})
		if err != nil {
			tb.Fatal(err)
		}
		seeds = append(seeds, chunkSeed{h.Format, uint8(h.ExtraBytes()), uint8(r.LASzip().Items[0].Version), uint16(chunks[0].Points), data})
		if len(seeds) >= 60 {
			break
		}
	}
	return seeds
}

// decodeAny decodes whatever a fuzzer made up, for a format and an item version.
func decodeAny(t *testing.T, format, extra, version uint8, n uint16, fields las.Field, chunk []byte) {
	v, err := laz.NewVLR(format, int(extra), 0)
	if err != nil {
		return
	}
	for i := range v.Items {
		if v.Items[i].Type != laz.ItemWavePacket13 {
			v.Items[i].Version = uint16(version) // this reaches every coder
		}
	}
	dec, err := laz.NewDecoder(v, fields)
	if err != nil {
		return
	}
	count := int(n%4096) + 1
	dst := make([]byte, count*dec.RecordLength())
	dec.DecodeRecords(dst, chunk, count)
	points := las.NewPoints(format, int(extra), fields, count)
	if _, err := dec.Decode(points, 0, chunk, count); err == nil {
		if _, err := points.Pack(nil, 0, count); err != nil {
			t.Fatalf("a record decoded to values that can't be packed: %v", err)
		}
	}
	stream := dec.NewStream(chunk, count)
	for {
		got, err := stream.Next(points, 0, min(count, 100))
		if err != nil || got == 0 {
			break
		}
	}
}

// FuzzDecodePointwise feeds the coders of formats 0 to 5, items of versions 1 and 2.
func FuzzDecodePointwise(f *testing.F) {
	for _, s := range corpusChunks(f, func(format uint8) bool { return format <= 5 }) {
		f.Add(s.format, s.extra, s.version, s.n, s.chunk)
		f.Add(s.format, s.extra, uint8(1), s.n, s.chunk)
	}
	f.Fuzz(func(t *testing.T, format, extra, version uint8, n uint16, chunk []byte) {
		decodeAny(t, format%6, extra, version%2+1, n, las.All, chunk)
	})
}

// FuzzDecodeLayered feeds the coders of formats 6 to 10, items of versions 3 and 4,
// with any selection of layers.
func FuzzDecodeLayered(f *testing.F) {
	for _, s := range corpusChunks(f, func(format uint8) bool { return format >= 6 }) {
		f.Add(s.format, s.extra, s.version, s.n, uint32(las.All), s.chunk)
		f.Add(s.format, s.extra, uint8(4), s.n, uint32(las.XYZ|las.RGB), s.chunk)
	}
	f.Fuzz(func(t *testing.T, format, extra, version uint8, n uint16, fields uint32, chunk []byte) {
		decodeAny(t, 6+format%5, extra, 3+version%2, n, las.Field(fields)&las.All, chunk)
	})
}

// FuzzEncodeDecode encodes whatever records a fuzzer makes up and reads them back.
func FuzzEncodeDecode(f *testing.F) {
	for format := uint8(0); format <= 10; format++ {
		f.Add(format, uint8(2), records(format, 2, 8, 7))
	}
	f.Fuzz(func(t *testing.T, format, extra uint8, in []byte) {
		format %= 11
		v, err := laz.NewVLR(format, int(extra), 0)
		if err != nil {
			return
		}
		size := v.RecordLength()
		n := min(len(in)/size, 2000)
		if n == 0 {
			return
		}
		in = in[:n*size]
		enc, err := laz.NewEncoder(v)
		if err != nil {
			t.Fatal(err)
		}
		chunk, err := enc.EncodeRecords(nil, in, n)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := laz.NewDecoder(v, las.All)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]byte, len(in))
		used, err := dec.DecodeRecords(out, chunk, n)
		if err != nil {
			t.Fatal(err)
		}
		if used != len(chunk) || !bytes.Equal(out, in) {
			t.Error("records changed through the codec")
		}
	})
}

// FuzzParseVLR feeds the LASzip record's parser.
func FuzzParseVLR(f *testing.F) {
	for format := uint8(0); format <= 10; format++ {
		v, _ := laz.NewVLR(format, 3, 0)
		data, _ := v.Marshal()
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := laz.ParseVLR(data)
		if err != nil {
			return
		}
		again, err := v.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(again, data) {
			t.Error("a parsed record does not marshal to its bytes")
		}
		if dec, err := laz.NewDecoder(v, las.All); err == nil {
			dst := make([]byte, 3*dec.RecordLength())
			dec.DecodeRecords(dst, data, 3)
		}
	})
}

// FuzzParseChunkTable feeds the chunk table's parser.
func FuzzParseChunkTable(f *testing.F) {
	chunks := []laz.Chunk{{Offset: 100, Size: 50, Points: 10}, {Offset: 150, Size: 60, FirstPoint: 10, Points: 10}}
	fixed, _ := laz.AppendChunkTable(nil, chunks, false)
	variable, _ := laz.AppendChunkTable(nil, chunks, true)
	f.Add(fixed, uint32(10), int64(100), int64(210), uint64(20))
	f.Add(variable, uint32(laz.VariableChunkSize), int64(100), int64(210), uint64(20))
	f.Fuzz(func(t *testing.T, table []byte, chunkSize uint32, first, start int64, points uint64) {
		// Bound the entries as the bytes of a file do.
		if first < 0 || start < first || start-first > 1<<16 {
			return
		}
		v, _ := laz.NewVLR(6, 0, 0)
		v.ChunkSize = chunkSize
		got, err := laz.ParseChunkTable(table, v, first, start, points, 0)
		if err != nil {
			return
		}
		var total uint64
		for _, c := range got {
			if c.Offset+c.Size > start || c.Size <= 0 {
				t.Errorf("chunk %+v passes the table at %d", c, start)
			}
			total += c.Points
		}
		if total != points {
			t.Errorf("chunks hold %d points of %d", total, points)
		}
	})
}
