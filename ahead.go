package copc

import (
	"cmp"
	"context"
	"sync"

	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// An uncompressed file is read up to groupBatches batches at a time, and aheadGroups such
// groups may be in memory or on their way: one for the caller of Chunks to work on, and two
// that are read meanwhile. With records of 30 bytes these are 18 MB, and their points take as
// much. In a simulation with 50 ms for each request and 15 ms of work on each batch, the
// caller waited 0.15 s for the 80 batches of a file, 0.6 s with two groups, and 5.2 s when it
// read a batch at a time.
const (
	groupBatches = 4
	aheadGroups  = 3
)

// pipeline brings the points of a file's chunks, or of an uncompressed file's batches, to the
// caller of Chunks, and works on the next ones while the caller works on one.
type pipeline struct {
	*Reader
	fields las.Field
	// at returns chunk i of the file, or false after the last.
	at func(i int) (laz.Chunk, bool)
	// window is how many chunks may be decoded, or soon, until the caller is done with the
	// first of them. For an uncompressed file it counts those that are being read too.
	window int
	// first is how many chunks to read together at the start, and most is how many later.
	first, most int
	// workers is how many goroutines decode.
	workers int

	working sync.WaitGroup
	// These hold no more than window pieces, so sending to them does not wait.
	todo  chan *piece // for the workers
	out   chan *piece // for the caller, in the order of the file
	taken chan *piece // that the caller is done with
}

// piece is a chunk on its way to the caller.
type piece struct {
	laz.Chunk
	read   *read // brings its bytes, and those of others
	points *las.Points
	err    error
	ready  chan struct{} // closed once points or err is set
}

// read is a request for the bytes of some pieces.
type read struct {
	request
	data []byte
	err  error
	done chan struct{} // closed once data or err is set
}

// newPipeline returns a pipeline for the chunks of the chunk table, or for the batches of an
// uncompressed file. Of a compressed file it decodes a window of four chunks for each
// goroutine, and reads as many more. The records of an uncompressed file take no time to
// decode, and as much memory as their points, so there it is a few batches in all, and only
// one before the caller comes back for more.
func (r *Reader) newPipeline(fields las.Field) (*pipeline, error) {
	pl := &pipeline{Reader: r, fields: fields}
	if r.lazVLR != nil {
		pl.at = func(i int) (laz.Chunk, bool) {
			if i >= len(r.table) {
				return laz.Chunk{}, false
			}
			return r.table[i], true
		}
		var largest uint64
		for _, c := range r.table {
			largest = max(largest, c.Points)
		}
		pl.window = 4 * r.opts.Concurrency
		pl.first, pl.most = pl.window, pl.window
		pl.workers, _ = r.decoders(fields, largest, largest, pl.window) // plan refuses a chunk that is too large
	} else {
		batch, err := r.batch()
		if err != nil {
			return nil, err
		}
		pl.at = func(i int) (laz.Chunk, bool) { return r.batchAt(i, batch) }
		pl.first = 1
		pl.most = int(max(1, min(groupBatches, r.opts.MaxRequestBytes/(int64(batch)*int64(r.header.RecordLength)))))
		pl.window = aheadGroups * pl.most
		pl.workers = min(r.opts.Concurrency, pl.window)
	}
	pl.todo, pl.out, pl.taken = make(chan *piece, pl.window), make(chan *piece, pl.window), make(chan *piece, pl.window)
	return pl, nil
}

// eachChunk yields the points of a file's chunks, or batches, in their order. An error comes
// after all the chunks before the one that it is about.
func (r *Reader) eachChunk(ctx context.Context, fields las.Field, yield func(*las.Points, error) bool) error {
	pl, err := r.newPipeline(fields)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer pl.working.Wait() // nothing reads from the store once the caller's loop has ended
	defer cancel()
	var last error // what comes after the last piece
	pl.working.Go(func() {
		defer close(pl.out)
		defer close(pl.todo)
		last = pl.plan(ctx)
	})
	for range pl.workers {
		pl.working.Go(func() { pl.decode(ctx) })
	}
	for p := range pl.out {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-p.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
		if p.err != nil {
			return p.err
		}
		points := p.points
		p.points = nil // they are the caller's now
		if !yield(points, nil) {
			return errStop
		}
		pl.taken <- p
	}
	return cmp.Or(last, ctx.Err())
}

// plan has the file read, a group of pieces at a time, and passes them on to the workers and
// the caller as there is room for their points. It returns nil after the last piece, or if ctx
// ends, and otherwise which limit the next one is over.
func (pl *pipeline) plan(ctx context.Context) error {
	compressed := pl.lazVLR != nil
	pieces, points, begun := 0, uint64(0), false // what counts against the window and the limits
	// wait returns once the caller is done with another piece, or false if ctx ends.
	wait := func() bool {
		select {
		case p := <-pl.taken:
			pieces, points, begun = pieces-1, points-p.Points, true
			return true
		case <-ctx.Done():
			return false
		}
	}
	// add counts some more pieces with n points once there is room for them.
	add := func(more int, n uint64) bool {
		for pieces > 0 && (pieces+more > pl.window || pl.checkMemory(pl.fields, points+n, points+n, uint64(pl.workers)) != nil) {
			if !wait() {
				return false
			}
		}
		pieces, points = pieces+more, points+n
		return true
	}
	underWay := make(chan struct{}, pl.opts.Requests)
	for next, size := 0, pl.first; ; size = min(2*size, pl.most) {
		group, n, err := pl.group(next, size)
		if len(group) == 0 {
			return err
		}
		// A caller that stops at the first chunk costs no more than the first group.
		if next > 0 && !begun && !wait() {
			return nil
		}
		next += len(group)
		// Uncompressed records count from the request on. A few compressed chunks are small.
		if !compressed && !add(len(group), n) {
			return nil
		}
		var spans []span
		for i, p := range group {
			if p.Points > 0 {
				spans = append(spans, span{offset: p.Offset, size: p.Size, index: i})
			}
		}
		for _, q := range mergeSpans(spans, pl.opts.MergeGap, pl.opts.MaxRequestBytes) {
			rd := &read{request: q, done: make(chan struct{})}
			for _, s := range q.spans {
				group[s.index].read = rd
			}
			select {
			case underWay <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
			pl.working.Go(func() {
				defer close(rd.done)
				rd.data, rd.err = pl.src.get(ctx, rd.offset, rd.size)
				<-underWay
			})
		}
		for _, p := range group {
			if compressed && !add(1, p.Points) {
				return nil
			}
			pl.todo <- p
			pl.out <- p
		}
	}
}

// group returns up to size pieces from piece next on, as many as fit the limits together, and
// the number of their points. If there is none, the error says why, or is nil after the last.
func (pl *pipeline) group(next, size int) (group []*piece, points uint64, err error) {
	for len(group) < size {
		c, ok := pl.at(next + len(group))
		if !ok {
			break
		}
		n := points + c.Points
		if pl.lazVLR != nil {
			if err = pl.checkChunk(c); err == nil {
				err = pl.checkMemory(pl.fields, n, n, uint64(min(len(group)+1, pl.opts.Concurrency)))
			}
		} else if len(group) > 0 {
			err = pl.checkDecoded(pl.fields, aheadGroups*n) // with room for the other groups
		} else {
			err = pl.checkDecoded(pl.fields, n)
		}
		if err != nil {
			break // it may fit alone, in the next group
		}
		group, points = append(group, &piece{Chunk: c, ready: make(chan struct{})}), n
	}
	return group, points, err
}

// decode decodes pieces until there are no more, with one decoder.
func (pl *pipeline) decode(ctx context.Context) {
	var d *laz.Decoder
	for p := range pl.todo {
		bytes, err := pl.bytesOf(ctx, p)
		if err == nil && d == nil {
			d, err = pl.newDecoder(pl.fields)
		}
		if err == nil {
			p.points = pl.newPoints(pl.fields, int(p.Points))
			if p.Points > 0 {
				err = pl.decodeChunk(d, p.points, 0, p.Chunk, bytes)
			}
		}
		p.err = err
		close(p.ready)
	}
}

// bytesOf waits for the bytes of a piece and returns them.
func (pl *pipeline) bytesOf(ctx context.Context, p *piece) ([]byte, error) {
	rd := p.read
	if rd == nil {
		return nil, nil // no points, no bytes
	}
	p.read = nil // its bytes can go once all of its pieces are decoded
	select {
	case <-rd.done:
	case <-ctx.Done():
	}
	switch err := ctx.Err(); {
	case err != nil:
		return nil, err
	case rd.err != nil && len(rd.spans) > 1:
		// The file may be cut short after this piece. It is alone from here on, so that an
		// error is about the first piece that can't be read.
		return pl.src.get(ctx, p.Offset, p.Size)
	case rd.err != nil:
		return nil, rd.err
	}
	return rd.data[p.Offset-rd.offset:][:p.Size], nil
}
