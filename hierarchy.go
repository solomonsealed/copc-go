package copc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// entrySize is the size of a hierarchy entry.
const entrySize = 32

// Key names a node of the octree: its level, and its position in that level's grid.
type Key struct {
	Level, X, Y, Z int32
}

// RootKey is the key of the octree's root.
var RootKey = Key{}

// Child returns the key of a child of k, for a child index from 0 to 7. Bit 0 of
// the index is x, bit 1 y and bit 2 z.
func (k Key) Child(i int) Key {
	return Key{
		Level: k.Level + 1,
		X:     k.X*2 + int32(i&1),
		Y:     k.Y*2 + int32(i>>1&1),
		Z:     k.Z*2 + int32(i>>2&1),
	}
}

// Entry is one entry of a hierarchy page.
type Entry struct {
	Key Key
	// Offset and Size locate the node's chunk, or a child hierarchy page if
	// PointCount is -1.
	Offset uint64
	Size   int32
	// PointCount is the number of points in the node, 0 for a node that has none,
	// or -1 for an entry that points to a child hierarchy page.
	PointCount int32
}

func parsePage(data []byte) (map[Key]Entry, error) {
	if len(data)%entrySize != 0 {
		return nil, fmt.Errorf("copc: hierarchy page of %d bytes, not a multiple of %d", len(data), entrySize)
	}
	page := make(map[Key]Entry, len(data)/entrySize)
	le := binary.LittleEndian
	for i := 0; i+entrySize <= len(data); i += entrySize {
		e := data[i:]
		entry := Entry{
			Key: Key{
				Level: int32(le.Uint32(e)),
				X:     int32(le.Uint32(e[4:])),
				Y:     int32(le.Uint32(e[8:])),
				Z:     int32(le.Uint32(e[12:])),
			},
			Offset:     le.Uint64(e[16:]),
			Size:       int32(le.Uint32(e[24:])),
			PointCount: int32(le.Uint32(e[28:])),
		}
		k := entry.Key
		if k.Level < 0 || k.Level > 31 {
			return nil, fmt.Errorf("copc: hierarchy entry at level %d", k.Level)
		}
		if limit := int64(1) << k.Level; int64(k.X) >= limit || int64(k.Y) >= limit || int64(k.Z) >= limit || k.X < 0 || k.Y < 0 || k.Z < 0 {
			return nil, fmt.Errorf("copc: hierarchy entry %d-%d-%d-%d is outside its level", k.Level, k.X, k.Y, k.Z)
		}
		if entry.PointCount < -1 || entry.Size < 0 {
			return nil, fmt.Errorf("copc: hierarchy entry %d-%d-%d-%d has %d points in %d bytes", k.Level, k.X, k.Y, k.Z, entry.PointCount, entry.Size)
		}
		page[k] = entry
	}
	return page, nil
}

// pageLoad is a hierarchy page, loaded or on its way. Its place in File.pages, and
// its bytes in File.pageBytes, are reserved before it is read, so that queries at
// the same time can't go past the limits between them, and one read serves them all.
type pageLoad struct {
	size int64
	done chan struct{} // closed once page or err is set
	page map[Key]Entry
	err  error
}

// page returns a hierarchy page, loading it the first time.
func (f *File) page(ctx context.Context, offset uint64, size int64) (map[Key]Entry, error) {
	if size > f.opts.MaxPageBytes {
		return nil, fmt.Errorf("copc: %s: hierarchy page of %d bytes, more than the limit of %d", f.src.key, size, f.opts.MaxPageBytes)
	}
	if offset > math.MaxInt64 {
		return nil, fmt.Errorf("copc: %s: hierarchy page at byte %d", f.src.key, offset)
	}
	for {
		f.pagesMu.Lock()
		l, ok := f.pages[offset]
		if !ok {
			break // with the lock held
		}
		f.pagesMu.Unlock()
		if l.size != size {
			return nil, fmt.Errorf("copc: %s: hierarchy page at byte %d of %d bytes, and of %d", f.src.key, offset, l.size, size)
		}
		select {
		case <-l.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if l.err == nil {
			return l.page, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A read that a caller gave up on may still work for this one.
		if !errors.Is(l.err, context.Canceled) && !errors.Is(l.err, context.DeadlineExceeded) {
			return nil, l.err
		}
	}
	if err := f.room(size); err != nil {
		f.pagesMu.Unlock()
		return nil, err
	}
	l := f.reserve(offset, size)
	f.pagesMu.Unlock()
	page, err := f.loadPage(ctx, offset, size)
	f.finish(offset, l, page, err)
	return page, err
}

// room returns an error if a limit leaves no room for another page. The caller holds
// pagesMu.
func (f *File) room(size int64) error {
	// Pages can overlap in a file, so its size says nothing about how much they hold.
	if len(f.pages) >= f.opts.MaxHierarchyPages {
		return fmt.Errorf("copc: %s: more than the limit of %d hierarchy pages", f.src.key, f.opts.MaxHierarchyPages)
	}
	if f.pageBytes+size > f.opts.MaxHierarchyBytes {
		return fmt.Errorf("copc: %s: more than the limit of %d bytes of hierarchy pages", f.src.key, f.opts.MaxHierarchyBytes)
	}
	return nil
}

// reserve takes the place of a page before it is read. The caller holds pagesMu.
func (f *File) reserve(offset uint64, size int64) *pageLoad {
	l := &pageLoad{size: size, done: make(chan struct{})}
	f.pages[offset] = l
	f.pageBytes += size
	return l
}

// finish hands a page, or the error in its place, to those that wait for it.
func (f *File) finish(offset uint64, l *pageLoad, page map[Key]Entry, err error) {
	l.page, l.err = page, err
	if err != nil {
		// A failure is not kept: it may be the network's, and gone on the next try.
		f.pagesMu.Lock()
		delete(f.pages, offset)
		f.pageBytes -= l.size
		f.pagesMu.Unlock()
	}
	close(l.done)
}

func (f *File) loadPage(ctx context.Context, offset uint64, size int64) (map[Key]Entry, error) {
	data, err := f.src.get(ctx, int64(offset), size)
	if err != nil {
		return nil, err
	}
	page, err := parsePage(data)
	if err != nil {
		return nil, fmt.Errorf("copc: %s: %w", f.src.key, err)
	}
	return page, nil
}

// pageGap is Options.MergeGap for hierarchy pages, unless that is less. A page takes a few
// KB, and those of a large file many MB together, so a query must not read all that lies
// between the few it needs. As much as this takes no longer than a page alone.
const pageGap = 16 << 10

// loadPages loads the pages that links point to with as few requests as pageGap allows, and
// these at once. It leaves out those that are loaded or on their way, and what follows a
// link that page would refuse. It reports whether all it read is well. If not, page is left
// to try again, one page at a time, and to say what is wrong.
func (f *File) loadPages(ctx context.Context, links []Entry) bool {
	var spans []span
	var loads []*pageLoad
	f.pagesMu.Lock()
	for _, e := range links {
		size := int64(e.Size)
		if _, ok := f.pages[e.Offset]; ok {
			continue
		}
		if size > f.opts.MaxPageBytes || e.Offset > uint64(math.MaxInt64-size) || f.room(size) != nil {
			break
		}
		spans = append(spans, span{offset: int64(e.Offset), size: size, index: len(loads)})
		loads = append(loads, f.reserve(e.Offset, size))
	}
	f.pagesMu.Unlock()
	o := f.opts
	o.MergeGap = min(o.MergeGap, pageGap)
	err := readSpans(ctx, f.src, spans, &o, func() (struct{}, error) { return struct{}{}, nil }, func(_ struct{}, s span, data []byte) error {
		page, err := parsePage(data)
		if err != nil {
			return err
		}
		f.finish(uint64(s.offset), loads[s.index], page, nil)
		return nil
	})
	if err == nil {
		return true
	}
	for _, s := range spans {
		select {
		case <-loads[s.index].done:
		default:
			f.finish(uint64(s.offset), loads[s.index], nil, context.Canceled) // for others to try again
		}
	}
	return false
}

// loaded returns the page that a link points to, or nil if it is not loaded. known says
// whether it is loaded or on its way.
func (f *File) loaded(link Entry) (page map[Key]Entry, known bool) {
	f.pagesMu.Lock()
	l, known := f.pages[link.Offset]
	f.pagesMu.Unlock()
	if !known {
		return nil, false
	}
	select {
	case <-l.done:
		return l.page, true
	default:
		return nil, true
	}
}

// walk goes through the hierarchy below an entry, and calls fn for each entry that holds
// data or is empty. keep prunes: a key it refuses is not visited, nor is anything below it.
//
// When it gets to a page that is not loaded, it looks ahead for the others that it will
// need, as far as the loaded ones show them, and loads them together: so it waits for the
// network once for each level of pages, and not once for each page.
func (f *File) walk(ctx context.Context, page map[Key]Entry, e Entry, keep func(Key) bool, fn func(Entry) error) error {
	together := true
	return f.visit(ctx, page, e, keep, func(link Entry) (map[Key]Entry, error) {
		if _, known := f.loaded(link); together && !known {
			var links []Entry
			// Whatever is wrong here is so for the walk too, which gets to it later.
			f.visit(ctx, page, e, keep, func(link Entry) (map[Key]Entry, error) {
				child, known := f.loaded(link)
				if !known {
					links = append(links, link)
				}
				return child, nil
			}, func(Entry) error { return nil })
			if len(links) > 1 {
				together = f.loadPages(ctx, links)
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		return f.page(ctx, link.Offset, int64(link.Size))
	}, fn)
}

// visit is walk with follow to get the page that a link points to. Where that is nil, it
// goes on without the page.
func (f *File) visit(ctx context.Context, page map[Key]Entry, e Entry, keep func(Key) bool, follow func(link Entry) (map[Key]Entry, error), fn func(Entry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.PointCount < 0 {
		child, err := follow(e)
		if err != nil || child == nil {
			return err
		}
		root, ok := child[e.Key]
		if !ok {
			return fmt.Errorf("copc: %s: hierarchy page of %d-%d-%d-%d has no entry for it", f.src.key, e.Key.Level, e.Key.X, e.Key.Y, e.Key.Z)
		}
		if root.PointCount < 0 {
			return fmt.Errorf("copc: %s: hierarchy page of %d-%d-%d-%d points to another for the same node", f.src.key, e.Key.Level, e.Key.X, e.Key.Y, e.Key.Z)
		}
		return f.visit(ctx, child, root, keep, follow, fn)
	}
	if err := fn(e); err != nil {
		return err
	}
	if e.Key.Level >= 31 {
		return nil
	}
	for i := range 8 {
		k := e.Key.Child(i)
		if !keep(k) {
			continue
		}
		if c, ok := page[k]; ok {
			if err := f.visit(ctx, page, c, keep, follow, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// Walk calls fn for every entry of the hierarchy that holds a node, loading all
// its pages, many at a time.
func (f *File) Walk(ctx context.Context, fn func(Entry) error) error {
	root, entry, err := f.rootEntry(ctx)
	if err != nil {
		return err
	}
	return f.walk(ctx, root, entry, func(Key) bool { return true }, fn)
}

// rootEntry returns the root page and its entry for the root node.
func (f *File) rootEntry(ctx context.Context) (map[Key]Entry, Entry, error) {
	root, err := f.page(ctx, f.info.RootHierOffset, int64(f.info.RootHierSize))
	if err != nil {
		return nil, Entry{}, err
	}
	entry, ok := root[RootKey]
	if !ok {
		return nil, Entry{}, fmt.Errorf("copc: %s: the root hierarchy page has no root entry", f.src.key)
	}
	return root, entry, nil
}
