package copc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"slices"
	"sync"

	zarr "github.com/solomonsealed/zarr-go"

	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// batchPoints is how many points Chunks yields at a time from files that have no
// chunks of their own: uncompressed files and unchunked compressed ones.
const batchPoints = 50000

// prefixBytes is what opening a file reads first. The COPC specification promises enough to
// identify a file and set up a decompressor in 589 bytes, but a file is not open before all
// of its VLRs are read, and in most files 16 KiB hold them. From S3 they took as long as 589
// bytes on a new connection. 32 KiB took a round trip more.
const prefixBytes = 16 << 10

// tableBytes is what reading a chunk table asks for first. The table of a billion points in
// chunks of 50,000 takes about 48 KB.
const tableBytes = 64 << 10

// Reader reads a LAS or LAZ file from a store. It is safe for concurrent use: a call that
// needs what another is reading waits for it, but no longer than its own context.
type Reader struct {
	src    source
	opts   Options
	header *las.Header
	vlrs   []las.VLR
	extra  []las.ExtraDim
	lazVLR *laz.VLR

	// A failure is not kept: it may be the network's, and gone on the next try.
	tableMu    turn
	tableRead  bool
	table      []laz.Chunk
	sequential bool // no usable chunk table: chunks have to be read in turn

	evlrMu   turn
	evlrRead bool
	evlrs    []las.VLR
}

// OpenLAZ opens a LAS or LAZ file: it reads the header and the VLRs. opts may be
// nil.
func OpenLAZ(ctx context.Context, store zarr.Store, key string, opts *Options) (*Reader, error) {
	r := &Reader{src: source{store: store, key: key}, opts: opts.withDefaults(), tableMu: make(turn, 1), evlrMu: make(turn, 1)}
	if err := r.open(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// turn is a mutex that waits no longer than a context: the caller that holds it may be
// waiting for the network.
type turn chan struct{}

// lock takes the turn at once if it is free, whatever ctx says, and otherwise waits.
func (t turn) lock(ctx context.Context) error {
	select {
	case t <- struct{}{}:
		return nil
	default:
	}
	select {
	case t <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t turn) unlock() { <-t }

func (r *Reader) open(ctx context.Context) error {
	data, err := r.src.prefix(ctx, prefixBytes)
	if err != nil {
		return err
	}
	h, need, err := las.ParseHeader(data)
	if err != nil {
		return fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	if h == nil {
		if int64(need) <= int64(len(data)) || len(data) < prefixBytes {
			return fmt.Errorf("copc: %s: file of %d bytes is too short for a LAS header", r.src.key, len(data))
		}
		if data, err = r.src.prefix(ctx, int64(need)); err != nil {
			return err
		}
		if h, need, err = las.ParseHeader(data); err != nil {
			return fmt.Errorf("copc: %s: %w", r.src.key, err)
		}
		if h == nil {
			return fmt.Errorf("copc: %s: file of %d bytes is too short for a header of %d", r.src.key, len(data), need)
		}
	}
	r.header = h

	end := int64(h.OffsetToPoints)
	if end < int64(h.HeaderSize) {
		return fmt.Errorf("copc: %s: points at byte %d, inside the header of %d bytes", r.src.key, end, h.HeaderSize)
	}
	if end > r.opts.MaxHeaderBytes {
		return fmt.Errorf("copc: %s: %d bytes of header and VLRs, more than the limit of %d", r.src.key, end, r.opts.MaxHeaderBytes)
	}
	if int64(len(data)) < end {
		// The VLRs go on past what was read. A file that ends first is refused here.
		more, err := r.src.get(ctx, int64(len(data)), end-int64(len(data)))
		if err != nil {
			return err
		}
		data = append(data, more...)
	}
	// Kept with the 8 bytes after the VLRs, which say where a chunk table is.
	r.src.head = slices.Clone(data[:min(int64(len(data)), end+8)])
	section := r.src.head[h.HeaderSize:end:end]
	r.vlrs, _ = las.ParseVLRs(section, int(min(h.VLRCount, math.MaxInt32)))
	if r.extra, err = las.ExtraDimsOf(r.vlrs, h.ExtraBytes()); err != nil {
		return fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	// A file without points needs no codec: the reference tools don't look.
	if !h.Compressed || h.PointCount == 0 {
		return nil
	}
	rec := laz.FindVLR(r.vlrs)
	if rec == nil {
		return fmt.Errorf("copc: %s: the format byte says compressed, but there is no LASzip record", r.src.key)
	}
	if r.lazVLR, err = laz.ParseVLR(rec.Data); err != nil {
		return fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	if size := r.lazVLR.RecordLength(); size != int(h.RecordLength) {
		return fmt.Errorf("copc: %s: LASzip items add up to %d bytes, in records of %d", r.src.key, size, h.RecordLength)
	}
	return nil
}

// Header returns the file's header.
func (r *Reader) Header() *las.Header { return r.header }

// VLRs returns the file's variable-length records, the LASzip record included.
func (r *Reader) VLRs() []las.VLR { return r.vlrs }

// ExtraDims returns the dimensions of the extra bytes, if the file describes them.
func (r *Reader) ExtraDims() []las.ExtraDim { return r.extra }

// LASzip returns the file's LASzip record, or nil if its points are not compressed.
func (r *Reader) LASzip() *laz.VLR { return r.lazVLR }

// CRS returns the file's coordinate reference system as OGC WKT, or "" if its VLRs have
// no WKT record: WKT looks in the EVLRs too. GeoKeys reads the GeoTIFF records of older
// files.
func (r *Reader) CRS() string { return las.WKT(r.vlrs) }

// maxWKTSearch is how many EVLRs WKT looks at. Each takes a request, and a header can claim
// four billion of them, where writers make a few.
const maxWKTSearch = 1000

// WKT returns the file's coordinate reference system as OGC WKT, or "" if it has no WKT
// record. LAS 1.4 lets that record be an EVLR, after the points: if the VLRs have none, WKT
// goes through the EVLRs' headers for it. It reads no other EVLR's data, as the waveforms of
// a file can take gigabytes. A file with two WKT records is in error, says LAS 1.4: the
// VLRs' counts then, as in PDAL.
func (r *Reader) WKT(ctx context.Context) (string, error) {
	if wkt := r.CRS(); wkt != "" {
		return wkt, nil
	}
	h := r.header
	at := int64(min(h.EVLRStart, math.MaxInt64))
	for i := range h.EVLRCount {
		if i == maxWKTSearch {
			return "", fmt.Errorf("copc: %s: no WKT record in the VLRs and the first %d of %d EVLRs", r.src.key, i, h.EVLRCount)
		}
		head, err := r.src.upTo(ctx, at, las.EVLRHeaderSize)
		if err != nil {
			return "", err
		}
		v, _ := las.ParseEVLRs(head, 1)
		if len(v) == 0 {
			break // the file ends here, whatever the count says
		}
		at = satAdd(at, las.EVLRHeaderSize)
		size := int64(min(binary.LittleEndian.Uint64(head[20:]), math.MaxInt64))
		if !v[0].Is(las.ProjectionUserID, las.WKTRecordID) {
			at = satAdd(at, size)
			continue
		}
		if size > r.opts.MaxChunkBytes {
			return "", fmt.Errorf("copc: %s: WKT record of %d bytes, more than the limit of %d", r.src.key, size, r.opts.MaxChunkBytes)
		}
		v[0].Data, err = r.src.get(ctx, at, size)
		return las.WKT(v), err
	}
	return "", nil
}

// GeoKeys returns the GeoTIFF keys of the file's VLRs, or nil if they have none.
func (r *Reader) GeoKeys() (*las.GeoKeys, error) { return las.ParseGeoKeys(r.vlrs) }

// EVLRs returns the file's extended VLRs, reading them the first time.
func (r *Reader) EVLRs(ctx context.Context) ([]las.VLR, error) {
	if err := r.evlrMu.lock(ctx); err != nil {
		return nil, fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	defer r.evlrMu.unlock()
	if r.evlrRead {
		return r.evlrs, nil
	}
	h := r.header
	if h.EVLRCount > 0 {
		if h.EVLRStart > math.MaxInt64 {
			return nil, fmt.Errorf("copc: %s: EVLRs at byte %d", r.src.key, h.EVLRStart)
		}
		data, err := r.src.from(ctx, int64(h.EVLRStart), r.opts.MaxChunkBytes)
		if err != nil {
			return nil, err
		}
		r.evlrs, _ = las.ParseEVLRs(data, int(min(h.EVLRCount, math.MaxInt32)))
	}
	r.evlrRead = true
	return r.evlrs, nil
}

// ChunkTable returns where each chunk of a compressed file is, reading the table
// the first time. It returns nil for uncompressed files and unchunked ones, and
// for chunked files whose table is missing or damaged, which LASzip reads in turn.
func (r *Reader) ChunkTable(ctx context.Context) ([]laz.Chunk, error) {
	if err := r.tableMu.lock(ctx); err != nil {
		return nil, fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	defer r.tableMu.unlock()
	if !r.tableRead {
		if err := r.readTable(ctx); err != nil {
			return nil, err
		}
		r.tableRead = true
	}
	return r.table, nil
}

// upToEVLRs returns the bytes from offset to the EVLRs, or to the end of the file. A
// file's points are still readable if its EVLR offset is wrong, so reading to the
// end is the fallback: the references read such files.
func (r *Reader) upToEVLRs(ctx context.Context, offset int64) ([]byte, error) {
	h := r.header
	if end := int64(h.EVLRStart); h.EVLRCount > 0 && h.EVLRStart <= math.MaxInt64 && end > offset {
		if end-offset > r.opts.MaxChunkBytes {
			return nil, fmt.Errorf("copc: %s: %d bytes from offset %d, more than the limit of %d", r.src.key, end-offset, offset, r.opts.MaxChunkBytes)
		}
		if data, err := r.src.get(ctx, offset, end-offset); err == nil {
			return data, nil
		}
	}
	return r.src.from(ctx, offset, r.opts.MaxChunkBytes)
}

func (r *Reader) readTable(ctx context.Context) error {
	v := r.lazVLR
	if v == nil || v.Compressor == laz.CompressorPointwise {
		return nil
	}
	start := int64(r.header.OffsetToPoints)
	head, err := r.src.get(ctx, start, 8)
	if err != nil {
		return err
	}
	pointer := int64(binary.LittleEndian.Uint64(head))
	first := start + 8
	// With fixed chunks LASzip goes through the points in turn when the table is
	// no use. With variable chunks nothing says where they end.
	fallback := func(cause error) error {
		if v.Variable() {
			return fmt.Errorf("copc: %s: %w", r.src.key, cause)
		}
		r.sequential = true
		return nil
	}
	if pointer == start {
		// The compressor was interrupted before writing the table.
		return fallback(fmt.Errorf("%w: the file has none", laz.ErrBadChunkTable))
	}
	if pointer == -1 {
		// A compressor that could not seek back put the pointer at the very end.
		tail, err := r.src.suffix(ctx, 8)
		if err != nil {
			return err
		}
		pointer = int64(binary.LittleEndian.Uint64(tail))
	}
	if pointer < 0 {
		return fmt.Errorf("copc: %s: chunk table at byte %d", r.src.key, pointer)
	}
	// Most tables take one read. It is short because the pointer can be wrong: a longer
	// table is read whole once its start looks like one.
	left := int64(math.MaxInt64) // up to the EVLRs
	if h := r.header; h.EVLRCount > 0 && h.EVLRStart <= math.MaxInt64 && int64(h.EVLRStart) > pointer {
		left = int64(h.EVLRStart) - pointer
	}
	want := min(left, tableBytes, r.opts.MaxChunkBytes)
	data, err := r.src.upTo(ctx, pointer, max(want, laz.TableHeaderSize))
	if err != nil {
		return err
	}
	if len(data) < laz.TableHeaderSize {
		return fmt.Errorf("copc: %s: chunk table cut short at %d bytes: %w", r.src.key, len(data), zarr.ErrOutOfRange)
	}
	if _, err := laz.ParseChunkTableHeader(data); err != nil {
		return fallback(err)
	}
	r.sequential = false
	data = data[:min(int64(len(data)), want)]
	chunks, err := laz.ParseChunkTable(data, v, first, pointer, r.header.PointCount, r.opts.MaxChunks)
	if errors.Is(err, io.ErrUnexpectedEOF) && int64(len(data)) == want && want < left {
		if data, err = r.upToEVLRs(ctx, pointer); err != nil {
			return err
		}
		chunks, err = laz.ParseChunkTable(data, v, first, pointer, r.header.PointCount, r.opts.MaxChunks)
	}
	if err != nil {
		if errors.Is(err, laz.ErrBadChunkTable) {
			return fallback(err)
		}
		return fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	r.table = chunks
	return nil
}

// Chunks returns the file's points a chunk at a time, in order. Each chunk's
// Points is new, with the columns of fields; files without chunks of their own
// come in batches. Chunks are decoded ahead in parallel. Fields of 0 selects all.
func (r *Reader) Chunks(ctx context.Context, fields las.Field) iter.Seq2[*las.Points, error] {
	return func(yield func(*las.Points, error) bool) {
		if fields == 0 {
			fields = las.All
		}
		if r.header.PointCount == 0 {
			return
		}
		var err error
		switch {
		case r.lazVLR == nil:
			err = r.eachUncompressed(ctx, fields, yield)
		case r.lazVLR.Compressor == laz.CompressorPointwise:
			err = r.eachStream(ctx, fields, yield)
		default:
			if _, err = r.ChunkTable(ctx); err == nil {
				if r.sequential {
					err = r.eachSequential(ctx, fields, yield)
				} else {
					err = r.eachChunk(ctx, fields, yield)
				}
			}
		}
		if err != nil && !errors.Is(err, errStop) {
			yield(nil, err)
		}
	}
}

// errStop ends a loop whose consumer stopped asking.
var errStop = errors.New("copc: stopped")

// freeModels is how much memory the models of a decoder take without counting against
// the limit. Those of every point format fit, with more than 300 extra bytes, so a small
// limit still reads the files it did before models counted.
const freeModels = 8 << 20

// models returns how much of the limit the models of one decoder take.
func (r *Reader) models() uint64 {
	if r.lazVLR == nil {
		return 0
	}
	return uint64(max(r.lazVLR.ModelBytes()-freeModels, 0))
}

// checkDecoded refuses to decode n points at once if that takes more memory than the
// limit: their columns, their records while decoding, and one decoder's models.
func (r *Reader) checkDecoded(fields las.Field, n uint64) error {
	return r.checkMemory(fields, n, n, 1)
}

// checkMemory refuses to decode n points into columns if that takes more memory than
// the limit, with at most records of them held as records at once, by so many decoders.
func (r *Reader) checkMemory(fields las.Field, n, records, decoders uint64) error {
	h := r.header
	column := uint64(las.ColumnBytes(h.Format, h.ExtraBytes(), fields))
	record := uint64(h.RecordLength)
	models := r.models()
	left := uint64(r.opts.MaxDecodedBytes)
	for _, m := range [...]struct{ count, size uint64 }{{n, column}, {records, record}, {decoders, models}} {
		if m.size > 0 && m.count > left/m.size {
			what := fmt.Sprintf("%d points of %d bytes each, and %d records of %d bytes at once", n, column, records, record)
			if models > 0 {
				what = fmt.Sprintf("%d points of %d bytes each, %d records of %d bytes at once, and %d decoders with %d bytes of models each", n, column, records, record, decoders, models)
			}
			return fmt.Errorf("copc: %s: %s, more than the limit of %d bytes", r.src.key, what, r.opts.MaxDecodedBytes)
		}
		left -= m.count * m.size
	}
	return nil
}

// decoders returns how many goroutines may decode n points into their columns at once, each
// with the records of a chunk of up to largest points: as many as Options.Concurrency, if
// there are as many chunks and the limit on decoded memory allows it.
func (r *Reader) decoders(fields las.Field, n, largest uint64, chunks int) (int, error) {
	workers := uint64(min(r.opts.Concurrency, chunks))
	check := func() error {
		return r.checkMemory(fields, n, min(n, workers*largest), workers)
	}
	err := check()
	for err != nil && workers > 1 && r.models() > 0 {
		workers-- // records with hundreds of extra bytes: fewer decoders can still fit
		err = check()
	}
	return int(workers), err
}

// newPoints returns n points shaped like the file's.
func (r *Reader) newPoints(fields las.Field, n int) *las.Points {
	h := r.header
	p := las.NewPoints(h.Format, h.ExtraBytes(), fields, n)
	p.Scale, p.Offset = h.Scale, h.Offset
	p.ExtraDims = r.extra
	return p
}

// batch returns how many points of an uncompressed file to read at a time.
func (r *Reader) batch() (uint64, error) {
	size := int64(r.header.RecordLength)
	batch := min(uint64(batchPoints), uint64(r.opts.MaxChunkBytes/size))
	if batch == 0 {
		return 0, fmt.Errorf("copc: %s: records of %d bytes, more than the limit of %d bytes in a read", r.src.key, size, r.opts.MaxChunkBytes)
	}
	return batch, nil
}

func (r *Reader) eachUncompressed(ctx context.Context, fields las.Field, yield func(*las.Points, error) bool) error {
	h := r.header
	size := int64(h.RecordLength)
	offset := int64(h.OffsetToPoints)
	batch, err := r.batch()
	if err != nil {
		return err
	}
	if err := r.checkDecoded(fields, min(batch, h.PointCount)); err != nil {
		return err
	}
	for done := uint64(0); done < h.PointCount; {
		n := min(h.PointCount-done, batch)
		data, err := r.src.get(ctx, offset, int64(n)*size)
		if err != nil {
			return err
		}
		p := r.newPoints(fields, int(n))
		if err := p.Unpack(0, data, int(n), int(size)); err != nil {
			return err
		}
		if !yield(p, nil) {
			return errStop
		}
		offset += int64(n) * size
		done += n
	}
	return nil
}

func (r *Reader) eachStream(ctx context.Context, fields las.Field, yield func(*las.Points, error) bool) error {
	h := r.header
	data, err := r.upToEVLRs(ctx, int64(h.OffsetToPoints))
	if err != nil {
		return err
	}
	if h.PointCount > r.opts.MaxPoints {
		return fmt.Errorf("copc: %s: %d points, more than the limit of %d", r.src.key, h.PointCount, r.opts.MaxPoints)
	}
	if err := r.checkDecoded(fields, min(h.PointCount, batchPoints)); err != nil {
		return err
	}
	d, err := laz.NewDecoder(r.lazVLR, fields)
	if err != nil {
		return fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	s := d.NewStream(data, int(h.PointCount))
	for left := h.PointCount; left > 0; {
		n := int(min(left, batchPoints))
		p := r.newPoints(fields, n)
		if _, err := s.Next(p, 0, n); err != nil {
			return fmt.Errorf("copc: %s: %w", r.src.key, err)
		}
		if !yield(p, nil) {
			return errStop
		}
		left -= uint64(n)
	}
	return nil
}

// eachSequential goes through fixed-size chunks in turn, without a chunk table:
// where a chunk ends says where the next starts.
func (r *Reader) eachSequential(ctx context.Context, fields las.Field, yield func(*las.Points, error) bool) error {
	h := r.header
	data, err := r.upToEVLRs(ctx, int64(h.OffsetToPoints)+8)
	if err != nil {
		return err
	}
	if uint64(r.lazVLR.ChunkSize) > r.opts.MaxChunkPoints {
		return fmt.Errorf("copc: %s: chunks of %d points, more than the limit of %d", r.src.key, r.lazVLR.ChunkSize, r.opts.MaxChunkPoints)
	}
	if err := r.checkDecoded(fields, min(h.PointCount, uint64(r.lazVLR.ChunkSize))); err != nil {
		return err
	}
	d, err := laz.NewDecoder(r.lazVLR, fields)
	if err != nil {
		return fmt.Errorf("copc: %s: %w", r.src.key, err)
	}
	pos := 0
	for left := h.PointCount; left > 0; {
		n := int(min(left, uint64(r.lazVLR.ChunkSize)))
		p := r.newPoints(fields, n)
		used, err := d.Decode(p, 0, data[pos:], n)
		if err != nil {
			return fmt.Errorf("copc: %s: chunk at byte %d: %w", r.src.key, pos, err)
		}
		pos += used
		if !yield(p, nil) {
			return errStop
		}
		left -= uint64(n)
	}
	return nil
}

// eachChunk reads chunks in order, a window of them in parallel, as many as the limit on
// decoded memory allows at once.
func (r *Reader) eachChunk(ctx context.Context, fields las.Field, yield func(*las.Points, error) bool) error {
	window := max(r.opts.Concurrency*4, 1)
	for start := 0; start < len(r.table); {
		var total uint64
		end := start
		for end < len(r.table) && end-start < window {
			c := r.table[end]
			if err := r.checkChunk(c); err != nil {
				return err
			}
			decoders := uint64(min(end-start+1, r.opts.Concurrency))
			if err := r.checkMemory(fields, total+c.Points, total+c.Points, decoders); err != nil {
				if end == start {
					return err
				}
				break
			}
			total += c.Points
			end++
		}
		chunks := r.table[start:end]
		out := make([]*las.Points, len(chunks))
		spans := make([]span, 0, len(chunks))
		for i, c := range chunks {
			out[i] = r.newPoints(fields, int(c.Points))
			if c.Points > 0 {
				spans = append(spans, span{offset: c.Offset, size: c.Size, index: i})
			}
		}
		err := readSpans(ctx, r.src, spans, &r.opts, func() (*laz.Decoder, error) {
			return r.newDecoder(fields)
		}, func(d *laz.Decoder, s span, bytes []byte) error {
			return r.decodeChunk(d, out[s.index], 0, chunks[s.index], bytes)
		})
		if err != nil {
			return err
		}
		for _, p := range out {
			if !yield(p, nil) {
				return errStop
			}
		}
		start = end
	}
	return nil
}

// checkChunk refuses a chunk over the limits.
func (r *Reader) checkChunk(c laz.Chunk) error {
	if c.Size > r.opts.MaxChunkBytes {
		return fmt.Errorf("copc: %s: chunk of %d bytes, more than the limit of %d", r.src.key, c.Size, r.opts.MaxChunkBytes)
	}
	if c.Points > r.opts.MaxChunkPoints {
		return fmt.Errorf("copc: %s: chunk of %d points, more than the limit of %d", r.src.key, c.Points, r.opts.MaxChunkPoints)
	}
	return nil
}

// newDecoder returns a decoder for the file's chunks, or nil if they are not compressed.
func (r *Reader) newDecoder(fields las.Field) (*laz.Decoder, error) {
	if r.lazVLR == nil {
		return nil, nil
	}
	return laz.NewDecoder(r.lazVLR, fields)
}

// decodeChunk decodes a chunk into the columns of p from point at on.
func (r *Reader) decodeChunk(d *laz.Decoder, p *las.Points, at int, c laz.Chunk, bytes []byte) error {
	if d == nil {
		return p.Unpack(at, bytes, int(c.Points), int(r.header.RecordLength))
	}
	used, err := d.Decode(p, at, bytes, int(c.Points))
	if err != nil {
		return fmt.Errorf("copc: %s: chunk at byte %d: %w", r.src.key, c.Offset, err)
	}
	if int64(used) != c.Size {
		return fmt.Errorf("copc: %s: chunk at byte %d takes %d bytes, and the table says %d: it is corrupt", r.src.key, c.Offset, used, c.Size)
	}
	return nil
}

// ReadAll returns all of the file's points in one Points.
func (r *Reader) ReadAll(ctx context.Context, fields las.Field) (*las.Points, error) {
	if fields == 0 {
		fields = las.All
	}
	n := r.header.PointCount
	if n > r.opts.MaxPoints {
		return nil, fmt.Errorf("copc: %s: %d points, more than the limit of %d", r.src.key, n, r.opts.MaxPoints)
	}
	if err := r.checkDecoded(fields, n); err != nil {
		return nil, err
	}
	if chunks, err := r.places(ctx); err != nil {
		return nil, err
	} else if len(chunks) > 0 {
		return r.readChunks(ctx, fields, chunks)
	}
	all := r.newPoints(fields, 0)
	room := 0
	for p, err := range r.Chunks(ctx, fields) {
		if err != nil {
			return nil, err
		}
		if have := all.Len(); have+p.Len() > room {
			// The header can promise more points than the file has, so the room for them
			// grows with those that have come.
			room = int(min(uint64(4*(have+p.Len())), n))
			all.Resize(room)
			all.Resize(have)
		}
		if err := all.AppendPoints(p); err != nil {
			return nil, err
		}
	}
	if uint64(all.Len()) != n {
		return nil, fmt.Errorf("copc: %s: read %d of %d points", r.src.key, all.Len(), n)
	}
	return all, nil
}

// places returns the chunks of a compressed file, or the batches of an uncompressed one. It
// returns none if only reading the points in turn shows where they are, or that they end
// too soon.
func (r *Reader) places(ctx context.Context) ([]laz.Chunk, error) {
	h := r.header
	if h.PointCount == 0 {
		return nil, nil
	}
	if r.lazVLR != nil {
		chunks, err := r.ChunkTable(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range chunks {
			if err := r.checkChunk(c); err != nil {
				return nil, err
			}
		}
		return chunks, nil
	}
	batch, err := r.batch()
	if err != nil {
		return nil, err
	}
	start, size := int64(h.OffsetToPoints), int64(h.RecordLength)
	if bytes := int64(h.PointCount) * size; bytes > r.opts.MaxRequestBytes {
		// With several requests, the first one says little about the last.
		if has, _, err := r.src.has(ctx, start+bytes-1); err != nil || !has {
			return nil, nil
		}
	}
	var batches []laz.Chunk
	for first := uint64(0); first < h.PointCount; first += batch {
		n := min(h.PointCount-first, batch)
		batches = append(batches, laz.Chunk{Offset: start + int64(first)*size, Size: int64(n) * size, FirstPoint: first, Points: n})
	}
	return batches, nil
}

// readChunks decodes chunks that hold all of the file's points, each to its place in one
// Points.
func (r *Reader) readChunks(ctx context.Context, fields las.Field, chunks []laz.Chunk) (*las.Points, error) {
	n := r.header.PointCount
	spans := make([]span, 0, len(chunks))
	var largest uint64
	for i, c := range chunks {
		if c.Points > 0 {
			spans = append(spans, span{offset: c.Offset, size: c.Size, index: i})
			largest = max(largest, c.Points)
		}
	}
	o := r.opts
	var err error
	if o.Concurrency, err = r.decoders(fields, n, largest, len(spans)); err != nil {
		return nil, err
	}
	// Allocated once the file has shown that it holds some points.
	all := sync.OnceValue(func() *las.Points { return r.newPoints(fields, int(n)) })
	err = readSpans(ctx, r.src, spans, &o, func() (*laz.Decoder, error) {
		return r.newDecoder(fields)
	}, func(d *laz.Decoder, s span, bytes []byte) error {
		c := chunks[s.index]
		return r.decodeChunk(d, all(), int(c.FirstPoint), c, bytes)
	})
	if err != nil {
		return nil, err
	}
	return all(), nil
}
