package codec

import (
	"encoding/binary"
	"fmt"
	"io"
)

// blockPoints is how many points one layer decodes before the next takes over: few
// enough that a block's records and what the layers tell each other stay in the
// fastest cache, and enough that each layer's models are fetched into it only once.
const blockPoints = 512

// A layeredReader decodes chunks of point formats 6 to 10, items of versions 2 to 4.
// The layers of a chunk are streams of their own. All of them need the first, which
// says what kind of point each one is, and none needs any other. So it decodes one
// layer at a time for a block of points, straight into their records.
//
// A point's scanner channel selects its context: one of four sets of models and last
// values. A context starts from the last values of the one before it.
type layeredReader struct {
	size   int // of a record
	blocks []*block
	layers []itemLayer // in the order of their sizes
}

// An itemLayer is a layer and where it belongs.
type itemLayer struct {
	layer
	b         *block
	base      int // where the POINT14 item of its block begins, for its layers, else 0
	requested bool
	size      uint32 // in the chunk
}

// A block holds what the first layer of a POINT14 item says about up to blockPoints
// points. The point formats have one such item, but a LASzip record can list more, and
// LASzip then reads each with layers of its own.
type block struct {
	base    int // where the item begins in a record
	n       int
	channel [blockPoints]uint8 // the context
	item    [blockPoints]uint8 // the context of the items after POINT14
	kind    [blockPoints]uint8 // see kindGPS
	z       [blockPoints]uint8 // the context of Z, and the level of the return << 5
}

// The bits of a point's kind.
const (
	kindGPS    = 1 << iota // its GPS time differs from the last of its channel
	kindLast               // it is the last return
	kindFirst              // it is the first return
	kindAngle              // its scan angle differs
	kindSource             // its point source differs
)

// A layer decodes part of the records of a block.
type layer interface {
	// start begins a chunk, whose first point, in context, is first. No data means
	// that no point of the chunk differs from the first, or that nobody asked.
	start(data []byte, first []byte, context uint8)
	// read decodes the block into its records, which start at dst.
	read(dst []byte, size int, b *block) error
}

func newLayeredReader(lz *LASzip, selective uint32) (*layeredReader, error) {
	r := &layeredReader{}
	var b *block // of the last POINT14 item
	for i := range lz.Items {
		it := &lz.Items[i]
		at := r.size
		v4 := itemTracker{v4: it.Version == 4}
		if v := it.Version; v < 2 || v > 4 || v == 2 && it.Type == LASITEM_WAVEPACKET14 {
			return nil, fmt.Errorf("codec: item %d: item type %d, version %d is not supported", i, it.Type, v)
		}
		base := 0
		add := func(l layer, mask uint32) {
			r.layers = append(r.layers, itemLayer{layer: l, b: b, base: base, requested: selective&mask != 0})
		}
		switch it.Type {
		case LASITEM_POINT14:
			first := &pointLayer{v4: v4.v4, before: b}
			base, b = at, &block{base: at}
			r.blocks = append(r.blocks, b)
			add(first, 0)
			r.layers[len(r.layers)-1].requested = true // the others need it
			add(&zLayer{}, LASZIP_DECOMPRESS_SELECTIVE_Z)
			add(&byteLayer{at: 16, symbols: 256, context: func(last, kind uint8) uint8 {
				c := last & 0x1f << 1
				if kind&(kindFirst|kindLast) == kindFirst|kindLast {
					c++
				}
				return c
			}}, LASZIP_DECOMPRESS_SELECTIVE_CLASSIFICATION)
			add(&byteLayer{at: 15, symbols: 64, context: func(last, _ uint8) uint8 { return last & 63 }}, LASZIP_DECOMPRESS_SELECTIVE_FLAGS)
			add(&intensityLayer{}, LASZIP_DECOMPRESS_SELECTIVE_INTENSITY)
			add(&shortLayer{at: 18, change: kindAngle, signed: true, contexts: 2}, LASZIP_DECOMPRESS_SELECTIVE_SCAN_ANGLE)
			add(&byteLayer{at: 17, symbols: 256, context: func(last, _ uint8) uint8 { return last / 4 }}, LASZIP_DECOMPRESS_SELECTIVE_USER_DATA)
			add(&shortLayer{at: 20, change: kindSource, contexts: 1}, LASZIP_DECOMPRESS_SELECTIVE_POINT_SOURCE)
			add(&gpsLayer{}, LASZIP_DECOMPRESS_SELECTIVE_GPS_TIME)
		case LASITEM_RGB14:
			add(&rgbLayer{at: at, itemTracker: v4}, LASZIP_DECOMPRESS_SELECTIVE_RGB)
		case LASITEM_RGBNIR14:
			add(&rgbLayer{at: at, itemTracker: v4}, LASZIP_DECOMPRESS_SELECTIVE_RGB)
			add(&nirLayer{at: at + 6, itemTracker: v4}, LASZIP_DECOMPRESS_SELECTIVE_NIR)
		case LASITEM_WAVEPACKET14:
			add(&waveLayer{at: at, itemTracker: v4}, LASZIP_DECOMPRESS_SELECTIVE_WAVEPACKET)
		case LASITEM_BYTE14:
			for k := range int(it.Size) {
				mask := uint32(LASZIP_DECOMPRESS_SELECTIVE_EXTRA_BYTES)
				if k < 16 {
					mask = LASZIP_DECOMPRESS_SELECTIVE_BYTE0 << k
				}
				add(&extraLayer{at: at + k, itemTracker: v4}, mask)
			}
		}
		r.size += int(it.Size)
	}
	return r, nil
}

// begin starts a chunk: its first point goes to dst as it is, and its layers find
// their bytes. It returns the bytes the chunk takes.
func (r *layeredReader) begin(dst, chunk []byte) (int, error) {
	pos := r.size + 4 // the first point, and the count of points, which LASzip does not use
	if len(chunk) < pos+4*len(r.layers) {
		return 0, io.ErrUnexpectedEOF
	}
	first := dst[:r.size]
	copy(first, chunk)
	for i := range r.layers {
		r.layers[i].size = binary.LittleEndian.Uint32(chunk[pos:])
		pos += 4
	}
	for i := range r.layers {
		l := &r.layers[i]
		size := int64(l.size)
		if size > int64(len(chunk)-pos) {
			return 0, io.ErrUnexpectedEOF
		}
		var data []byte
		if l.requested {
			data = chunk[pos : pos+int(size) : pos+int(size)]
		}
		l.start(data, first[l.base:], first[l.b.base+15]>>4&3)
		pos += int(size)
	}
	return pos, nil
}

// next decodes the next n points into dst.
func (r *layeredReader) next(dst []byte, n int) error {
	for n > 0 {
		k := min(n, blockPoints)
		for _, b := range r.blocks {
			b.n = k
		}
		for i := range r.layers {
			l := &r.layers[i]
			if err := l.read(dst[l.base:], r.size, l.b); err != nil {
				return err
			}
		}
		dst = dst[k*r.size:]
		n -= k
	}
	return nil
}

// A pointLayer is the first layer: the scanner channel, the returns, X and Y, and
// which of the other values change.
type pointLayer struct {
	v4       bool
	before   *block // of the POINT14 item before this one, if any
	d        layerDecoder
	current  uint8
	contexts [4]pointContext
}

type pointContext struct {
	used         bool
	gpsChanged   bool
	returns      uint8 // the return number, and the number of returns << 4
	x, y         int32
	changed      [8]symbolModel
	channel      symbolModel
	count        [16]*symbolModel
	number       [16]*symbolModel
	sameTime     symbolModel
	dx, dy       intDecoder
	xDiff, yDiff [12]StreamingMedian5
}

func (l *pointLayer) enter(context uint8) *pointContext {
	c := &l.contexts[context]
	if !c.used {
		last := &l.contexts[l.current]
		c.used, c.gpsChanged = true, false
		c.returns, c.x, c.y = last.returns, last.x, last.y
		for i := range c.changed {
			c.changed[i].init(128)
		}
		c.channel.init(3)
		c.sameTime.init(13)
		for i := range c.count {
			resetModel(c.count[i])
			resetModel(c.number[i])
		}
		c.dx.init(32, 2)
		c.dy.init(32, 22)
		for i := range c.xDiff {
			c.xDiff[i].Init()
			c.yDiff[i].Init()
		}
	}
	l.current = context
	return c
}

// resetModel gives a model that is made when it is first used its initial state.
func resetModel(m *symbolModel) {
	if m != nil {
		m.init(uint32(len(m.intervals) - 1))
	}
}

// lazyModel returns the model at p, making it the first time.
func lazyModel(p **symbolModel, symbols uint32) *symbolModel {
	if *p == nil {
		*p = &symbolModel{}
		(*p).init(symbols)
	}
	return *p
}

func (l *pointLayer) start(data []byte, first []byte, context uint8) {
	l.d.init(data)
	for i := range l.contexts {
		l.contexts[i].used = false
	}
	c := &l.contexts[context]
	l.current = context
	c.returns = first[14]
	c.x = int32(binary.LittleEndian.Uint32(first))
	c.y = int32(binary.LittleEndian.Uint32(first[4:]))
	l.enter(context)
}

func (l *pointLayer) read(dst []byte, size int, b *block) error {
	d := &l.d
	c := &l.contexts[l.current]
	for i := range b.n {
		r, n := uint32(c.returns&15), uint32(c.returns>>4)
		// The kind of the last point: first, last, and with another GPS time.
		k := uint32(0)
		if r == 1 {
			k = 1
		}
		if r >= n {
			k |= 2
		}
		if c.gpsChanged {
			k |= 4
		}
		changed := d.symbol(&c.changed[k])
		item := uint8(0)
		if l.before != nil {
			item = l.before.item[i]
		}
		if changed&(1<<6) != 0 {
			context := uint8(uint32(l.current)+d.symbol(&c.channel)+1) & 3
			c = l.enter(context)
			r, n = uint32(c.returns&15), uint32(c.returns>>4)
			// Version 3 tells the other items the channel only where it changes.
			item = context
		}
		if l.v4 {
			item = l.current
		}
		b.channel[i], b.item[i] = l.current, item

		c.gpsChanged = changed&(1<<4) != 0
		gps := uint32(changed >> 4 & 1)
		if changed&(1<<2) != 0 {
			n = d.symbol(lazyModel(&c.count[n], 16)) & 15
		}
		switch changed & 3 {
		case 1:
			r = (r + 1) & 15
		case 2:
			r = (r + 15) & 15
		case 3:
			if gps != 0 {
				r = d.symbol(lazyModel(&c.number[r], 16)) & 15
			} else {
				r = (r + d.symbol(&c.sameTime) + 2) & 15
			}
		}
		c.returns = uint8(r | n<<4)

		m := uint32(NumberReturnMap6ctx[n&15][r&15])<<1 | gps
		single := uint32(0)
		if n == 1 {
			single = 1
		}
		med := &c.xDiff[m]
		diff := c.dx.decode(d, med.Get(), single)
		med.Add(diff)
		c.x += diff
		kx := c.dx.k
		med = &c.yDiff[m]
		diff = c.dy.decode(d, med.Get(), single+min(kx&^1, 20))
		med.Add(diff)
		c.y += diff

		kind := uint8(gps)
		if r == 1 {
			kind |= kindFirst
		}
		if r >= n {
			kind |= kindLast
		}
		kind |= uint8(changed>>3&1)*kindAngle | uint8(changed>>5&1)*kindSource
		b.kind[i] = kind
		b.z[i] = uint8(single+min((kx+c.dy.k)/2&^1, 18)) | NumberReturnLevel8ctx[n&15][r&15]<<5

		rec := dst[i*size:]
		_ = rec[29]
		binary.LittleEndian.PutUint32(rec, uint32(c.x))
		binary.LittleEndian.PutUint32(rec[4:], uint32(c.y))
		rec[14] = c.returns
		rec[15] = l.current << 4
	}
	return d.err
}

// A contextTracker follows the context of a layer's points.
type contextTracker struct {
	current uint8
	used    [4]bool
}

func (t *contextTracker) begin(context uint8) {
	t.current = context
	t.used = [4]bool{}
	t.used[context] = true
}

// A zLayer decodes Z.
type zLayer struct {
	contextTracker
	d        layerDecoder
	fixed    int32 // Z, if no point changes it
	last     [4]int32
	contexts [4]struct {
		ic    intDecoder
		level [8]int32
	}
}

func (l *zLayer) enter(context uint8, z int32) {
	c := &l.contexts[context]
	c.ic.init(32, 20)
	for i := range c.level {
		c.level[i] = z
	}
	l.last[context] = z
}

func (l *zLayer) start(data []byte, first []byte, context uint8) {
	l.fixed = int32(binary.LittleEndian.Uint32(first[8:]))
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.enter(context, l.fixed)
	}
}

func (l *zLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			binary.LittleEndian.PutUint32(dst[i*size+8:], uint32(l.fixed))
		}
		return nil
	}
	c := &l.contexts[l.current]
	for i := range b.n {
		if ch := b.channel[i] & 3; ch != l.current {
			if !l.used[ch] {
				l.used[ch] = true
				l.enter(ch, l.last[l.current])
			}
			l.current = ch
			c = &l.contexts[ch]
		}
		level := &c.level[b.z[i]>>5]
		*level = c.ic.decode(&l.d, *level, uint32(b.z[i]&31))
		l.last[l.current] = *level
		binary.LittleEndian.PutUint32(dst[i*size+8:], uint32(*level))
	}
	return l.d.err
}

// A byteLayer decodes the classification, the flags or the user data, which have a
// model for each last value.
type byteLayer struct {
	contextTracker
	at      int // in the record
	symbols uint32
	context func(last, kind uint8) uint8
	d       layerDecoder
	fixed   uint8
	last    [4]uint8
	models  [4][64]*symbolModel
}

func (l *byteLayer) flags() bool { return l.at == 15 }

func (l *byteLayer) start(data []byte, first []byte, context uint8) {
	l.fixed = first[l.at]
	if l.flags() { // the edge of flight line, the scan direction, and four flags
		l.fixed = l.fixed&15 | l.fixed>>6<<4
	}
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.last[context] = l.fixed
		for _, m := range &l.models[context] {
			resetModel(m)
		}
	}
}

func (l *byteLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		v := l.fixed
		if l.flags() {
			v = v&15 | v>>4<<6
			for i := range b.n {
				dst[i*size+15] |= v
			}
			return nil
		}
		for i := range b.n {
			dst[i*size+l.at] = v
		}
		return nil
	}
	flags := l.flags()
	last := l.last[l.current&3]
	models := &l.models[l.current&3]
	for i := range b.n {
		if ch := b.channel[i] & 3; ch != l.current {
			l.last[l.current&3] = last
			if !l.used[ch] {
				l.used[ch] = true
				l.last[ch] = last
				for _, m := range &l.models[ch] {
					resetModel(m)
				}
			}
			l.current = ch
			last = l.last[ch]
			models = &l.models[ch]
		}
		m := models[l.context(last, b.kind[i])&63]
		if m == nil {
			m = lazyModel(&models[l.context(last, b.kind[i])&63], l.symbols)
		}
		last = uint8(l.d.symbol(m))
		if flags {
			dst[i*size+15] |= last&15 | last>>4<<6
		} else {
			dst[i*size+l.at] = last
		}
	}
	l.last[l.current&3] = last
	return l.d.err
}

// An intensityLayer decodes intensities, each from the last of the same kind of return.
type intensityLayer struct {
	contextTracker
	d        layerDecoder
	fixed    uint16
	last     [4]uint16
	contexts [4]struct {
		ic   intDecoder
		kind [8]uint16
	}
}

func (l *intensityLayer) enter(context uint8, v uint16) {
	c := &l.contexts[context]
	c.ic.init(16, 4)
	for i := range c.kind {
		c.kind[i] = v
	}
	l.last[context] = v
}

func (l *intensityLayer) start(data []byte, first []byte, context uint8) {
	l.fixed = binary.LittleEndian.Uint16(first[12:])
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.enter(context, l.fixed)
	}
}

func (l *intensityLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			binary.LittleEndian.PutUint16(dst[i*size+12:], l.fixed)
		}
		return nil
	}
	c := &l.contexts[l.current]
	for i := range b.n {
		if ch := b.channel[i] & 3; ch != l.current {
			if !l.used[ch] {
				l.used[ch] = true
				l.enter(ch, l.last[l.current])
			}
			l.current = ch
			c = &l.contexts[ch]
		}
		kind := b.kind[i] & 7
		v := uint16(c.ic.decode(&l.d, int32(c.kind[kind]), uint32(kind>>1)))
		c.kind[kind] = v
		l.last[l.current] = v
		binary.LittleEndian.PutUint16(dst[i*size+12:], v)
	}
	return l.d.err
}

// A shortLayer decodes scan angles or point source IDs, where the first layer says
// that they change.
type shortLayer struct {
	contextTracker
	at       int // in the record
	change   uint8
	signed   bool
	contexts int
	d        layerDecoder
	fixed    uint16
	last     [4]uint16
	ic       [4]intDecoder
}

func (l *shortLayer) start(data []byte, first []byte, context uint8) {
	l.fixed = binary.LittleEndian.Uint16(first[l.at:])
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.ic[context].init(16, l.contexts)
		l.last[context] = l.fixed
	}
}

func (l *shortLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			binary.LittleEndian.PutUint16(dst[i*size+l.at:], l.fixed)
		}
		return nil
	}
	for i := range b.n {
		if ch := b.channel[i] & 3; ch != l.current {
			if !l.used[ch] {
				l.used[ch] = true
				l.ic[ch].init(16, l.contexts)
				l.last[ch] = l.last[l.current]
			}
			l.current = ch
		}
		v := l.last[l.current]
		if b.kind[i]&l.change != 0 {
			prediction := int32(v)
			context := uint32(0)
			if l.signed {
				prediction = int32(int16(v))
				context = uint32(b.kind[i] & kindGPS)
			}
			v = uint16(l.ic[l.current].decode(&l.d, prediction, context))
			l.last[l.current] = v
		}
		binary.LittleEndian.PutUint16(dst[i*size+l.at:], v)
	}
	return l.d.err
}

// A gpsLayer decodes GPS times, where the first layer says that they change.
type gpsLayer struct {
	contextTracker
	d        layerDecoder
	fixed    uint64
	contexts [4]gpsContext
}

type gpsContext struct {
	last, next uint32
	time       [4]uint64
	diff       [4]int32
	extreme    [4]int32
	multi      symbolModel
	zero       symbolModel
	ic         intDecoder
}

func (l *gpsLayer) enter(context uint8, time uint64) {
	c := &l.contexts[context]
	c.last, c.next = 0, 0
	c.time = [4]uint64{time}
	c.diff = [4]int32{}
	c.extreme = [4]int32{}
	c.multi.init(gpstimeMultiTotalV3)
	c.zero.init(5)
	c.ic.init(32, 9)
}

func (l *gpsLayer) start(data []byte, first []byte, context uint8) {
	l.fixed = binary.LittleEndian.Uint64(first[22:])
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.enter(context, l.fixed)
	}
}

func (l *gpsLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			binary.LittleEndian.PutUint64(dst[i*size+22:], l.fixed)
		}
		return nil
	}
	c := &l.contexts[l.current]
	for i := range b.n {
		if ch := b.channel[i] & 3; ch != l.current {
			time := c.time[c.last&3]
			c = &l.contexts[ch]
			if !l.used[ch] {
				l.used[ch] = true
				l.enter(ch, time)
			}
			l.current = ch
		}
		if b.kind[i]&kindGPS != 0 {
			c.read(&l.d)
		}
		binary.LittleEndian.PutUint64(dst[i*size+22:], c.time[c.last&3])
	}
	return l.d.err
}

// read decodes one GPS time.
func (c *gpsContext) read(d *layerDecoder) {
	for range maxGPSTimeSwitches + 1 {
		last := c.last & 3
		diff := c.diff[last]
		var multi uint32
		if diff == 0 {
			multi = d.symbol(&c.zero)
			if multi == 0 { // the difference takes 32 bits
				diff = c.ic.decode(d, 0, 0)
				c.diff[last] = diff
				c.time[last] += uint64(int64(diff))
				c.extreme[last] = 0
				return
			}
			multi--
		} else {
			multi = d.symbol(&c.multi)
			if multi < gpstimeMultiCodeFullV3 {
				c.time[last] += uint64(int64(c.step(d, last, int32(multi), diff)))
				return
			}
			multi -= gpstimeMultiCodeFullV3
		}
		if multi == 0 {
			c.newSequence(d, last)
			return
		}
		c.last = (last + multi) & 3 // another sequence, and once more
	}
	d.fail(errGPSTimeSwitches)
}

// newSequence starts a new sequence, for a time too far from the last of each.
func (c *gpsContext) newSequence(d *layerDecoder, last uint32) {
	c.next = (c.next + 1) & 3
	high := c.ic.decode(d, int32(c.time[last&3]>>32), 8)
	c.time[c.next&3] = uint64(high)<<32 | uint64(d.raw(32))
	c.last = c.next
	c.diff[c.last&3] = 0
	c.extreme[c.last&3] = 0
}

// step decodes a difference from a multiple of the last one.
func (c *gpsContext) step(d *layerDecoder, last uint32, multi, diff int32) int32 {
	var step int32
	switch {
	case multi == 1:
		c.extreme[last&3] = 0
		return c.ic.decode(d, diff, 1)
	case multi == 0:
		step = c.ic.decode(d, 0, 7)
	case multi < 10:
		return c.ic.decode(d, multi*diff, 2)
	case multi < gpstimeMulti2:
		return c.ic.decode(d, multi*diff, 3)
	case multi == gpstimeMulti2:
		step = c.ic.decode(d, gpstimeMulti2*diff, 4)
	case multi < gpstimeMulti2-gpstimeMultiMinus2:
		return c.ic.decode(d, (gpstimeMulti2-multi)*diff, 5)
	default:
		step = c.ic.decode(d, gpstimeMultiMinus2*diff, 6)
	}
	c.extreme[last&3]++
	if c.extreme[last&3] > 3 {
		c.diff[last&3] = step
		c.extreme[last&3] = 0
	}
	return step
}

// An itemTracker follows the context of an item after POINT14.
type itemTracker struct {
	contextTracker
	v4 bool
}

// enter goes to a point's context. It returns the context whose last value predicts
// the point's and is replaced by it, and whether the new context has to start from it.
func (t *itemTracker) enter(context uint8) (last uint8, start bool) {
	last = t.current
	t.current = context
	if !t.used[context&3] {
		t.used[context&3] = true
		return last, true
	}
	if t.v4 {
		return context, false
	}
	// Version 3 goes on from the last value of the context it leaves.
	return last, false
}

// rgbModels decode one colour from the last.
type rgbModels struct {
	used symbolModel
	diff [6]symbolModel
}

func (m *rgbModels) init() {
	m.used.init(128)
	for i := range m.diff {
		m.diff[i].init(256)
	}
}

// read replaces last by the next colour, and writes it to rec.
func (m *rgbModels) read(d *layerDecoder, last *[3]uint16, rec []byte) {
	used := d.symbol(&m.used)
	red, green, blue := uint32(last[0]), uint32(last[1]), uint32(last[2])
	if used&(1<<0) != 0 {
		red = red&0xff00 | (red+d.symbol(&m.diff[0]))&0xff
	}
	if used&(1<<1) != 0 {
		red = red&0xff | (red>>8+d.symbol(&m.diff[1]))&0xff<<8
	}
	if used&(1<<6) != 0 {
		diff := int32(red&0xff) - int32(last[0]&0xff)
		if used&(1<<2) != 0 {
			v := uint32(u8Clamp(diff+int32(last[1]&0xff))) + d.symbol(&m.diff[2])
			green = green&0xff00 | v&0xff
		}
		if used&(1<<4) != 0 {
			diff = (diff + int32(green&0xff) - int32(last[1]&0xff)) / 2
			v := uint32(u8Clamp(diff+int32(last[2]&0xff))) + d.symbol(&m.diff[4])
			blue = blue&0xff00 | v&0xff
		}
		diff = int32(red>>8) - int32(last[0]>>8)
		if used&(1<<3) != 0 {
			v := uint32(u8Clamp(diff+int32(last[1]>>8))) + d.symbol(&m.diff[3])
			green = green&0xff | v&0xff<<8
		}
		if used&(1<<5) != 0 {
			diff = (diff + int32(green>>8) - int32(last[1]>>8)) / 2
			v := uint32(u8Clamp(diff+int32(last[2]>>8))) + d.symbol(&m.diff[5])
			blue = blue&0xff | v&0xff<<8
		}
	} else {
		green, blue = red, red
	}
	*last = [3]uint16{uint16(red), uint16(green), uint16(blue)}
	_ = rec[5]
	binary.LittleEndian.PutUint16(rec, uint16(red))
	binary.LittleEndian.PutUint16(rec[2:], uint16(green))
	binary.LittleEndian.PutUint16(rec[4:], uint16(blue))
}

// An rgbLayer decodes red, green and blue.
type rgbLayer struct {
	itemTracker
	at     int
	d      layerDecoder
	fixed  [6]byte
	last   [4][3]uint16
	models [4]rgbModels
}

func (l *rgbLayer) start(data []byte, first []byte, context uint8) {
	copy(l.fixed[:], first[l.at:])
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.models[context].init()
		for i := range 3 {
			l.last[context][i] = binary.LittleEndian.Uint16(first[l.at+2*i:])
		}
	}
}

func (l *rgbLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			copy(dst[i*size+l.at:][:6], l.fixed[:])
		}
		return nil
	}
	m := &l.models[l.current&3]
	for i := range b.n {
		at := &l.last[l.current&3]
		if ch := b.item[i] & 3; ch != l.current {
			from, start := l.enter(ch)
			if start {
				l.models[ch].init()
				l.last[ch] = l.last[from&3]
				from = ch
			}
			at = &l.last[from&3]
			m = &l.models[ch]
		}
		m.read(&l.d, at, dst[i*size+l.at:])
	}
	return l.d.err
}

// A nirLayer decodes near infrared.
type nirLayer struct {
	itemTracker
	at     int
	d      layerDecoder
	fixed  uint16
	last   [4]uint16
	models [4]struct {
		used symbolModel
		diff [2]symbolModel
	}
}

func (l *nirLayer) enterModels(context uint8) {
	m := &l.models[context&3]
	m.used.init(4)
	m.diff[0].init(256)
	m.diff[1].init(256)
}

func (l *nirLayer) start(data []byte, first []byte, context uint8) {
	l.fixed = binary.LittleEndian.Uint16(first[l.at:])
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.enterModels(context)
		l.last[context] = l.fixed
	}
}

func (l *nirLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			binary.LittleEndian.PutUint16(dst[i*size+l.at:], l.fixed)
		}
		return nil
	}
	d := &l.d
	m := &l.models[l.current&3]
	for i := range b.n {
		at := &l.last[l.current&3]
		if ch := b.item[i] & 3; ch != l.current {
			from, start := l.enter(ch)
			if start {
				l.enterModels(ch)
				l.last[ch] = l.last[from&3]
				from = ch
			}
			at = &l.last[from&3]
			m = &l.models[ch]
		}
		v := uint32(*at)
		used := d.symbol(&m.used)
		if used&1 != 0 {
			v = v&0xff00 | (v+d.symbol(&m.diff[0]))&0xff
		}
		if used&2 != 0 {
			v = v&0xff | (v>>8+d.symbol(&m.diff[1]))&0xff<<8
		}
		*at = uint16(v)
		binary.LittleEndian.PutUint16(dst[i*size+l.at:], uint16(v))
	}
	return d.err
}

// An extraLayer decodes one of the extra bytes.
type extraLayer struct {
	itemTracker
	at     int
	d      layerDecoder
	fixed  uint8
	last   [4]uint8
	models [4]symbolModel
}

func (l *extraLayer) start(data []byte, first []byte, context uint8) {
	l.fixed = first[l.at]
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.models[context].init(256)
		l.last[context] = l.fixed
	}
}

func (l *extraLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			dst[i*size+l.at] = l.fixed
		}
		return nil
	}
	d := &l.d
	m := &l.models[l.current&3]
	for i := range b.n {
		at := &l.last[l.current&3]
		if ch := b.item[i] & 3; ch != l.current {
			from, start := l.enter(ch)
			if start {
				l.models[ch].init(256)
				l.last[ch] = l.last[from&3]
				from = ch
			}
			at = &l.last[from&3]
			m = &l.models[ch]
		}
		v := *at + uint8(d.symbol(m))
		*at = v
		dst[i*size+l.at] = v
	}
	return d.err
}

// waveModels decode one wave packet from the last.
type waveModels struct {
	index      symbolModel
	offset     [4]symbolModel
	offsetDiff intDecoder
	size       intDecoder
	location   intDecoder
	xyz        intDecoder
	lastDiff   int32
	lastOffset uint32
}

func (m *waveModels) init() {
	m.index.init(256)
	for i := range m.offset {
		m.offset[i].init(4)
	}
	m.offsetDiff.init(32, 1)
	m.size.init(32, 1)
	m.location.init(32, 1)
	m.xyz.init(32, 3)
	m.lastDiff, m.lastOffset = 0, 0
}

// read replaces last by the next wave packet.
func (m *waveModels) read(d *layerDecoder, last *[29]byte) {
	le := binary.LittleEndian
	last[0] = uint8(d.symbol(&m.index))
	offset, length := le.Uint64(last[1:]), le.Uint32(last[9:])
	m.lastOffset = d.symbol(&m.offset[m.lastOffset&3])
	switch m.lastOffset {
	case 0:
	case 1:
		offset += uint64(length)
	case 2:
		m.lastDiff = m.offsetDiff.decode(d, m.lastDiff, 0)
		offset += uint64(int64(m.lastDiff))
	default:
		offset = uint64(d.raw(32))
		offset |= uint64(d.raw(32)) << 32
	}
	le.PutUint64(last[1:], offset)
	le.PutUint32(last[9:], uint32(m.size.decode(d, int32(length), 0)))
	le.PutUint32(last[13:], uint32(m.location.decode(d, int32(le.Uint32(last[13:])), 0)))
	for k := range 3 {
		v := last[17+4*k:]
		le.PutUint32(v, uint32(m.xyz.decode(d, int32(le.Uint32(v)), uint32(k))))
	}
}

// A waveLayer decodes wave packets.
type waveLayer struct {
	itemTracker
	at     int
	d      layerDecoder
	fixed  [29]byte
	last   [4][29]byte
	models [4]waveModels
}

func (l *waveLayer) start(data []byte, first []byte, context uint8) {
	copy(l.fixed[:], first[l.at:])
	l.d.data = nil
	if len(data) > 0 {
		l.d.init(data)
		l.begin(context)
		l.models[context].init()
		l.last[context] = l.fixed
	}
}

func (l *waveLayer) read(dst []byte, size int, b *block) error {
	if l.d.data == nil {
		for i := range b.n {
			copy(dst[i*size+l.at:][:29], l.fixed[:])
		}
		return nil
	}
	m := &l.models[l.current&3]
	for i := range b.n {
		at := &l.last[l.current&3]
		if ch := b.item[i] & 3; ch != l.current {
			from, start := l.enter(ch)
			if start {
				l.models[ch].init()
				l.last[ch] = l.last[from&3]
				from = ch
			}
			at = &l.last[from&3]
			m = &l.models[ch]
		}
		m.read(&l.d, at)
		copy(dst[i*size+l.at:][:29], at[:])
	}
	return l.d.err
}
