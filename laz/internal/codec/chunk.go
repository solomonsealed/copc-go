package codec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// point14MemSize is the in-memory size of a POINT14 item: LASzip's coders work
// on a struct that holds legacy fields next to the 30 bytes on disk.
const point14MemSize = 40

// ChunkReader decodes points from the bytes of a chunk, or of a whole unchunked
// compressed stream. It reuses its models and buffers between chunks and is not
// safe for concurrent use.
type ChunkReader struct {
	recordSize int

	layers *layeredReader // of the layered compressor, or nil
	taken  int            // the bytes its chunk takes

	// The other compressors have one stream for all items. points reads the items of
	// the point formats. If it is nil, the readers of single items below read them.
	points     *pointwiseReader
	dec        *ArithmeticDecoder
	stream     *ByteStreamInArray
	raw        []LASreadItem
	compressed []LASreadItemCompressed
	point      [][]byte // the items of the current point
}

// NewChunkReader returns a reader for the items of lz, decoding the layers in
// the selective mask (the LASZIP_DECOMPRESS_SELECTIVE constants).
func NewChunkReader(lz *LASzip, selective uint32) (*ChunkReader, error) {
	if lz.Compressor == LASZIP_COMPRESSOR_NONE {
		return nil, errors.New("codec: points are not compressed")
	}
	if lz.Coder != LASZIP_CODER_ARITHMETIC {
		return nil, fmt.Errorf("codec: coder %d not supported", lz.Coder)
	}
	if len(lz.Items) == 0 {
		return nil, errors.New("codec: no items")
	}
	if err := checkItems(lz); err != nil {
		return nil, err
	}
	if lz.Compressor == LASZIP_COMPRESSOR_LAYERED_CHUNKED {
		layers, err := newLayeredReader(lz, selective)
		if err != nil {
			return nil, err
		}
		return &ChunkReader{recordSize: layers.size, layers: layers}, nil
	}
	if Pointwise(lz) {
		points := newPointwiseReader(lz)
		return &ChunkReader{recordSize: points.size, points: points}, nil
	}
	r := &ChunkReader{dec: NewArithmeticDecoder(), stream: NewByteStreamInArray(nil)}
	for i := range lz.Items {
		it := &lz.Items[i]
		raw, compressed, err := newItemReader(it, r.dec)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		if rr, ok := raw.(rawReader); ok {
			if err := rr.Init(r.stream); err != nil {
				return nil, err
			}
		}
		r.raw = append(r.raw, raw)
		r.compressed = append(r.compressed, compressed)
		r.point = append(r.point, make([]byte, it.Size))
		r.recordSize += int(it.Size)
	}
	return r, nil
}

// checkItems refuses items that don't belong with their compressor. The coders of
// LAS 1.4 items take their streams from the layered compressor, and the others share
// one stream: LASzip crashes on a mix.
func checkItems(lz *LASzip) error {
	layered := lz.Compressor == LASZIP_COMPRESSOR_LAYERED_CHUNKED
	for i := range lz.Items {
		var extended bool
		switch lz.Items[i].Type {
		case LASITEM_POINT14, LASITEM_RGB14, LASITEM_RGBNIR14, LASITEM_WAVEPACKET14, LASITEM_BYTE14:
			extended = true
		}
		if extended != layered {
			return fmt.Errorf("codec: item type %d with compressor %d", lz.Items[i].Type, lz.Compressor)
		}
	}
	if layered && lz.Items[0].Type != LASITEM_POINT14 {
		return fmt.Errorf("codec: layered compressor with a first item of type %d", lz.Items[0].Type)
	}
	return nil
}

// newItemReader returns the raw and compressed readers of an item.
func newItemReader(it *LASitem, dec *ArithmeticDecoder) (LASreadItem, LASreadItemCompressed, error) {
	size := uint32(it.Size)
	ver := it.Version
	unknown := func() (LASreadItem, LASreadItemCompressed, error) {
		return nil, nil, fmt.Errorf("codec: item type %d, version %d is not supported", it.Type, ver)
	}
	switch it.Type {
	case LASITEM_POINT10:
		raw := &LASreadItemRawPoint10LE{}
		switch ver {
		case 1:
			return raw, NewLASreadItemCompressedPoint10v1(dec), nil
		case 2:
			return raw, NewLASreadItemCompressedPoint10v2(dec), nil
		}
	case LASITEM_GPSTIME11:
		raw := &LASreadItemRawGpsTime11LE{}
		switch ver {
		case 1:
			return raw, NewLASreadItemCompressedGpsTime11v1(dec), nil
		case 2:
			return raw, NewLASreadItemCompressedGpsTime11v2(dec), nil
		}
	case LASITEM_RGB12:
		raw := &LASreadItemRawRGB12LE{}
		switch ver {
		case 1:
			return raw, NewLASreadItemCompressedRGB12v1(dec), nil
		case 2:
			return raw, NewLASreadItemCompressedRGB12v2(dec), nil
		}
	case LASITEM_BYTE:
		raw := NewLASreadItemRawByte(size)
		switch ver {
		case 1:
			return raw, NewLASreadItemCompressedBytev1(dec, size), nil
		case 2:
			return raw, NewLASreadItemCompressedBytev2(dec, size), nil
		}
	case LASITEM_WAVEPACKET13:
		if ver == 1 {
			return &LASreadItemRawWavepacket13LE{}, NewLASreadItemCompressedWavepacket13v1(dec), nil
		}
	}
	return unknown()
}

// RecordSize returns the size of a record on disk.
func (r *ChunkReader) RecordSize() int { return r.recordSize }

// Begin starts decoding at the first point of a chunk or stream held in data,
// and decodes that point into dst.
func (r *ChunkReader) begin(dst, data []byte) error {
	if r.layers != nil {
		var err error
		r.taken, err = r.layers.begin(dst, data)
		return err
	}
	if r.points != nil {
		return r.points.begin(dst, data)
	}
	r.stream.Init(data)
	var ctx uint32
	for i := range r.raw {
		if err := r.raw[i].Read(r.point[i], &ctx); err != nil {
			return err
		}
	}
	for i, c := range r.compressed {
		if err := c.Init(r.point[i], &ctx); err != nil {
			return err
		}
	}
	if err := r.dec.Init(r.stream, true); err != nil {
		return err
	}
	r.record(dst)
	return nil
}

// record writes the current point to dst.
func (r *ChunkReader) record(dst []byte) {
	for _, item := range r.point {
		dst = dst[copy(dst, item):]
	}
}

// Decode decodes n points from the bytes of one chunk into dst, which must hold
// n records, and returns the bytes of data the chunk took. Fields left out of the
// reader's selective mask hold the value of the chunk's first point.
func (r *ChunkReader) Decode(dst, data []byte, n int) (consumed int, err error) {
	if n <= 0 {
		return 0, nil
	}
	if len(dst) < n*r.recordSize {
		return 0, fmt.Errorf("codec: %d records of %d bytes in a buffer of %d", n, r.recordSize, len(dst))
	}
	if err := r.begin(dst, data); err != nil {
		return 0, corrupt(err)
	}
	if err := r.Continue(dst[r.recordSize:], n-1); err != nil {
		return 0, err
	}
	return r.Consumed(), nil
}

// Continue decodes the next n points of the chunk or stream a decoder started,
// for reading an unchunked stream a piece at a time.
func (r *ChunkReader) Continue(dst []byte, n int) error {
	if r.layers != nil {
		if err := r.layers.next(dst, n); err != nil {
			return corrupt(err)
		}
		return nil
	}
	if r.points != nil {
		if err := r.points.next(dst, n); err != nil {
			return corrupt(err)
		}
		return nil
	}
	var ctx uint32
	size := r.recordSize
	for i := range n {
		ctx = 0
		for k, c := range r.compressed {
			if err := c.Read(r.point[k], &ctx); err != nil {
				return corrupt(err)
			}
		}
		r.record(dst[i*size:])
	}
	return nil
}

// Start decodes the first of n points of an unchunked stream into dst; Continue
// decodes the others.
func (r *ChunkReader) Start(dst, data []byte) error {
	if err := r.begin(dst, data); err != nil {
		return corrupt(err)
	}
	return nil
}

// Consumed returns the bytes of the chunk read so far.
func (r *ChunkReader) Consumed() int {
	if r.layers != nil {
		return r.taken
	}
	if r.points != nil {
		return r.points.d.pos
	}
	pos, _ := r.stream.Tell()
	return int(pos)
}

// corrupt marks running out of data as what it is here.
func corrupt(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("codec: chunk cut short: %w", io.ErrUnexpectedEOF)
	}
	return fmt.Errorf("codec: corrupt chunk: %w", err)
}

// ChunkWriter encodes the records of one chunk at a time. It reuses its models
// and buffers between chunks and is not safe for concurrent use.
type ChunkWriter struct {
	enc        *ArithmeticEncoder
	layered    bool
	point14    bool
	stream     *ByteStreamOutArray
	in         *ByteStreamInArray
	conv       *LASreadItemRawPoint14LE
	raw        []LASwriteItem
	compressed []LASwriteItemCompressed

	point      [][]byte
	mem        []byte
	diskSizes  []int
	recordSize int
}

// NewChunkWriter returns a writer for the items of lz.
func NewChunkWriter(lz *LASzip) (*ChunkWriter, error) {
	if lz.Compressor != LASZIP_COMPRESSOR_POINTWISE_CHUNKED && lz.Compressor != LASZIP_COMPRESSOR_LAYERED_CHUNKED {
		return nil, fmt.Errorf("codec: compressor %d can't be written in chunks", lz.Compressor)
	}
	if lz.Coder != LASZIP_CODER_ARITHMETIC {
		return nil, fmt.Errorf("codec: coder %d not supported", lz.Coder)
	}
	if len(lz.Items) == 0 {
		return nil, errors.New("codec: no items")
	}
	w := &ChunkWriter{
		enc:     NewArithmeticEncoder(),
		layered: lz.Compressor == LASZIP_COMPRESSOR_LAYERED_CHUNKED,
		point14: lz.Items[0].Type == LASITEM_POINT14,
		stream:  NewByteStreamOutArray(),
	}
	if err := checkItems(lz); err != nil {
		return nil, err
	}
	if w.point14 {
		w.in = NewByteStreamInArray(nil)
		w.conv = &LASreadItemRawPoint14LE{}
		if err := w.conv.Init(w.in); err != nil {
			return nil, err
		}
	}
	memSize := 0
	for i := range lz.Items {
		it := &lz.Items[i]
		raw, compressed, err := newItemWriter(it, w.enc)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		if rw, ok := raw.(rawWriter); ok {
			if err := rw.Init(w.stream); err != nil {
				return nil, err
			}
		}
		w.raw = append(w.raw, raw)
		w.compressed = append(w.compressed, compressed)
		size := int(it.Size)
		w.recordSize += size
		w.diskSizes = append(w.diskSizes, size)
		if it.Type == LASITEM_POINT14 {
			size = point14MemSize
		}
		memSize += size
	}
	w.mem = make([]byte, memSize)
	w.point = make([][]byte, len(lz.Items))
	off := 0
	for i := range lz.Items {
		size := int(lz.Items[i].Size)
		if lz.Items[i].Type == LASITEM_POINT14 {
			size = point14MemSize
		}
		w.point[i] = w.mem[off : off+size]
		off += size
	}
	return w, nil
}

func newItemWriter(it *LASitem, enc *ArithmeticEncoder) (LASwriteItem, LASwriteItemCompressed, error) {
	size := uint32(it.Size)
	ver := it.Version
	switch it.Type {
	case LASITEM_POINT10:
		if ver == 2 {
			return &LASwriteItemRawPoint10LE{}, NewLASwriteItemCompressedPoint10v2(enc), nil
		}
	case LASITEM_GPSTIME11:
		if ver == 2 {
			return &LASwriteItemRawGpsTime11LE{}, NewLASwriteItemCompressedGpsTime11v2(enc), nil
		}
	case LASITEM_RGB12:
		if ver == 2 {
			return &LASwriteItemRawRGB12LE{}, NewLASwriteItemCompressedRGB12v2(enc), nil
		}
	case LASITEM_BYTE:
		if ver == 2 {
			return NewLASwriteItemRawByte(size), NewLASwriteItemCompressedBytev2(enc, size), nil
		}
	case LASITEM_WAVEPACKET13:
		if ver == 1 {
			return &LASwriteItemRawWavepacket13LE{}, NewLASwriteItemCompressedWavepacket13v1(enc), nil
		}
	case LASITEM_POINT14:
		raw := &LASwriteItemRawPoint14LE{}
		switch ver {
		case 3:
			return raw, NewLASwriteItemCompressedPoint14v3(enc), nil
		case 4:
			return raw, NewLASwriteItemCompressedPoint14v4(enc), nil
		}
	case LASITEM_RGB14:
		raw := &LASwriteItemRawRGB12LE{}
		switch ver {
		case 3:
			return raw, NewLASwriteItemCompressedRGB14v3(enc), nil
		case 4:
			return raw, NewLASwriteItemCompressedRGB14v4(enc), nil
		}
	case LASITEM_RGBNIR14:
		raw := &LASwriteItemRawRGBNIR14LE{}
		switch ver {
		case 3:
			return raw, NewLASwriteItemCompressedRGBNIR14v3(enc), nil
		case 4:
			return raw, NewLASwriteItemCompressedRGBNIR14v4(enc), nil
		}
	case LASITEM_BYTE14:
		raw := NewLASwriteItemRawByte(size)
		switch ver {
		case 3:
			return raw, NewLASwriteItemCompressedByte14v3(enc, size), nil
		case 4:
			return raw, NewLASwriteItemCompressedByte14v4(enc, size), nil
		}
	case LASITEM_WAVEPACKET14:
		raw := &LASwriteItemRawWavepacket13LE{}
		switch ver {
		case 3:
			return raw, NewLASwriteItemCompressedWavepacket14v3(enc), nil
		case 4:
			return raw, NewLASwriteItemCompressedWavepacket14v4(enc), nil
		}
	}
	return nil, nil, fmt.Errorf("codec: writing item type %d, version %d is not supported", it.Type, ver)
}

// RecordSize returns the size of a record on disk.
func (w *ChunkWriter) RecordSize() int { return w.recordSize }

// items splits record into the in-memory item buffers.
func (w *ChunkWriter) items(record []byte) error {
	first, pos := 0, 0
	if w.point14 {
		w.in.Init(record[:30])
		var ctx uint32
		if err := w.conv.Read(w.point[0], &ctx); err != nil {
			return err
		}
		first, pos = 1, 30
	}
	for i := first; i < len(w.point); i++ {
		copy(w.point[i], record[pos:pos+w.diskSizes[i]])
		pos += w.diskSizes[i]
	}
	return nil
}

// Encode appends to dst the chunk that holds the n records in records.
func (w *ChunkWriter) Encode(dst, records []byte, n int) ([]byte, error) {
	if n <= 0 {
		return nil, fmt.Errorf("codec: a chunk of %d points", n)
	}
	if len(records) < n*w.recordSize {
		return nil, fmt.Errorf("codec: %d records of %d bytes in %d bytes", n, w.recordSize, len(records))
	}
	w.stream.Reset()
	var ctx uint32
	if err := w.items(records); err != nil {
		return nil, err
	}
	for i := range w.raw {
		if err := w.raw[i].Write(w.point[i], &ctx); err != nil {
			return nil, err
		}
		if err := w.compressed[i].Init(w.point[i], &ctx); err != nil {
			return nil, err
		}
	}
	if err := w.enc.Init(w.stream); err != nil {
		return nil, err
	}
	for p := 1; p < n; p++ {
		if err := w.items(records[p*w.recordSize:]); err != nil {
			return nil, err
		}
		ctx = 0
		for k, c := range w.compressed {
			if err := c.Write(w.point[k], &ctx); err != nil {
				return nil, err
			}
		}
	}
	if w.layered {
		var count [4]byte
		binary.LittleEndian.PutUint32(count[:], uint32(n))
		if err := w.stream.Put32bitsLE(count[:]); err != nil {
			return nil, err
		}
		for _, c := range w.compressed {
			if err := c.ChunkSizes(); err != nil {
				return nil, err
			}
		}
		for _, c := range w.compressed {
			if err := c.ChunkBytes(); err != nil {
				return nil, err
			}
		}
	} else if _, err := w.enc.Done(); err != nil {
		return nil, err
	}
	return append(dst, w.stream.GetData()[:w.stream.GetCurr()]...), nil
}

// ChunkTableReader reads a chunk table's entries one by one, so that what a table claims
// costs nothing until it is decoded.
type ChunkTableReader struct {
	ic                  *IntegerCompressor
	variable            bool
	prevCount, prevSize int32
}

// NewChunkTableReader starts reading the entries in data, which starts after the table's
// version and count. With variable set, each entry holds a point count before its byte
// count.
func NewChunkTableReader(data []byte, variable bool) (*ChunkTableReader, error) {
	dec := NewArithmeticDecoder()
	if err := dec.Init(NewByteStreamInArray(data), true); err != nil {
		return nil, corrupt(err)
	}
	ic := NewIntegerDecompressor(dec, 32, 2, 8, 0)
	ic.InitDecompressor()
	return &ChunkTableReader{ic: ic, variable: variable}, nil
}

// Next returns the next entry's point count, 0 unless variable, and byte count.
func (r *ChunkTableReader) Next() (count, size uint32, err error) {
	if r.variable {
		v, err := r.ic.Decompress(r.prevCount, 0)
		if err != nil {
			return 0, 0, corrupt(err)
		}
		r.prevCount = v
		count = uint32(v)
	}
	v, err := r.ic.Decompress(r.prevSize, 1)
	if err != nil {
		return 0, 0, corrupt(err)
	}
	r.prevSize = v
	return count, uint32(v), nil
}

// EncodeChunkTable appends a chunk table's entries to dst.
func EncodeChunkTable(dst []byte, counts, sizes []uint32) ([]byte, error) {
	stream := NewByteStreamOutArray()
	enc := NewArithmeticEncoder()
	if err := enc.Init(stream); err != nil {
		return nil, err
	}
	ic := NewIntegerCompressor(enc, 32, 2, 8, 0)
	ic.InitCompressor()
	var prevCount, prevSize int32
	for i := range sizes {
		if counts != nil {
			if err := ic.Compress(prevCount, int32(counts[i]), 0); err != nil {
				return nil, err
			}
			prevCount = int32(counts[i])
		}
		if err := ic.Compress(prevSize, int32(sizes[i]), 1); err != nil {
			return nil, err
		}
		prevSize = int32(sizes[i])
	}
	if _, err := enc.Done(); err != nil {
		return nil, err
	}
	return append(dst, stream.GetData()[:stream.GetCurr()]...), nil
}
