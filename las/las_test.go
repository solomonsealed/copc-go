package las

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func testHeader(minor, format uint8, extra int) *Header {
	h := &Header{
		FileSourceID: 7, GlobalEncoding: 17, VersionMajor: 1, VersionMinor: minor,
		SystemID: "sys", Software: "soft", CreationDay: 303, CreationYear: 2026,
		Format: format, Compressed: true, RecordLength: uint16(MinRecordLength(format) + extra),
		Scale: [3]float64{0.01, 0.02, 0.03}, Offset: [3]float64{1, 2, 3},
		Min: [3]float64{4, 5, 6}, Max: [3]float64{7, 8, 9},
	}
	h.GUID[3] = 9
	h.HeaderSize = uint16(VersionHeaderSize(minor))
	h.OffsetToPoints = uint32(h.HeaderSize)
	h.SetCounts(1000, [15]uint64{600, 300, 100})
	if minor >= 3 {
		h.WaveformStart = 11
	}
	if minor >= 4 {
		h.EVLRStart, h.EVLRCount = 12, 2
	}
	return h
}

func TestHeaderRoundTrip(t *testing.T) {
	for minor := uint8(0); minor <= 4; minor++ {
		for format := uint8(0); format <= 10; format++ {
			h := testHeader(minor, format, 5)
			data := h.Marshal()
			if len(data) != VersionHeaderSize(minor) {
				t.Fatalf("1.%d: marshalled to %d bytes", minor, len(data))
			}
			got, need, err := ParseHeader(data)
			if err != nil || need != 0 {
				t.Fatalf("1.%d format %d: need %d, error %v", minor, format, need, err)
			}
			if !bytes.Equal(got.Marshal(), data) {
				t.Errorf("1.%d format %d: the bytes changed through a round trip", minor, format)
			}
			if got.ExtraBytes() != 5 || got.Format != format || !got.Compressed {
				t.Errorf("1.%d format %d: read %+v", minor, format, got)
			}
			if data[104]&0x80 == 0 || got.Format != data[104]&0x3F {
				t.Errorf("format byte %d", data[104])
			}
		}
	}
}

func TestHeaderKeepsUserData(t *testing.T) {
	h := testHeader(2, 1, 0)
	h.UserHeaderData = []byte("some bytes")
	data := h.Marshal()
	got, _, err := ParseHeader(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.HeaderSize != HeaderSize12+10 || string(got.UserHeaderData) != "some bytes" {
		t.Errorf("read %d bytes of header with %q", got.HeaderSize, got.UserHeaderData)
	}
}

func TestLAS14CountPrecedence(t *testing.T) {
	for _, tc := range []struct {
		format uint8
		legacy uint32
		want   uint64
	}{
		{1, 10, 10},
		{5, 10, 10},
		{3, 0, 20},
		{6, 10, 20},
	} {
		h := testHeader(4, tc.format, 0)
		h.PointCount, h.PointsByReturn[0] = 20, 20
		h.LegacyPointCount, h.LegacyPointsByReturn[0] = tc.legacy, tc.legacy
		got, _, err := ParseHeader(h.Marshal())
		if err != nil {
			t.Fatal(err)
		}
		if got.PointCount != tc.want || got.PointsByReturn[0] != tc.want || got.LegacyPointCount != tc.legacy {
			t.Errorf("format %d legacy %d: counts %d, %d, legacy %d; want %d, %d, %d", tc.format, tc.legacy, got.PointCount, got.PointsByReturn[0], got.LegacyPointCount, tc.want, tc.want, tc.legacy)
		}
	}
}

func TestParseHeaderRefuses(t *testing.T) {
	good := testHeader(4, 6, 0).Marshal()
	for name, edit := range map[string]func([]byte){
		"signature":        func(d []byte) { d[0] = 'X' },
		"major version":    func(d []byte) { d[24] = 2 },
		"minor version":    func(d []byte) { d[25] = 5 },
		"header too small": func(d []byte) { d[94], d[95] = 227, 0 },
		"point format":     func(d []byte) { d[104] = 0x80 | 11 },
		"record too short": func(d []byte) { d[105], d[106] = 29, 0 },
	} {
		data := bytes.Clone(good)
		edit(data)
		if h, _, err := ParseHeader(data); err == nil {
			t.Errorf("%s: accepted %+v", name, h)
		}
	}
	for _, n := range []int{0, 3, 4, 100, 226} {
		h, need, err := ParseHeader(good[:n])
		if h != nil || err != nil || need != HeaderSize12 {
			t.Errorf("%d bytes: %v, need %d, error %v", n, h, need, err)
		}
	}
	if h, need, err := ParseHeader(good[:300]); h != nil || err != nil || need != HeaderSize14 {
		t.Errorf("300 bytes of a 1.4 header: %v, need %d, error %v", h, need, err)
	}
}

func TestSetCounts(t *testing.T) {
	h := &Header{Format: 1}
	h.SetCounts(10, [15]uint64{6, 4})
	if h.LegacyPointCount != 10 || h.LegacyPointsByReturn != [5]uint32{6, 4} {
		t.Errorf("format 1: %d %v", h.LegacyPointCount, h.LegacyPointsByReturn)
	}
	h = &Header{Format: 6}
	h.SetCounts(10, [15]uint64{10})
	if h.LegacyPointCount != 0 || h.PointCount != 10 || h.PointsByReturn[0] != 10 {
		t.Errorf("format 6: %+v", h)
	}
	h = &Header{Format: 1}
	h.SetCounts(math.MaxUint32+1, [15]uint64{1})
	if h.LegacyPointCount != 0 || h.LegacyPointsByReturn != [5]uint32{} {
		t.Errorf("too many points for the legacy count: %+v", h)
	}
}

func TestVLRRoundTrip(t *testing.T) {
	vlrs := []VLR{
		{UserID: "a", RecordID: 1, Description: "first", Data: []byte("one")},
		{Reserved: 0xAABB, UserID: "sixteen chars ab", RecordID: 65535, Description: "thirty-two characters of text ok"},
		{UserID: "c", RecordID: 3, Data: bytes.Repeat([]byte{7}, 65535)},
	}
	var data, edata []byte
	for _, v := range vlrs {
		var err error
		if data, err = AppendVLR(data, v); err != nil {
			t.Fatal(err)
		}
		edata = AppendEVLR(edata, v)
	}
	check := func(what string, got []VLR, n, size int) {
		if n != size || len(got) != len(vlrs) {
			t.Fatalf("%s: %d records in %d bytes", what, len(got), n)
		}
		for i, v := range vlrs {
			g := got[i]
			if g.Reserved != v.Reserved || g.UserID != v.UserID || g.RecordID != v.RecordID || g.Description != v.Description || !bytes.Equal(g.Data, v.Data) {
				t.Errorf("%s %d: %+v", what, i, g)
			}
		}
	}
	got, n := ParseVLRs(data, len(vlrs))
	check("VLR", got, n, len(data))
	got, n = ParseEVLRs(edata, len(vlrs))
	check("EVLR", got, n, len(edata))
	if _, err := AppendVLR(nil, VLR{Data: make([]byte, 65536)}); err == nil {
		t.Error("a VLR of 65536 bytes was accepted")
	}
	big := AppendEVLR(nil, VLR{Data: make([]byte, 70000)})
	if got, _ := ParseEVLRs(big, 1); len(got) != 1 || len(got[0].Data) != 70000 {
		t.Errorf("EVLR of 70000 bytes: %d records", len(got))
	}
}

// LASzip and laspy stop at the end of the VLRs whatever the count says, and cut a
// record short rather than refuse the file.
func TestParseVLRsLenient(t *testing.T) {
	data, _ := AppendVLR(nil, VLR{UserID: "a", RecordID: 1, Data: []byte("0123456789")})
	got, n := ParseVLRs(data, 1000)
	if len(got) != 1 || n != len(data) {
		t.Errorf("too large a count: %d records, %d bytes", len(got), n)
	}
	got, _ = ParseVLRs(data[:VLRHeaderSize+4], 1)
	if len(got) != 1 || string(got[0].Data) != "0123" {
		t.Errorf("cut record: %+v", got)
	}
	if got, n := ParseVLRs(data[:VLRHeaderSize-1], 1); len(got) != 0 || n != 0 {
		t.Errorf("cut header: %d records, %d bytes", len(got), n)
	}
	if got, _ := ParseVLRs(data, -1); len(got) != 0 {
		t.Errorf("negative count: %d records", len(got))
	}
}

func TestExtraBytes(t *testing.T) {
	dims := []ExtraDim{
		{Type: ExtraUint8, Name: "a", Description: "first"},
		{Type: ExtraFloat64, Name: "b", Options: ExtraOptionScale | ExtraOptionOffset, Scale: 0.5, Offset: 10},
		{Type: 13, Name: "pair of u16"},
		{Type: 30, Name: "triple of f64"},
		{Type: ExtraUndocumented, Options: 4, Name: "raw"},
	}
	data := MarshalExtraBytes(dims)
	got, err := ParseExtraBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	wantSizes := []int{1, 8, 4, 24, 4}
	start := 0
	for i, d := range got {
		if d.Name != dims[i].Name || d.Size != wantSizes[i] || d.Start != start || d.Scale != dims[i].Scale || d.Offset != dims[i].Offset {
			t.Errorf("dimension %d: %+v", i, d)
		}
		start += d.Size
	}
	if _, err := ParseExtraBytes(data[:191]); err == nil {
		t.Error("a descriptor cut short was accepted")
	}
	if _, err := ParseExtraBytes(MarshalExtraBytes([]ExtraDim{{Type: 31}})); err == nil {
		t.Error("data type 31 was accepted")
	}
	vlrs := []VLR{{UserID: SpecUserID, RecordID: ExtraBytesRecordID, Data: data}}
	if d, err := ExtraDimsOf(vlrs, start); err != nil || len(d) != len(dims) {
		t.Errorf("records with %d extra bytes: %v, %v", start, d, err)
	}
	if d, err := ExtraDimsOf(vlrs, 0); err != nil || d != nil {
		t.Errorf("records without extra bytes: the description must be ignored: %v, %v", d, err)
	}
	if _, err := ExtraDimsOf(vlrs, start-1); err == nil {
		t.Error("a description of more bytes than the records have was accepted")
	}
}

// Each value of a pair or a triple has a no-data value, limits, a scale and an offset of
// its own. A record has places for three values, and those that its type doesn't use
// must be zero, so what another writer left there is not kept.
func TestExtraBytesTuples(t *testing.T) {
	for _, c := range []struct {
		typ    ExtraType
		values int
	}{{ExtraUndocumented, 1}, {ExtraInt16, 1}, {ExtraFloat64, 1}, {11, 2}, {14, 2}, {20, 2}, {21, 3}, {24, 3}, {30, 3}} {
		record := make([]byte, 192)
		record[2], record[3] = byte(c.typ), 31 // every option, or a size of 31 bytes
		copy(record[4:], "name")
		copy(record[160:], "description")
		want := bytes.Clone(record)
		for i := range 15 { // three each of no-data, minimum, maximum, scale and offset
			bits := math.Float64bits(float64(i + 1))
			binary.LittleEndian.PutUint64(record[40+8*i:], bits)
			if i%3 < c.values {
				binary.LittleEndian.PutUint64(want[40+8*i:], bits)
			}
		}
		dims, err := ParseExtraBytes(record)
		if err != nil {
			t.Fatal(err)
		}
		if got := MarshalExtraBytes(dims); !bytes.Equal(got, want) {
			t.Errorf("type %d: the record\n%v came back as\n%v", c.typ, want, got)
		}
		if d := dims[0]; c.values == 3 && (d.Scale != 10 || d.Rest[0].Scale != 11 || d.Rest[1].Scale != 12 || d.Offset != 13 || d.Rest[0].Offset != 14 || d.Rest[1].Offset != 15) {
			t.Errorf("type %d: %+v", c.typ, d)
		}
	}
}

func TestCRS(t *testing.T) {
	wkt := VLR{UserID: ProjectionUserID, RecordID: WKTRecordID, Data: []byte("PROJCS[\"x\"]\x00")}
	if got := WKT([]VLR{{UserID: "other"}, wkt}); got != `PROJCS["x"]` {
		t.Errorf("WKT %q", got)
	}
	if got := WKT(nil); got != "" {
		t.Errorf("no WKT: %q", got)
	}
	keys := VLR{UserID: ProjectionUserID, RecordID: GeoKeyDirectoryID, Data: []byte{
		1, 0, 1, 0, 0, 0, 3, 0,
		0, 4, 0, 0, 1, 0, 1, 0,
		0, 12, 0, 0, 1, 0, 0x1E, 0x69,
		0, 8, 0, 0, 1, 0, 0xE6, 0x10,
	}}
	doubles := VLR{UserID: ProjectionUserID, RecordID: GeoDoubleParamsID, Data: []byte{0, 0, 0, 0, 0, 0, 0xF0, 0x3F}}
	ascii := VLR{UserID: ProjectionUserID, RecordID: GeoAsciiParamsID, Data: []byte("name|")}
	g, err := ParseGeoKeys([]VLR{keys, doubles, ascii})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Keys) != 3 || g.EPSG() != 26910 || len(g.Doubles) != 1 || g.Doubles[0] != 1 || g.ASCII != "name|" {
		t.Errorf("read %+v, EPSG %d", g, g.EPSG())
	}
	if g, err := ParseGeoKeys([]VLR{doubles}); g != nil || err != nil {
		t.Errorf("no directory: %v, %v", g, err)
	}
	short := VLR{UserID: ProjectionUserID, RecordID: GeoKeyDirectoryID, Data: keys.Data[:16]}
	if _, err := ParseGeoKeys([]VLR{short}); err == nil {
		t.Error("a directory of 3 keys in 16 bytes was accepted")
	}
}

// randomRecords fills records with a pattern every value of which fits its field.
func randomRecords(n, size int) []byte {
	data := make([]byte, n*size)
	x := uint32(2463534242)
	for i := range data {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		data[i] = byte(x)
	}
	return data
}

func TestPointsRoundTrip(t *testing.T) {
	for format := uint8(0); format <= 10; format++ {
		for _, extra := range []int{0, 7} {
			size := MinRecordLength(format) + extra
			records := randomRecords(100, size)
			p := NewPoints(format, extra, All, 100)
			if err := p.Unpack(0, records, 100, size); err != nil {
				t.Fatal(err)
			}
			got, err := p.Pack(nil, 0, 100)
			if err != nil {
				t.Fatalf("format %d: %v", format, err)
			}
			// Formats 6 to 10 have every bit somewhere; so do the others.
			if !bytes.Equal(got, records) {
				t.Errorf("format %d with %d extra bytes: the records changed", format, extra)
			}
		}
	}
}

func TestWriterChecks(t *testing.T) {
	h := testHeader(2, 1, 0)
	if err := h.CheckCount(1 << 32); err == nil {
		t.Error("2^32 points in LAS 1.2 were accepted")
	}
	if err := h.CheckCount(1<<32 - 1); err != nil {
		t.Error(err)
	}
	if err := testHeader(4, 1, 0).CheckCount(1 << 40); err != nil {
		t.Error(err)
	}
	p := NewPoints(1, 0, All, 1)
	if err := h.CheckPoints(p); err != nil {
		t.Errorf("points that do not say their scale: %v", err)
	}
	p.Scale, p.Offset = h.Scale, h.Offset
	if err := h.CheckPoints(p); err != nil {
		t.Errorf("points with the header's scale: %v", err)
	}
	p.Offset[0]++
	if err := h.CheckPoints(p); err == nil {
		t.Error("points with another offset were accepted")
	}
	if err := h.CheckPoints(NewPoints(3, 0, All, 1)); err == nil {
		t.Error("points of another format were accepted")
	}
	// Writing, a copied header forgets the other file's EVLRs and waveform data.
	copied := *testHeader(4, 6, 0)
	out := &MemoryOutput{}
	w, err := NewWriter(out, &copied, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, _, err := ParseHeader(out.Data)
	if err != nil {
		t.Fatal(err)
	}
	if got.EVLRCount != 0 || got.EVLRStart != 0 || got.WaveformStart != 0 {
		t.Errorf("EVLRs %d at %d, waveform at %d", got.EVLRCount, got.EVLRStart, got.WaveformStart)
	}
}

func TestWriterBoundsWithNegativeScale(t *testing.T) {
	h := &Header{VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: 30,
		Scale: [3]float64{-0.5, 2, -3}, Offset: [3]float64{10, 20, 30}}
	p := NewPoints(6, 0, All, 2)
	p.Scale, p.Offset = h.Scale, h.Offset
	p.X[0], p.Y[0], p.Z[0] = -2, -1, -2
	p.X[1], p.Y[1], p.Z[1] = 6, 4, 5
	for i := range 2 {
		p.ReturnNumber[i], p.NumberOfReturns[i] = 1, 1
	}
	out := &MemoryOutput{}
	w, err := NewWriter(out, h, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WritePoints(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, _, err := ParseHeader(out.Data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Min != [3]float64{7, 18, 15} || got.Max != [3]float64{11, 28, 36} {
		t.Errorf("bounds %v to %v", got.Min, got.Max)
	}
}

func TestColumnBytes(t *testing.T) {
	if n := ColumnBytes(7, 0, XYZ|Classification); n != 13 {
		t.Errorf("XYZ and classification: %d bytes", n)
	}
	if n := ColumnBytes(0, 4, GPSTime|RGB|ExtraBytes); n != 4 {
		t.Errorf("format 0 has no GPS time or colour: %d bytes", n)
	}
	if ColumnBytes(10, 3, All) != 12+2+2+1+1+2+1+2+8+6+2+29+1+3 {
		t.Errorf("all of format 10: %d bytes", ColumnBytes(10, 3, All))
	}
	// It adds up what Resize allocates.
	p := NewPoints(10, 3, All, 1)
	got := 12 + len(p.Intensity)*2 + len(p.ReturnNumber)*2 + len(p.Flags) + len(p.Classification) + len(p.ScanAngle)*2 +
		len(p.UserData) + len(p.PointSourceID)*2 + len(p.GPSTime)*8 + len(p.Red)*6 + len(p.NIR)*2 + len(p.ScannerChannel) +
		len(p.WavePacketIndex) + len(p.WaveOffset)*8 + len(p.WaveSize)*4 + len(p.WaveLocation)*16 + len(p.Extra)
	if got != ColumnBytes(10, 3, All) {
		t.Errorf("columns take %d bytes, ColumnBytes says %d", got, ColumnBytes(10, 3, All))
	}
}

func TestPointsOnlyRequestedColumns(t *testing.T) {
	p := NewPoints(7, 0, XYZ|Classification, 1_000_000)
	if p.Intensity != nil || p.GPSTime != nil || p.Red != nil || p.Flags != nil {
		t.Error("columns nobody asked for were allocated")
	}
	bytes := len(p.X)*12 + len(p.Classification)
	if bytes != 13_000_000 {
		t.Errorf("a million points with XYZ and classification take %d bytes", bytes)
	}
	// A format's missing fields stay away even if asked for.
	q := NewPoints(0, 0, All, 10)
	if q.GPSTime != nil || q.Red != nil || q.NIR != nil || q.WaveOffset != nil || q.ScannerChannel != nil || q.Extra != nil {
		t.Error("format 0 allocated fields it does not have")
	}
}

func TestPointsPackRefuses(t *testing.T) {
	for name, set := range map[string]func(p *Points){
		"return":         func(p *Points) { p.ReturnNumber[0] = 8 },
		"returns":        func(p *Points) { p.NumberOfReturns[0] = 8 },
		"classification": func(p *Points) { p.Classification[0] = 32 },
		"scan angle":     func(p *Points) { p.ScanAngle[0] = 128 },
	} {
		p := NewPoints(1, 0, All, 1)
		set(p)
		if _, err := p.Pack(nil, 0, 1); err == nil {
			t.Errorf("format 1 accepted a %s out of range", name)
		}
	}
	p := NewPoints(6, 0, All, 1)
	p.ReturnNumber[0] = 16
	if _, err := p.Pack(nil, 0, 1); err == nil {
		t.Error("format 6 accepted return 16")
	}
	p = NewPoints(6, 0, All, 1)
	p.ScannerChannel[0] = 4
	if _, err := p.Pack(nil, 0, 1); err == nil {
		t.Error("format 6 accepted scanner channel 4")
	}
}

func TestPointsKeepAndAppend(t *testing.T) {
	p := NewPoints(3, 2, All, 4)
	for i := range 4 {
		p.X[i] = int32(i)
		p.GPSTime[i] = float64(i)
		p.Extra[2*i] = byte(i)
	}
	p.Keep([]bool{false, true, false, true})
	if p.Len() != 2 || p.X[0] != 1 || p.X[1] != 3 || p.GPSTime[1] != 3 || p.Extra[2] != 3 || len(p.Extra) != 4 {
		t.Errorf("after Keep: %+v", p)
	}
	q := NewPoints(3, 2, XYZ, 1)
	q.X[0] = 9
	if err := p.AppendPoints(q); err != nil {
		t.Fatal(err)
	}
	if p.Len() != 3 || p.X[2] != 9 || p.GPSTime[2] != 0 {
		t.Errorf("after AppendPoints: %+v", p)
	}
	if err := p.AppendPoints(NewPoints(1, 2, All, 1)); err == nil {
		t.Error("appending another format was accepted")
	}
	a, b := NewPoints(3, 2, All, 1), NewPoints(3, 2, All, 1)
	a.Scale, b.Scale = [3]float64{1, 1, 1}, [3]float64{2, 2, 2}
	if err := a.AppendPoints(b); err == nil {
		t.Error("appending points with another scale was accepted")
	}
	c := NewPoints(3, 2, All, 0)
	if err := c.AppendPoints(a); err != nil || c.Scale != a.Scale {
		t.Errorf("appending to points without a scale: scale %v, %v", c.Scale, err)
	}
}

func TestReal(t *testing.T) {
	p := &Points{Scale: [3]float64{0.01, 0.1, 1}, Offset: [3]float64{1000, 0, -5}, X: []int32{150}, Y: []int32{-3}, Z: []int32{7}}
	if x, y, z := p.RealX(0), p.RealY(0), p.RealZ(0); x != 1001.5 || math.Abs(y+0.3) > 1e-15 || z != 2 {
		t.Errorf("%v %v %v", x, y, z)
	}
	b := Bounds{MinX: 0, MaxX: 1, MinY: 0, MaxY: 1, MinZ: 0, MaxZ: 1}
	if !b.Contains(0, 1, 0.5) || b.Contains(-0.1, 0, 0) {
		t.Error("Contains: the ends belong to the box")
	}
	if !b.Overlaps(Bounds{MinX: 1, MaxX: 2, MinY: 1, MaxY: 2, MinZ: 1, MaxZ: 2}) || b.Overlaps(Bounds{MinX: 1.5, MaxX: 2, MaxY: 1, MaxZ: 1}) {
		t.Error("Overlaps: boxes that touch overlap")
	}
}

func FuzzParseHeader(f *testing.F) {
	for minor := uint8(0); minor <= 4; minor++ {
		for _, format := range []uint8{0, 3, 5, 6, 10} {
			f.Add(testHeader(minor, format, 3).Marshal())
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		h, _, err := ParseHeader(data)
		if err != nil || h == nil {
			return
		}
		again := h.Marshal()
		h2, _, err := ParseHeader(again)
		if err != nil {
			t.Fatalf("a header's own bytes were refused: %v", err)
		}
		if !bytes.Equal(h2.Marshal(), again) {
			t.Error("marshalling a header is not stable")
		}
		if int(h.RecordLength) < MinRecordLength(h.Format) || h.ExtraBytes() < 0 {
			t.Errorf("records of %d bytes in format %d", h.RecordLength, h.Format)
		}
	})
}

func FuzzParseRecords(f *testing.F) {
	v1, _ := AppendVLR(nil, VLR{UserID: "a", RecordID: 1, Description: "d", Data: []byte("data")})
	v2, _ := AppendVLR(v1, VLR{UserID: SpecUserID, RecordID: ExtraBytesRecordID, Data: MarshalExtraBytes([]ExtraDim{{Type: ExtraUint8, Name: "x"}})})
	f.Add(v2, 2, true)
	f.Add(AppendEVLR(nil, VLR{UserID: "e", RecordID: 2, Data: []byte("evlr")}), 1, false)
	v3, _ := AppendVLR(nil, VLR{UserID: ProjectionUserID, RecordID: GeoKeyDirectoryID, Data: []byte{1, 0, 1, 0, 0, 0, 1, 0, 0, 12, 0, 0, 1, 0, 1, 1}})
	f.Add(v3, 1, true)
	f.Fuzz(func(t *testing.T, data []byte, count int, standard bool) {
		parse := ParseEVLRs
		if standard {
			parse = ParseVLRs
		}
		vlrs, n := parse(data, count)
		if n > len(data) || n < 0 {
			t.Fatalf("records take %d of %d bytes", n, len(data))
		}
		WKT(vlrs)
		if g, err := ParseGeoKeys(vlrs); err == nil && g != nil {
			g.EPSG()
		}
		if dims, err := ExtraDimsOf(vlrs, 32); err == nil {
			p := NewPoints(0, 32, ExtraBytes, 2)
			for _, d := range dims {
				if d.Start+d.Size <= 32 {
					p.ExtraValues(d)
				}
			}
		}
	})
}

func FuzzPoints(f *testing.F) {
	for format := uint8(0); format <= 10; format++ {
		f.Add(format, uint8(3), randomRecords(4, MinRecordLength(format)+3))
	}
	f.Fuzz(func(t *testing.T, format, extra uint8, records []byte) {
		size := MinRecordLength(format) + int(extra)
		if MinRecordLength(format) == 0 || size == 0 {
			return
		}
		n := min(len(records)/size, 1000)
		p := NewPoints(format, int(extra), All, n)
		if err := p.Unpack(0, records, n, size); err != nil {
			t.Fatal(err)
		}
		packed, err := p.Pack(nil, 0, n)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(packed, records[:n*size]) {
			t.Error("records changed through columns")
		}
	})
}
