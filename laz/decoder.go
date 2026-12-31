package laz

import (
	"fmt"
	"math"

	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz/internal/codec"
)

// Decoder decodes the points of one chunk at a time. It reuses its state between
// chunks, so a program decoding in parallel uses one per goroutine.
type Decoder struct {
	r       *codec.ChunkReader
	fields  las.Field
	records []byte
}

// NewDecoder returns a decoder for a file's LASzip record. Only the layers of the
// fields asked for are decoded, in formats 6 to 10; other formats have no layers
// and decode everything. Its models take up to v.ModelBytes() whatever the fields: check
// that first for a file you don't trust, as copc.Options.MaxDecodedBytes does.
func NewDecoder(v *VLR, fields las.Field) (*Decoder, error) {
	if n := v.RecordLength(); n == 0 || n > math.MaxUint16 {
		return nil, fmt.Errorf("laz: items add up to records of %d bytes", n)
	}
	r, err := codec.NewChunkReader(v.codec(), selective(fields))
	if err != nil {
		return nil, fmt.Errorf("laz: %w", err)
	}
	return &Decoder{r: r, fields: fields}, nil
}

// RecordLength returns the size of a record.
func (d *Decoder) RecordLength() int { return d.r.RecordSize() }

// DecodeRecords decodes the n points of a chunk into dst, which must hold n
// records in their layout on disk, and returns the bytes the chunk took. It needs
// only the chunk's bytes and n. Fields whose layer was not asked for hold the
// value of the chunk's first point.
func (d *Decoder) DecodeRecords(dst, chunk []byte, n int) (consumed int, err error) {
	return d.r.Decode(dst, chunk, n)
}

// Decode decodes the n points of a chunk into dst's columns from point at, and
// returns the bytes the chunk took.
func (d *Decoder) Decode(dst *las.Points, at int, chunk []byte, n int) (consumed int, err error) {
	size := d.r.RecordSize() * n
	if cap(d.records) < size {
		d.records = make([]byte, size)
	}
	consumed, err = d.r.Decode(d.records[:size], chunk, n)
	if err != nil {
		return 0, err
	}
	if err := dst.Unpack(at, d.records[:size], n, d.r.RecordSize()); err != nil {
		return 0, err
	}
	return consumed, nil
}

// Stream decodes a compressed stream a few points at a time: an unchunked file's
// points (compressor 1), where one chunk would hold them all.
type Stream struct {
	d       *Decoder
	data    []byte
	started bool
	left    int
}

// NewStream returns a stream over the bytes of n points.
func (d *Decoder) NewStream(data []byte, n int) *Stream {
	return &Stream{d: d, data: data, left: n}
}

// Next decodes up to the next n points into dst's columns from point at and
// returns how many it decoded, 0 at the end.
func (s *Stream) Next(dst *las.Points, at, n int) (int, error) {
	n = min(n, s.left)
	if n <= 0 {
		return 0, nil
	}
	d := s.d
	size := d.r.RecordSize()
	if cap(d.records) < n*size {
		d.records = make([]byte, n*size)
	}
	buf := d.records[:n*size]
	if !s.started {
		if err := d.r.Start(buf, s.data); err != nil {
			return 0, err
		}
		s.started = true
		if err := d.r.Continue(buf[size:], n-1); err != nil {
			return 0, err
		}
	} else if err := d.r.Continue(buf, n); err != nil {
		return 0, err
	}
	s.left -= n
	if err := dst.Unpack(at, buf, n, size); err != nil {
		return 0, err
	}
	return n, nil
}

// Consumed returns the bytes the stream has read so far.
func (s *Stream) Consumed() int { return s.d.r.Consumed() }
