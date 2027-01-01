package copc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// DefaultPageEntries is how many entries a hierarchy page holds unless a writer asks
// for another number. A page of this size fits a small read over the network.
const DefaultPageEntries = 4096

// WriterOptions are the options of a Writer.
type WriterOptions struct {
	// VLRs follow the info record and the LASzip record. One of them must hold the
	// file's WKT, as formats 6 to 8 require.
	VLRs []las.VLR
	// EVLRs follow the hierarchy.
	EVLRs []las.VLR
	// PageEntries is the largest number of entries in a hierarchy page.
	// DefaultPageEntries if 0.
	PageEntries int
}

// Writer writes a COPC file. Each node goes out as one chunk as it arrives, in any
// order; Close writes the hierarchy and patches the start of the file.
type Writer struct {
	lz      *laz.Writer
	info    Info
	enc     *laz.Encoder
	opts    WriterOptions
	entries map[Key]Entry
	buf     []byte
	size    int
	closed  bool
}

// NewWriter starts a COPC file. The header's format must be 6, 7 or 8, its version
// 1.4, and it must carry the WKT bit; its counts and bounds are filled in. info gives
// the octree's cube and spacing: its hierarchy offsets and GPS times are filled in.
func NewWriter(out las.Output, h *las.Header, info Info, opts *WriterOptions) (*Writer, error) {
	var o WriterOptions
	if opts != nil {
		o = *opts
	}
	if o.PageEntries == 0 {
		o.PageEntries = DefaultPageEntries
	}
	if o.PageEntries < 9 {
		return nil, fmt.Errorf("copc: hierarchy pages of %d entries: a node and its children take 9", o.PageEntries)
	}
	if h.Format < 6 || h.Format > 8 {
		return nil, fmt.Errorf("copc: point format %d: COPC has 6, 7 and 8", h.Format)
	}
	if h.VersionMajor != 1 || h.VersionMinor != 4 {
		return nil, fmt.Errorf("copc: LAS %d.%d: COPC is LAS 1.4", h.VersionMajor, h.VersionMinor)
	}
	if h.GlobalEncoding&las.EncodingWKT == 0 {
		return nil, errors.New("copc: the header's global encoding must have the WKT bit")
	}
	if len(h.UserHeaderData) != 0 {
		return nil, errors.New("copc: user data in the header would move the info record from byte 375")
	}
	if las.WKT(o.VLRs) == "" {
		return nil, errors.New("copc: no WKT record among the VLRs")
	}
	if !(info.HalfSize > 0) || !(info.Spacing > 0) {
		return nil, fmt.Errorf("copc: an octree of half-size %v and spacing %v", info.HalfSize, info.Spacing)
	}
	extra := int(h.RecordLength) - las.MinRecordLength(h.Format)
	v, err := laz.NewVLR(h.Format, extra, laz.VariableChunkSize)
	if err != nil {
		return nil, err
	}
	vlrs := []las.VLR{
		{UserID: InfoUserID, RecordID: InfoRecordID, Description: "COPC info VLR", Data: make([]byte, InfoSize)},
		{UserID: laz.UserID, RecordID: laz.RecordID, Description: laz.DefaultVLRDescription},
	}
	vlrs = append(vlrs, o.VLRs...)
	lz, err := laz.NewWriter(out, h, vlrs, &laz.WriterOptions{VLR: v})
	if err != nil {
		return nil, err
	}
	enc, err := laz.NewEncoder(v)
	if err != nil {
		return nil, err
	}
	return &Writer{lz: lz, info: info, enc: enc, opts: o, entries: map[Key]Entry{}, size: int(h.RecordLength)}, nil
}

// WriteNode writes a node's records as one chunk. Each node may be written once. A
// node without points needs no call: Close adds what the hierarchy needs.
func (w *Writer) WriteNode(k Key, records []byte, n int) error {
	if n == 0 {
		return nil
	}
	if len(records) < n*w.size {
		return fmt.Errorf("copc: %d records of %d bytes in %d bytes", n, w.size, len(records))
	}
	var err error
	w.buf, err = w.enc.EncodeRecords(w.buf[:0], records, n)
	if err != nil {
		return err
	}
	inv := las.Inventory{Format: w.lz.Inventory().Format}
	inv.AddRecords(records, n, w.size)
	return w.WriteChunk(k, w.buf, &inv)
}

// WriteChunk writes a node some laz.Encoder encoded, with its inventory: that is how a
// program encodes nodes in parallel. The encoder must come from NewChunkEncoder.
func (w *Writer) WriteChunk(k Key, chunk []byte, inv *las.Inventory) error {
	if w.closed {
		return las.ErrClosed
	}
	if _, ok := w.entries[k]; ok {
		return fmt.Errorf("copc: node %d-%d-%d-%d was already written", k.Level, k.X, k.Y, k.Z)
	}
	if err := validKey(k); err != nil {
		return err
	}
	if inv.Count == 0 {
		return fmt.Errorf("copc: node %d-%d-%d-%d without points", k.Level, k.X, k.Y, k.Z)
	}
	if inv.Count > 1<<31-1 || len(chunk) > 1<<31-1 {
		return fmt.Errorf("copc: node %d-%d-%d-%d of %d points in %d bytes", k.Level, k.X, k.Y, k.Z, inv.Count, len(chunk))
	}
	offset := w.lz.Position()
	if err := w.lz.WriteChunk(chunk, inv); err != nil {
		return err
	}
	w.entries[k] = Entry{Key: k, Offset: uint64(offset), Size: int32(len(chunk)), PointCount: int32(inv.Count)}
	return nil
}

// NewChunkEncoder returns an encoder for chunks of a format with extra bytes, as
// WriteChunk takes them.
func NewChunkEncoder(format uint8, extra int) (*laz.Encoder, error) {
	v, err := laz.NewVLR(format, extra, laz.VariableChunkSize)
	if err != nil {
		return nil, err
	}
	return laz.NewEncoder(v)
}

func validKey(k Key) error {
	if k.Level < 0 || k.Level > 31 {
		return fmt.Errorf("copc: node at level %d", k.Level)
	}
	limit := int64(1) << k.Level
	if k.X < 0 || k.Y < 0 || k.Z < 0 || int64(k.X) >= limit || int64(k.Y) >= limit || int64(k.Z) >= limit {
		return fmt.Errorf("copc: node %d-%d-%d-%d is outside its level", k.Level, k.X, k.Y, k.Z)
	}
	return nil
}

// Parent returns the key of a node's parent.
func (k Key) Parent() Key {
	return Key{Level: k.Level - 1, X: k.X >> 1, Y: k.Y >> 1, Z: k.Z >> 1}
}

// Close writes the chunk table and the hierarchy, as an EVLR, then the other EVLRs,
// and patches the header and the info record. It does not close the output.
func (w *Writer) Close() error {
	if w.closed {
		return las.ErrClosed
	}
	w.closed = true
	end, err := w.lz.FinishPoints()
	if err != nil {
		return err
	}
	// The hierarchy needs every ancestor of a node, and at least the root.
	entries := map[Key]Entry{RootKey: {Key: RootKey}}
	for k, e := range w.entries {
		entries[k] = e
	}
	for k := range w.entries {
		for k.Level > 0 {
			k = k.Parent()
			if _, ok := entries[k]; ok {
				break
			}
			entries[k] = Entry{Key: k}
		}
	}
	data, rootSize := marshalHierarchy(entries, w.opts.PageEntries, uint64(end)+las.EVLRHeaderSize)
	inv := w.lz.Inventory()
	w.info.RootHierOffset = uint64(end) + las.EVLRHeaderSize
	w.info.RootHierSize = rootSize
	w.info.GPSTimeMin, w.info.GPSTimeMax = inv.GPSMin, inv.GPSMax
	if err := w.lz.UpdateVLR(InfoUserID, InfoRecordID, w.info.Marshal()); err != nil {
		return err
	}
	if err := w.lz.AddEVLR(las.VLR{UserID: InfoUserID, RecordID: HierarchyRecordID, Description: "COPC hierarchy", Data: data}); err != nil {
		return err
	}
	for _, v := range w.opts.EVLRs {
		if err := w.lz.AddEVLR(v); err != nil {
			return err
		}
	}
	return w.lz.Close()
}

// marshalHierarchy lays out hierarchy pages, the root page first, and returns their
// bytes and the root page's size. base is the file offset of the first byte.
func marshalHierarchy(entries map[Key]Entry, limit int, base uint64) ([]byte, uint64) {
	pages := cutPages(entries, limit)

	// Lay the pages out, and then fill them in: a link needs its page's place.
	where := map[Key][2]uint64{}
	offset := base
	for _, pg := range pages {
		size := uint64(len(pg.nodes)+len(pg.links)) * entrySize
		where[pg.nodes[0]] = [2]uint64{offset, size}
		offset += size
	}
	data := make([]byte, 0, offset-base)
	appendEntry := func(k Key, off uint64, size int32, count int32) {
		le := binary.LittleEndian
		data = le.AppendUint32(data, uint32(k.Level))
		data = le.AppendUint32(data, uint32(k.X))
		data = le.AppendUint32(data, uint32(k.Y))
		data = le.AppendUint32(data, uint32(k.Z))
		data = le.AppendUint64(data, off)
		data = le.AppendUint32(data, uint32(size))
		data = le.AppendUint32(data, uint32(count))
	}
	for _, pg := range pages {
		for _, k := range pg.nodes {
			e := entries[k]
			appendEntry(k, e.Offset, e.Size, e.PointCount)
		}
		for _, k := range pg.links {
			at := where[k]
			appendEntry(k, at[0], int32(at[1]), -1)
		}
	}
	return data, where[RootKey][1]
}

// hierarchyPage is a page of the hierarchy: the nodes in it, the one at its top first, and
// the nodes that it links to, each at the top of another page.
type hierarchyPage struct {
	nodes, links []Key
}

const (
	// overviewLevels is how many levels of an octree a picture of the whole file shows. With
	// about 140 points to the side of a node, four levels make a thousand.
	overviewLevels = 4
	// overviewWeight is how much a page that such a picture needs counts, next to one that
	// only a closer look at some place needs.
	overviewWeight = 16
)

// cutPages cuts the hierarchy into pages of at most limit entries, the root page first.
//
// Most programs make a request for each page they need, so few pages are good. The first way
// to cut makes the fewest. But in a large file these all begin near the root, and a picture of
// the whole file needs dozens of them. The second way keeps the levels of that picture in the
// root page, as untwine and PDAL do. It makes more pages below, of which a closer look needs
// a few. cutPages takes the way that costs less: mostly the first up to some 30,000 nodes,
// and the second in larger files.
func cutPages(entries map[Key]Entry, limit int) []hierarchyPage {
	keys := slices.SortedFunc(maps.Keys(entries), compareKeys)
	children := map[Key][]Key{}
	size := make(map[Key]int, len(keys)) // how many nodes there are from each one down
	for _, k := range keys {
		if k.Level > 0 {
			children[k.Parent()] = append(children[k.Parent()], k)
		}
	}
	for _, k := range slices.Backward(keys) {
		size[k]++
		if k.Level > 0 {
			size[k.Parent()] += size[k]
		}
	}
	var best []hierarchyPage
	least := math.MaxInt
	for _, levels := range []int32{0, overviewLevels} {
		pages := cutPagesKeeping(levels, children, size, limit)
		cost := 0
		for _, pg := range pages {
			if pg.nodes[0].Level < overviewLevels {
				cost += overviewWeight
			} else {
				cost++
			}
		}
		if cost < least {
			best, least = pages, cost
		}
	}
	return best
}

// cutPagesKeeping cuts the hierarchy into pages, the root page first. A page holds everything
// from its top node down if that fits. If not, it holds the nodes whose subtrees are too
// large for a page, and as many of the other subtrees as fit, the smallest first. Each of the
// rest gets a page of its own. So a page begins where a whole subtree does, and not wherever
// the page above happens to be full, which would leave a page for every few nodes. The root
// page also holds the nodes of the first levels, as far as there is room.
func cutPagesKeeping(levels int32, children map[Key][]Key, size map[Key]int, limit int) []hierarchyPage {
	var pages []hierarchyPage
	for tops := []Key{RootKey}; len(tops) > 0; tops = tops[1:] {
		top := tops[0]
		var pg hierarchyPage
		used := 1       // entries: the nodes in the page, and those next below them
		var whole []Key // the tops of subtrees to hold whole or not at all
		for next := []Key{top}; len(next) > 0; next = next[1:] {
			k := next[0]
			if size[top] > limit && k != top {
				hold := size[k] > limit || top == RootKey && k.Level < levels
				if !hold || used+len(children[k]) > limit {
					whole = append(whole, k)
					continue
				}
			}
			pg.nodes = append(pg.nodes, k)
			used += len(children[k])
			next = append(next, children[k]...)
		}
		fits := map[Key]bool{}
		for _, k := range slices.SortedStableFunc(slices.Values(whole), func(a, b Key) int { return size[a] - size[b] }) {
			if used += size[k] - 1; used > limit {
				break
			}
			fits[k] = true
		}
		for _, k := range whole {
			if !fits[k] {
				pg.links = append(pg.links, k)
				tops = append(tops, k)
				continue
			}
			for next := []Key{k}; len(next) > 0; next = next[1:] {
				pg.nodes = append(pg.nodes, next[0])
				next = append(next, children[next[0]]...)
			}
		}
		pages = append(pages, pg)
	}
	return pages
}

func compareKeys(a, b Key) int {
	for _, d := range [][2]int32{{a.Level, b.Level}, {a.X, b.X}, {a.Y, b.Y}, {a.Z, b.Z}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	return 0
}
