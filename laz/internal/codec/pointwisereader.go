package codec

import (
	"encoding/binary"
	"io"
)

// A pointwiseReader decodes chunks and streams of point formats 0 to 5, whose items are
// of the versions that LASzip writes: 2, and 1 for wave packets. One stream holds all
// items of all points in turn.
type pointwiseReader struct {
	size  int
	d     layerDecoder
	point point10
	gps   *gps11
	rgb   *rgb12
	wave  *wave13
	extra []byte // the last values of the extra bytes
	bytes []symbolModel
	at    struct{ gps, rgb, wave, extra int }
}

// Pointwise reports whether a pointwiseReader reads the items of lz: those of a point
// format from 0 to 5, in their order, of the versions that LASzip writes. Others are for
// the readers of single items, LASreadItemCompressed, whose models take more memory.
func Pointwise(lz *LASzip) bool {
	order := []struct{ kind, version uint16 }{
		{LASITEM_POINT10, 2}, {LASITEM_GPSTIME11, 2}, {LASITEM_RGB12, 2}, {LASITEM_WAVEPACKET13, 1}, {LASITEM_BYTE, 2},
	}
	if len(lz.Items) == 0 || lz.Items[0].Type != LASITEM_POINT10 {
		return false
	}
	next := 0
	for i := range lz.Items {
		it := &lz.Items[i]
		for next < len(order) && order[next].kind != it.Type {
			next++
		}
		if next == len(order) || order[next].version != it.Version {
			return false
		}
		next++
	}
	return true
}

// newPointwiseReader returns a reader for items for which Pointwise is true.
func newPointwiseReader(lz *LASzip) *pointwiseReader {
	r := &pointwiseReader{}
	for i := range lz.Items {
		it := &lz.Items[i]
		switch it.Type {
		case LASITEM_GPSTIME11:
			r.gps, r.at.gps = &gps11{}, r.size
		case LASITEM_RGB12:
			r.rgb, r.at.rgb = &rgb12{}, r.size
		case LASITEM_WAVEPACKET13:
			r.wave, r.at.wave = &wave13{}, r.size
		case LASITEM_BYTE:
			r.bytes, r.extra, r.at.extra = make([]symbolModel, it.Size), make([]byte, it.Size), r.size
		}
		r.size += int(it.Size)
	}
	return r
}

// begin starts a chunk or stream: its first point goes to dst as it is.
func (r *pointwiseReader) begin(dst, data []byte) error {
	if len(data) < r.size+4 {
		return io.ErrUnexpectedEOF
	}
	first := dst[:r.size]
	copy(first, data)
	r.d.init(data)
	r.d.value = binary.BigEndian.Uint32(data[r.size:])
	r.d.pos = r.size + 4
	r.point.start(first)
	if r.gps != nil {
		r.gps.start(first[r.at.gps:])
	}
	if r.rgb != nil {
		r.rgb.models.init()
		for i := range r.rgb.last {
			r.rgb.last[i] = binary.LittleEndian.Uint16(first[r.at.rgb+2*i:])
		}
	}
	if r.wave != nil {
		r.wave.models.init()
		copy(r.wave.last[:], first[r.at.wave:])
	}
	copy(r.extra, first[r.at.extra:])
	for i := range r.bytes {
		r.bytes[i].init(256)
	}
	return nil
}

// next decodes the next n points into dst.
func (r *pointwiseReader) next(dst []byte, n int) error {
	d := &r.d
	for i := range n {
		rec := dst[i*r.size:][:r.size]
		r.point.read(d, rec)
		if r.gps != nil {
			binary.LittleEndian.PutUint64(rec[r.at.gps:], r.gps.read(d))
		}
		if r.rgb != nil {
			r.rgb.models.read(d, &r.rgb.last, rec[r.at.rgb:])
		}
		if r.wave != nil {
			r.wave.models.read(d, &r.wave.last)
			copy(rec[r.at.wave:], r.wave.last[:])
		}
		for k := range r.bytes {
			r.extra[k] += uint8(d.symbol(&r.bytes[k]))
		}
		copy(rec[r.at.extra:], r.extra)
		if d.err != nil {
			return d.err
		}
	}
	return nil
}

type rgb12 struct {
	models rgbModels
	last   [3]uint16
}

type wave13 struct {
	models waveModels
	last   [29]byte
}

// A point10 decodes POINT10, version 2.
type point10 struct {
	x, y         int32
	returns      uint8 // and the scan direction and the edge of flight line
	class        uint8 // and three flags
	angle        uint8
	user         uint8
	source       uint16
	intensity    [16]uint16
	height       [8]int32
	xDiff, yDiff [16]StreamingMedian5
	changed      symbolModel
	angles       [2]symbolModel
	intensities  intDecoder
	sources      intDecoder
	dx, dy, z    intDecoder
	returnsOf    [256]*symbolModel // by the last value
	classOf      [256]*symbolModel
	userOf       [256]*symbolModel
}

func (p *point10) start(first []byte) {
	le := binary.LittleEndian
	p.x, p.y = int32(le.Uint32(first)), int32(le.Uint32(first[4:]))
	p.returns, p.class, p.angle, p.user = first[14], first[15], first[16], first[17]
	p.source = le.Uint16(first[18:])
	p.intensity = [16]uint16{}
	p.height = [8]int32{}
	for i := range p.xDiff {
		p.xDiff[i].Init()
		p.yDiff[i].Init()
	}
	p.changed.init(64)
	p.angles[0].init(256)
	p.angles[1].init(256)
	p.intensities.init(16, 4)
	p.sources.init(16, 1)
	p.dx.init(32, 2)
	p.dy.init(32, 22)
	p.z.init(32, 20)
	for i := range 256 {
		resetModel(p.returnsOf[i])
		resetModel(p.classOf[i])
		resetModel(p.userOf[i])
	}
}

func (p *point10) read(d *layerDecoder, rec []byte) {
	changed := d.symbol(&p.changed)
	if changed&32 != 0 {
		p.returns = uint8(d.symbol(lazyModel(&p.returnsOf[p.returns], 256)))
	}
	r, n := p.returns&7, p.returns>>3&7
	m, l := NumberReturnMap[n][r]&15, NumberReturnLevel[n][r]&7
	if changed&31 != 0 {
		if changed&16 != 0 {
			p.intensity[m] = uint16(p.intensities.decode(d, int32(p.intensity[m]), uint32(min(m, 3))))
		}
		if changed&8 != 0 {
			p.class = uint8(d.symbol(lazyModel(&p.classOf[p.class], 256)))
		}
		if changed&4 != 0 {
			p.angle += uint8(d.symbol(&p.angles[p.returns>>6&1]))
		}
		if changed&2 != 0 {
			p.user = uint8(d.symbol(lazyModel(&p.userOf[p.user], 256)))
		}
		if changed&1 != 0 {
			p.source = uint16(p.sources.decode(d, int32(p.source), 0))
		}
	}
	single := uint32(0)
	if n == 1 {
		single = 1
	}
	med := &p.xDiff[m]
	diff := p.dx.decode(d, med.Get(), single)
	med.Add(diff)
	p.x += diff
	kx := p.dx.k
	med = &p.yDiff[m]
	diff = p.dy.decode(d, med.Get(), single+min(kx&^1, 20))
	med.Add(diff)
	p.y += diff
	z := p.z.decode(d, p.height[l], single+min((kx+p.dy.k)/2&^1, 18))
	p.height[l] = z

	le := binary.LittleEndian
	_ = rec[19]
	le.PutUint32(rec, uint32(p.x))
	le.PutUint32(rec[4:], uint32(p.y))
	le.PutUint32(rec[8:], uint32(z))
	le.PutUint16(rec[12:], p.intensity[m])
	rec[14], rec[15], rec[16], rec[17] = p.returns, p.class, p.angle, p.user
	le.PutUint16(rec[18:], p.source)
}

// A gps11 decodes GPSTIME11, version 2. It differs from the layer of POINT14 in having
// symbols for a time that does not change.
type gps11 struct{ gpsContext }

func (g *gps11) start(first []byte) {
	g.last, g.next = 0, 0
	g.time = [4]uint64{binary.LittleEndian.Uint64(first)}
	g.diff = [4]int32{}
	g.extreme = [4]int32{}
	g.multi.init(gpstimeMultiTotal2)
	g.zero.init(6)
	g.ic.init(32, 9)
}

func (g *gps11) read(d *layerDecoder) uint64 {
	for range maxGPSTimeSwitches + 1 {
		last := g.last & 3
		diff := g.diff[last]
		var other uint32 // 0 for a new sequence, or how far another one is
		if diff == 0 {
			multi := d.symbol(&g.zero)
			if multi == 0 {
				return g.time[last]
			}
			if multi == 1 { // the difference takes 32 bits
				diff = g.ic.decode(d, 0, 0)
				g.diff[last] = diff
				g.time[last] += uint64(int64(diff))
				g.extreme[last] = 0
				return g.time[last]
			}
			other = multi - 2
		} else {
			multi := d.symbol(&g.multi)
			if multi < gpstimeMultiUnchanged2 {
				g.time[last] += uint64(int64(g.step(d, last, int32(multi), diff)))
				return g.time[last]
			}
			if multi == gpstimeMultiUnchanged2 {
				return g.time[last]
			}
			other = multi - gpstimeMultiCodeFull2
		}
		if other == 0 {
			g.newSequence(d, last)
			return g.time[g.last&3]
		}
		g.last = (last + other) & 3
	}
	d.fail(errGPSTimeSwitches)
	return g.time[g.last&3]
}
