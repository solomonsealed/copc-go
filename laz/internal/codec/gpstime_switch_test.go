package codec

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

// switchSymbols returns an arithmetic-coded stream of n copies of one symbol of
// a model of the given size, after whatever prefix writes first.
func switchSymbols(t *testing.T, symbols, symbol uint32, n int, prefix func(*ArithmeticEncoder)) []byte {
	t.Helper()
	out := NewByteStreamOutArray()
	enc := NewArithmeticEncoder()
	if err := enc.Init(out); err != nil {
		t.Fatal(err)
	}
	if prefix != nil {
		prefix(enc)
	}
	m := enc.CreateSymbolModel(symbols)
	enc.InitSymbolModel(m, nil)
	for range n {
		enc.EncodeSymbol(m, symbol)
	}
	if _, err := enc.Done(); err != nil {
		t.Fatal(err)
	}
	return out.GetData()[:out.GetCurr()]
}

// A GPS time that keeps switching sequence is corrupt: LASzip switches at most
// once per point. The readers used to call themselves once per switch, so a
// chunk of a few hundred bytes overflowed the stack and ended the process.
func TestGPSTimeSwitchesAreBounded(t *testing.T) {
	const switches = 1000

	t.Run("GPSTIME11 v2", func(t *testing.T) {
		// The second point: an unchanged POINT10 v2, then symbol 3 of the
		// zero-difference model, "switch to the next sequence and read again".
		coded := switchSymbols(t, 6, 3, switches, func(enc *ArithmeticEncoder) {
			changed := enc.CreateSymbolModel(64)
			enc.InitSymbolModel(changed, nil)
			enc.EncodeSymbol(changed, 0)
			for _, contexts := range []uint32{2, 22, 20} {
				ic := NewIntegerCompressor(enc, 32, contexts, 8, 0)
				ic.InitCompressor()
				if err := ic.Compress(0, 0, 0); err != nil {
					t.Fatal(err)
				}
			}
		})
		lz := &LASzip{
			Compressor: LASZIP_COMPRESSOR_POINTWISE_CHUNKED,
			Coder:      LASZIP_CODER_ARITHMETIC,
			NumItems:   2,
			Items: []LASitem{
				{Type: LASITEM_POINT10, Size: 20, Version: 2},
				{Type: LASITEM_GPSTIME11, Size: 8, Version: 2},
			},
		}
		// The first point is stored raw: 20 + 8 zero bytes.
		decodeSwitches(t, lz, append(make([]byte, 28), coded...))
	})

	for _, version := range []uint16{3, 4} {
		t.Run("POINT14 v"+string(rune('0'+version)), func(t *testing.T) {
			lz := &LASzip{
				Compressor: LASZIP_COMPRESSOR_LAYERED_CHUNKED,
				Coder:      LASZIP_CODER_ARITHMETIC,
				NumItems:   1,
				Items:      []LASitem{{Type: LASITEM_POINT14, Size: 30, Version: version}},
			}
			// Two points whose GPS times differ, so that the second reads the
			// GPS time layer.
			w, err := NewChunkWriter(lz)
			if err != nil {
				t.Fatal(err)
			}
			records := make([]byte, 60)
			records[14], records[44] = 0x11, 0x11 // return 1 of 1
			binary.LittleEndian.PutUint64(records[52:], math.Float64bits(1))
			chunk, err := w.Encode(nil, records, 2)
			if err != nil {
				t.Fatal(err)
			}
			// After the raw point and the point count come nine layer sizes,
			// then the layers. The GPS time layer is the last.
			const sizes, layers = 34, 70
			gps := layers
			for i := range 8 {
				gps += int(binary.LittleEndian.Uint32(chunk[sizes+4*i:]))
			}
			if n := int(binary.LittleEndian.Uint32(chunk[sizes+32:])); n == 0 || gps+n != len(chunk) {
				t.Fatalf("GPS time layer of %d bytes at %d in a chunk of %d", n, gps, len(chunk))
			}
			// Symbol 2 of the zero-difference model switches to the next sequence.
			coded := switchSymbols(t, 5, 2, switches, nil)
			chunk = append(chunk[:gps:gps], coded...)
			binary.LittleEndian.PutUint32(chunk[sizes+32:], uint32(len(coded)))
			decodeSwitches(t, lz, chunk)
		})
	}
}

func decodeSwitches(t *testing.T, lz *LASzip, chunk []byte) {
	t.Helper()
	r, err := NewChunkReader(lz, LASZIP_DECOMPRESS_SELECTIVE_ALL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Decode(make([]byte, 2*r.RecordSize()), chunk, 2)
	if !errors.Is(err, errGPSTimeSwitches) {
		t.Fatalf("a %d-byte chunk whose GPS time keeps switching sequence: %v", len(chunk), err)
	}
}
