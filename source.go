package copc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	zarr "github.com/solomonsealed/zarr-go"
)

// source reads ranges of one value of a store, and checks what comes back: a
// server may send less than asked for.
type source struct {
	store zarr.Store
	key   string
	// head is the start of the value, as far as it is in memory.
	head []byte
}

// Get returns exactly n bytes at offset.
func (s source) get(ctx context.Context, offset, n int64) ([]byte, error) {
	if offset < 0 || n < 0 {
		return nil, fmt.Errorf("copc: %s: %d bytes at offset %d", s.key, n, offset)
	}
	if n == 0 {
		return nil, nil
	}
	if end := satAdd(offset, n); end <= int64(len(s.head)) {
		return s.head[offset:end:end], nil
	}
	data, ok, err := s.store.Get(ctx, s.key, zarr.ByteRange{Offset: offset, Length: n})
	if err != nil {
		return nil, fmt.Errorf("copc: %s: %w", s.key, err)
	}
	if !ok {
		return nil, fmt.Errorf("copc: %s: not found", s.key)
	}
	if int64(len(data)) != n {
		return nil, fmt.Errorf("copc: %s: got %d bytes of %d at offset %d: the file is cut short", s.key, len(data), n, offset)
	}
	return data, nil
}

// prefix returns up to n bytes from the start: all of the value if it is shorter.
func (s source) prefix(ctx context.Context, n int64) ([]byte, error) {
	return s.upTo(ctx, 0, n)
}

// from returns everything from offset to the end of the value, refusing more than limit
// bytes without fetching them: a file decides the offset.
func (s source) from(ctx context.Context, offset, limit int64) ([]byte, error) {
	data, err := s.upTo(ctx, offset, satAdd(limit, 1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("copc: %s: more than %d bytes from offset %d, the limit", s.key, limit, offset)
	}
	return data, nil
}

// upTo returns up to n bytes at offset: fewer if the value ends first. Some stores
// send what there is. zarr-go's refuse a range past the end of a value with a
// *zarr.RangeError, which says how long the value is if the store knows: upTo then
// reads what there is. Others say only that the value exists, and an interrupted read
// looks just the same. So a read of the range's last byte tells the two apart, and
// reads of single bytes then find where the value ends: whatever goes wrong, nothing
// reads past the range.
func (s source) upTo(ctx context.Context, offset, n int64) ([]byte, error) {
	if offset < 0 || n <= 0 {
		// A length of 0 would ask for the rest of the value.
		return nil, fmt.Errorf("copc: %s: up to %d bytes at offset %d", s.key, n, offset)
	}
	data, ok, err := s.store.Get(ctx, s.key, zarr.ByteRange{Offset: offset, Length: n})
	if err == nil && !ok {
		return nil, fmt.Errorf("copc: %s: not found", s.key)
	}
	if err == nil {
		return data[:min(int64(len(data)), n)], nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("copc: %s: %w", s.key, ctx.Err())
	}
	if !ok {
		return nil, fmt.Errorf("copc: %s: %w", s.key, err)
	}
	size := sizeOf(err)
	if size < 0 {
		last := satAdd(offset, n) - 1
		has, lastSize, herr := s.has(ctx, last)
		if herr != nil || has {
			// The value holds the range: the read failed for another reason.
			return nil, fmt.Errorf("copc: %s: %w", s.key, err)
		}
		size = lastSize
	}
	if size >= 0 {
		if size < offset {
			return nil, fmt.Errorf("copc: %s: %w", s.key, err)
		}
		return s.get(ctx, offset, min(n, size-offset))
	}
	if offset > 0 {
		if has, _, herr := s.has(ctx, offset-1); herr != nil {
			return nil, herr
		} else if !has {
			return nil, fmt.Errorf("copc: %s: %w", s.key, err)
		}
	}
	// The value ends in [offset, last]: at the first byte it doesn't have.
	lo, hi := offset, satAdd(offset, n)-1
	for lo < hi {
		mid := lo + (hi-lo)/2
		has, _, herr := s.has(ctx, mid)
		if herr != nil {
			return nil, herr
		}
		if has {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return s.get(ctx, offset, lo-offset)
}

// has reports whether the value has a byte at offset. A store that refuses the read
// and says the value exists has no byte there, as far as upTo can tell; if it refuses
// with a *zarr.RangeError, size is the value's size where the store knows it, and
// otherwise -1.
func (s source) has(ctx context.Context, offset int64) (has bool, size int64, err error) {
	data, ok, err := s.store.Get(ctx, s.key, zarr.ByteRange{Offset: offset, Length: 1})
	switch {
	case ctx.Err() != nil:
		return false, -1, fmt.Errorf("copc: %s: %w", s.key, ctx.Err())
	case err != nil && !ok:
		return false, -1, fmt.Errorf("copc: %s: %w", s.key, err)
	case err == nil && !ok:
		return false, -1, fmt.Errorf("copc: %s: not found", s.key)
	}
	return err == nil && len(data) == 1, sizeOf(err), nil
}

// sizeOf returns the size of a value that a *zarr.RangeError gives, or -1.
func sizeOf(err error) int64 {
	var re *zarr.RangeError
	if errors.As(err, &re) {
		return re.Size
	}
	return -1
}

// satAdd returns a+b for b >= 0, or math.MaxInt64 if that overflows.
func satAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// suffix returns the last n bytes.
func (s source) suffix(ctx context.Context, n int64) ([]byte, error) {
	data, ok, err := s.store.Get(ctx, s.key, zarr.ByteRange{Offset: -n})
	if err != nil {
		return nil, fmt.Errorf("copc: %s: %w", s.key, err)
	}
	if !ok {
		return nil, fmt.Errorf("copc: %s: not found", s.key)
	}
	if int64(len(data)) != n {
		return nil, fmt.Errorf("copc: %s: got %d of the last %d bytes", s.key, len(data), n)
	}
	return data, nil
}

// span is a range of a file holding one chunk.
type span struct {
	offset, size int64
	// index is what the caller needs to find its chunk again.
	index int
}

// request is one read that covers several spans.
type request struct {
	offset, size int64
	spans        []span
}

// mergeSpans groups spans into requests: spans closer than gap share a request,
// up to maxBytes of it, as zarr-go does for the inner chunks of a shard.
func mergeSpans(spans []span, gap, maxBytes int64) []request {
	slices.SortFunc(spans, func(a, b span) int {
		switch {
		case a.offset < b.offset:
			return -1
		case a.offset > b.offset:
			return 1
		}
		return 0
	})
	var out []request
	for _, s := range spans {
		if n := len(out); n > 0 {
			last := &out[n-1]
			end := last.offset + last.size
			if gap >= 0 && s.offset-end <= gap && s.offset >= end && s.offset+s.size-last.offset <= maxBytes {
				last.size = s.offset + s.size - last.offset
				last.spans = append(last.spans, s)
				continue
			}
		}
		out = append(out, request{offset: s.offset, size: s.size, spans: []span{s}})
	}
	return out
}

// fullRequests is how many requests of Options.MaxRequestBytes a read holds. While its
// goroutines decode one, others are on their way. More would take memory and save little time.
const fullRequests = 4

// readSpans fetches spans and calls fn for each with its bytes. Nearby spans share
// a request; the chunks of a request still decode on separate goroutines, or merging
// would make a file decode one request at a time. Each goroutine has its own state,
// such as a decoder. Once a call fails or ctx ends, no new ones start.
//
// Requests go out in the order of the file, ahead of the goroutines that call fn, which
// take the spans in the same order: with one goroutine, a file with several faults gives the
// error of the first, whichever request fails first.
func readSpans[S any](ctx context.Context, src source, spans []span, o *Options, newState func() (S, error), fn func(state S, s span, data []byte) error) error {
	type fetch struct {
		request
		done chan struct{} // closed once data or err is set
		data []byte
		err  error
		left atomic.Int64
	}
	requests := mergeSpans(spans, o.MergeGap, o.MaxRequestBytes)
	fetches := make([]fetch, len(requests))
	type job struct {
		f *fetch
		s span
	}
	jobs := make([]job, 0, len(spans))
	for i := range requests {
		f := &fetches[i]
		f.request, f.done = requests[i], make(chan struct{})
		f.left.Store(int64(len(f.spans)))
		for _, s := range f.spans {
			jobs = append(jobs, job{f, s})
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	var fetching sync.WaitGroup
	defer fetching.Wait() // nothing reads from the store once the call returns
	defer cancel()
	var failed atomic.Bool
	underWay := make(chan struct{}, o.Requests)
	decoded := make(chan *fetch, len(fetches))
	fetching.Go(func() {
		// What the requests hold that are under way or not decoded yet. There is room for
		// a few large ones, and always for a span for each goroutine.
		heldSpans, heldBytes := 0, int64(0)
		room := int64(min(o.Concurrency+1, fullRequests)) * min(o.MaxRequestBytes, math.MaxInt64/fullRequests)
		for i := range fetches {
			f := &fetches[i]
			for heldSpans >= o.Concurrency && heldBytes+f.size > room {
				select {
				case d := <-decoded:
					heldSpans, heldBytes = heldSpans-len(d.spans), heldBytes-d.size
				case <-ctx.Done():
					return
				}
			}
			select {
			case underWay <- struct{}{}:
			case <-ctx.Done():
				return
			}
			if failed.Load() || ctx.Err() != nil {
				return
			}
			heldSpans, heldBytes = heldSpans+len(f.spans), heldBytes+f.size
			fetching.Go(func() {
				defer close(f.done)
				if f.data, f.err = src.get(ctx, f.offset, f.size); f.err != nil {
					failed.Store(true)
				}
				<-underWay
			})
		}
	})
	return parallel(ctx, len(jobs), o.Concurrency, newState, func(ctx context.Context, st S, i int) error {
		f, s := jobs[i].f, jobs[i].s
		select {
		case <-f.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if f.err != nil {
			return f.err
		}
		from := s.offset - f.offset
		if err := fn(st, s, f.data[from:from+s.size]); err != nil {
			failed.Store(true)
			return err
		}
		if f.left.Add(-1) == 0 {
			f.data = nil // a large read does not keep every request in memory
			decoded <- f
		}
		return nil
	})
}

// parallel runs fn(i) for i in [0, n) on at most workers goroutines, each with
// its own state from newState, and returns the first error. Once a call fails or
// ctx ends, no new ones start.
func parallel[S any](ctx context.Context, n, workers int, newState func() (S, error), fn func(ctx context.Context, state S, i int) error) error {
	workers = min(workers, n)
	if workers <= 1 {
		if n == 0 {
			return nil
		}
		st, err := newState()
		if err != nil {
			return err
		}
		for i := range n {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(ctx, st, i); err != nil {
				return err
			}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		next     atomic.Int64
		firstErr error
		once     sync.Once
		wg       sync.WaitGroup
	)
	fail := func(err error) {
		once.Do(func() {
			firstErr = err
			cancel()
		})
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := newState()
			if err != nil {
				fail(err)
				return
			}
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if err := fn(ctx, st, i); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}
