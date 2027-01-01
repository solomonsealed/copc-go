package codec

import (
	"encoding/binary"
	"io"
	"math/bits"
	"sync/atomic"
)

// A symbolModel is the adaptive model of an alphabet of 2 to 2048 symbols, for
// decoding. It gives what ArithmeticModel gives, bit for bit, from less memory: the
// start of a symbol's interval and its count share a word, and the look-up table is
// part of the struct, whatever the size of the alphabet.
type symbolModel struct {
	// intervals holds for each symbol the start of its interval in the low 16 bits
	// and its count in the high 16. One more entry starts above every value.
	intervals []uint32
	total     uint32 // of the counts
	cycle     uint32 // symbols between updates
	left      uint32 // symbols until the next update
	// table holds the symbol whose interval holds the first value of each 512.
	table [65]uint16
}

const (
	startMask  = 1<<16 - 1
	countShift = 16
	tableShift = DM__LengthShift - 6
)

// init makes all symbols equally likely. A chunk begins with a hundred or more models
// like that, so they are copies of one that is made once for a size of alphabet.
func (m *symbolModel) init(symbols uint32) {
	p := newModels[symbols].Load()
	if p == nil {
		p = &symbolModel{intervals: make([]uint32, symbols+1), cycle: symbols}
		for k := range symbols {
			p.intervals[k] = 1 << countShift
		}
		p.intervals[symbols] = startMask
		p.update()
		p.cycle = (symbols + 6) >> 1
		p.left = p.cycle
		newModels[symbols].Store(p)
	}
	if m.intervals == nil {
		m.intervals = make([]uint32, symbols+1)
	}
	copy(m.intervals, p.intervals)
	m.total, m.cycle, m.left, m.table = p.total, p.cycle, p.left, p.table
}

// newModels holds an unused model of each size of alphabet that was needed.
var newModels [1<<11 + 1]atomic.Pointer[symbolModel]

// update computes the intervals from the counts.
func (m *symbolModel) update() {
	intervals := m.intervals[:len(m.intervals)-1]
	m.total += m.cycle
	if m.total > DM__MaxCount {
		m.total = 0
		for k, v := range intervals {
			count := (v>>countShift + 1) >> 1
			intervals[k] = count << countShift
			m.total += count
		}
	}
	scale := uint32(1<<31) / m.total
	sum := uint32(0)
	next := 0 // the first entry of the table to fill
	for k, v := range intervals {
		start := scale * sum >> (31 - DM__LengthShift)
		intervals[k] = v&^startMask | start
		sum += v >> countShift
		// Entries whose first value lies before this symbol belong to the last one.
		for ; next < len(m.table) && uint32(next)<<tableShift < start; next++ {
			m.table[next] = uint16(k - 1)
		}
	}
	for ; next < len(m.table); next++ {
		m.table[next] = uint16(len(intervals) - 1)
	}
	symbols := uint32(len(intervals))
	m.cycle = min((5*m.cycle)>>2, (symbols+6)<<3)
	m.left = m.cycle
}

// A layerDecoder decodes one layer of a chunk. It keeps the first failure, and
// decodes whatever comes after one to some value: its users check for failure once
// for a block of points.
type layerDecoder struct {
	value, length uint32
	data          []byte
	pos           int
	err           error
}

func (d *layerDecoder) init(data []byte) {
	*d = layerDecoder{length: AC__MaxLength, data: data}
	if len(data) < 4 {
		d.fail(io.ErrUnexpectedEOF)
		return
	}
	d.value = binary.BigEndian.Uint32(data)
	d.pos = 4
}

func (d *layerDecoder) fail(err error) {
	if d.err == nil {
		d.err = err
	}
	// Any interval will do to go on with.
	d.value, d.length = 0, AC__MaxLength
}

// narrow sets the interval, and brings its length back above the minimum.
func (d *layerDecoder) narrow(value, length uint32) {
	if length < AC__MinLength {
		n := uint32(bits.LeadingZeros32(length)) & 24
		if d.pos+4 > len(d.data) {
			d.narrowAtEnd(value, length, n)
			return
		}
		next := binary.BigEndian.Uint32(d.data[d.pos:])
		value = value<<n | next>>(32-n)
		length <<= n
		d.pos += int(n >> 3)
	}
	d.value, d.length = value, length
}

func (d *layerDecoder) narrowAtEnd(value, length, n uint32) {
	for ; n > 0; n -= 8 {
		if d.pos >= len(d.data) {
			d.fail(io.ErrUnexpectedEOF)
			return
		}
		value = value<<8 | uint32(d.data[d.pos])
		length <<= 8
		d.pos++
	}
	d.value, d.length = value, length
}

func (d *layerDecoder) symbol(m *symbolModel) uint32 {
	end := d.length
	length := end >> DM__LengthShift
	v := d.value / length
	t := v >> tableShift
	if t >= uint32(len(m.table)) {
		d.fail(errCorruptSymbol)
		return 0
	}
	sym := uint32(m.table[t])
	intervals := m.intervals
	next := intervals[sym+1]
	at := intervals[sym]
	for next&startMask <= v { // the last entry ends this
		sym++
		at = next
		next = intervals[sym+1]
	}
	start := at & startMask * length
	if e := next & startMask * length; sym+2 < uint32(len(intervals)) {
		end = e
	}
	value := d.value - start
	length = end - start
	n := uint32(bits.LeadingZeros32(length)) & 24
	if pos := d.pos; pos+4 <= len(d.data) {
		next := uint64(value)<<32 | uint64(binary.BigEndian.Uint32(d.data[pos:]))
		d.value = uint32(next << (n & 63) >> 32)
		d.length = length << n
		d.pos = pos + int(n>>3)
	} else {
		d.narrowAtEnd(value, length, n)
	}
	intervals[sym] = at + 1<<countShift
	m.left--
	if m.left == 0 {
		m.update()
	}
	return sym
}

func (d *layerDecoder) bit(m *ArithmeticBitModel) uint32 {
	x := m.Bit0Prob * (d.length >> BM__LengthShift)
	sym := uint32(0)
	if d.value >= x {
		sym = 1
		d.narrow(d.value-x, d.length-x)
	} else {
		m.Bit0Count++
		d.narrow(d.value, x)
	}
	m.BitsUntilUpdate--
	if m.BitsUntilUpdate == 0 {
		m.Update()
	}
	return sym
}

// raw decodes n bits without a model, 1 to 32 of them.
func (d *layerDecoder) raw(n uint32) uint32 {
	low, shift := uint32(0), uint32(0)
	if n > 19 {
		low, shift = d.raw(16), 16
		n -= 16
	}
	length := d.length >> n
	sym := d.value / length
	if sym >= 1<<n {
		d.fail(errCorruptSymbol)
		return 0
	}
	d.narrow(d.value-sym*length, length)
	return sym<<shift | low
}

// An intDecoder decodes integers of 16 or 32 bits as their difference from a
// prediction: IntegerCompressor for a layer.
type intDecoder struct {
	k          uint32 // the bits of the last difference
	size       uint32
	zero       ArithmeticBitModel
	bits       []symbolModel // of each context
	correctors []symbolModel // of differences of k bits, from 1 on
}

func (ic *intDecoder) init(size uint32, contexts int) {
	if ic.bits == nil {
		ic.size = size
		ic.bits = make([]symbolModel, contexts)
		ic.correctors = make([]symbolModel, size+1)
	}
	for i := range ic.bits {
		ic.bits[i].init(size + 1)
	}
	ic.zero.Init()
	for k := uint32(1); k <= size; k++ {
		ic.correctors[k].init(1 << min(k, 8))
	}
}

func (ic *intDecoder) decode(d *layerDecoder, prediction int32, context uint32) int32 {
	k := d.symbol(&ic.bits[context])
	ic.k = k
	var c uint32
	switch {
	case k == 0:
		c = d.bit(&ic.zero)
	case k < 32:
		c = d.symbol(&ic.correctors[k])
		if k > 8 {
			c = c<<(k-8) | d.raw(k-8)
		}
		if c >= 1<<(k-1) {
			c++
		} else {
			c -= 1<<k - 1
		}
	default:
		c = 1 << 31
	}
	v := prediction + int32(c)
	if ic.size == 16 {
		if v < 0 {
			v += 1 << 16
		} else if v >= 1<<16 {
			v -= 1 << 16
		}
	}
	return v
}
