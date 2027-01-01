package laz

import (
	"errors"
	"fmt"
	"math"

	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz/internal/codec"
)

// The LASzip record's identifiers.
const (
	UserID   = "laszip encoded"
	RecordID = 22204
)

// The compressors a LASzip record can name.
const (
	CompressorNone             = codec.LASZIP_COMPRESSOR_NONE
	CompressorPointwise        = codec.LASZIP_COMPRESSOR_POINTWISE
	CompressorPointwiseChunked = codec.LASZIP_COMPRESSOR_POINTWISE_CHUNKED
	CompressorLayeredChunked   = codec.LASZIP_COMPRESSOR_LAYERED_CHUNKED
)

// The types of items a record is made of.
const (
	ItemByte         = codec.LASITEM_BYTE
	ItemPoint10      = codec.LASITEM_POINT10
	ItemGPSTime11    = codec.LASITEM_GPSTIME11
	ItemRGB12        = codec.LASITEM_RGB12
	ItemWavePacket13 = codec.LASITEM_WAVEPACKET13
	ItemPoint14      = codec.LASITEM_POINT14
	ItemRGB14        = codec.LASITEM_RGB14
	ItemRGBNIR14     = codec.LASITEM_RGBNIR14
	ItemWavePacket14 = codec.LASITEM_WAVEPACKET14
	ItemByte14       = codec.LASITEM_BYTE14
)

const (
	// DefaultChunkSize is the number of points in a chunk unless a writer asks
	// for another, as in LASzip.
	DefaultChunkSize = codec.LASZIP_CHUNK_SIZE_DEFAULT
	// VariableChunkSize in a record's ChunkSize means chunks of varying sizes,
	// listed in the chunk table. Only formats 6 to 10 may use it.
	VariableChunkSize = math.MaxUint32
)

// Item is one part of a compressed record, with the version of its coder.
type Item struct {
	Type    uint16
	Size    uint16
	Version uint16
}

// VLR is the LASzip record, which says how the points of a file are compressed.
type VLR struct {
	Compressor      uint16
	Coder           uint16
	VersionMajor    uint8
	VersionMinor    uint8
	VersionRevision uint16
	Options         uint32
	// ChunkSize is the number of points per chunk, or for variable chunks 0 or
	// VariableChunkSize.
	ChunkSize uint32
	// NumSpecialEVLRs and OffsetSpecialEVLRs are -1 unless a writer used them
	// for something; nothing reads them.
	NumSpecialEVLRs    int64
	OffsetSpecialEVLRs int64
	Items              []Item
}

// Variable reports whether the chunks vary in size.
func (v *VLR) Variable() bool { return v.ChunkSize == 0 || v.ChunkSize == VariableChunkSize }

// RecordLength returns the size of a record the items add up to.
func (v *VLR) RecordLength() int {
	n := 0
	for _, it := range v.Items {
		n += int(it.Size)
	}
	return n
}

// ModelBytes returns about how much memory the models of one decoder can take. Every
// item has its own, and a LASzip record can list thousands of items, so a small file can
// ask for gigabytes. The items of a point format take at most 3 MB, and each extra byte
// adds 1.4 KB in formats 0 to 5 and 5.5 KB in formats 6 to 10.
func (v *VLR) ModelBytes() int64 {
	// Items of version 1, or in an order of no point format, have larger models.
	old := int64(1)
	if !codec.Pointwise(v.codec()) {
		old = 2
	}
	var n int64
	for _, it := range v.Items {
		// As measured with every context in use, which in formats 6 to 10 means those of
		// four scanner channels.
		switch it.Type {
		case ItemPoint10:
			n += 1_250_000 * old
		case ItemGPSTime11:
			n += 45_000 * old
		case ItemRGB12:
			n += 10_000 * old
		case ItemWavePacket13:
			n += 160_000 * old
		case ItemByte:
			n += 1_410 * old * int64(it.Size)
		case ItemPoint14:
			n += 1_620_000
		case ItemRGB14:
			n += 35_000
		case ItemRGBNIR14:
			n += 46_000
		case ItemWavePacket14:
			n += 600_000
		case ItemByte14:
			n += 5_500 * int64(it.Size)
		}
	}
	return n
}

// ParseVLR parses the data of a LASzip record, refusing what LASzip refuses.
func ParseVLR(data []byte) (*VLR, error) {
	lz := codec.NewLASzip()
	if err := lz.Unpack(data); err != nil {
		return nil, fmt.Errorf("laz: LASzip record: %w", err)
	}
	if err := lz.Check(0); err != nil {
		return nil, fmt.Errorf("laz: LASzip record: %w", err)
	}
	v := &VLR{
		Compressor:         lz.Compressor,
		Coder:              lz.Coder,
		VersionMajor:       lz.VersionMajor,
		VersionMinor:       lz.VersionMinor,
		VersionRevision:    lz.VersionRevision,
		Options:            lz.Options,
		ChunkSize:          lz.ChunkSize,
		NumSpecialEVLRs:    lz.NumberOfSpecialEVLRs,
		OffsetSpecialEVLRs: lz.OffsetToSpecialEVLRs,
		Items:              make([]Item, len(lz.Items)),
	}
	for i, it := range lz.Items {
		v.Items[i] = Item{Type: it.Type, Size: it.Size, Version: it.Version}
	}
	return v, nil
}

// FindVLR returns the LASzip record among a file's records, or nil.
func FindVLR(vlrs []las.VLR) *las.VLR {
	for i := range vlrs {
		if vlrs[i].Is(UserID, RecordID) {
			return &vlrs[i]
		}
	}
	return nil
}

func (v *VLR) codec() *codec.LASzip {
	lz := &codec.LASzip{
		Compressor:           v.Compressor,
		Coder:                v.Coder,
		VersionMajor:         v.VersionMajor,
		VersionMinor:         v.VersionMinor,
		VersionRevision:      v.VersionRevision,
		Options:              v.Options,
		ChunkSize:            v.ChunkSize,
		NumberOfSpecialEVLRs: v.NumSpecialEVLRs,
		OffsetToSpecialEVLRs: v.OffsetSpecialEVLRs,
		NumItems:             uint16(len(v.Items)),
		Items:                make([]codec.LASitem, len(v.Items)),
	}
	for i, it := range v.Items {
		lz.Items[i] = codec.LASitem{Type: it.Type, Size: it.Size, Version: it.Version}
	}
	return lz
}

// Marshal returns the data of the record.
func (v *VLR) Marshal() ([]byte, error) {
	return v.codec().Pack()
}

// NewVLR returns the record LASzip 3.4.4 writes for a point format with extra
// bytes: a chunked compressor, layered for formats 6 to 10, and the newest item
// versions LASzip writes by default. A chunkSize of 0 means DefaultChunkSize.
func NewVLR(format uint8, extraBytes int, chunkSize uint32) (*VLR, error) {
	if las.MinRecordLength(format) == 0 {
		return nil, fmt.Errorf("laz: unknown point format %d", format)
	}
	if extraBytes < 0 || extraBytes > math.MaxUint16-las.MinRecordLength(format) {
		return nil, fmt.Errorf("laz: %d extra bytes", extraBytes)
	}
	if chunkSize == 0 {
		chunkSize = DefaultChunkSize
	}
	if chunkSize == VariableChunkSize && !las.IsExtended(format) {
		return nil, errors.New("laz: variable chunks are for point formats 6 to 10")
	}
	compressor := uint16(CompressorPointwiseChunked)
	version := uint16(2)
	if las.IsExtended(format) {
		compressor = CompressorLayeredChunked
		version = 3
	}
	lz := codec.NewLASzip()
	size := uint16(las.MinRecordLength(format) + extraBytes)
	if err := lz.SetupByPointType(format, size, compressor); err != nil {
		return nil, fmt.Errorf("laz: %w", err)
	}
	if err := lz.RequestVersion(version); err != nil {
		return nil, fmt.Errorf("laz: %w", err)
	}
	v := &VLR{
		Compressor:         lz.Compressor,
		Coder:              lz.Coder,
		VersionMajor:       3,
		VersionMinor:       4,
		VersionRevision:    4,
		ChunkSize:          chunkSize,
		NumSpecialEVLRs:    -1,
		OffsetSpecialEVLRs: -1,
		Items:              make([]Item, len(lz.Items)),
	}
	for i, it := range lz.Items {
		v.Items[i] = Item{Type: it.Type, Size: it.Size, Version: it.Version}
	}
	return v, nil
}

// selective returns the layers to decode for the fields asked for. The layer of X,
// Y, returns and the scanner channel is always decoded: the others depend on it.
func selective(f las.Field) uint32 {
	if f&las.All == las.All {
		return codec.LASZIP_DECOMPRESS_SELECTIVE_ALL
	}
	var s uint32
	for _, m := range []struct {
		field las.Field
		mask  uint32
	}{
		{las.XYZ, codec.LASZIP_DECOMPRESS_SELECTIVE_Z},
		{las.Classification, codec.LASZIP_DECOMPRESS_SELECTIVE_CLASSIFICATION},
		{las.Flags, codec.LASZIP_DECOMPRESS_SELECTIVE_FLAGS},
		{las.Intensity, codec.LASZIP_DECOMPRESS_SELECTIVE_INTENSITY},
		{las.ScanAngle, codec.LASZIP_DECOMPRESS_SELECTIVE_SCAN_ANGLE},
		{las.UserData, codec.LASZIP_DECOMPRESS_SELECTIVE_USER_DATA},
		{las.PointSourceID, codec.LASZIP_DECOMPRESS_SELECTIVE_POINT_SOURCE},
		{las.GPSTime, codec.LASZIP_DECOMPRESS_SELECTIVE_GPS_TIME},
		{las.RGB, codec.LASZIP_DECOMPRESS_SELECTIVE_RGB},
		{las.NIR, codec.LASZIP_DECOMPRESS_SELECTIVE_NIR},
		{las.WavePacket, codec.LASZIP_DECOMPRESS_SELECTIVE_WAVEPACKET},
		{las.ExtraBytes, codec.LASZIP_DECOMPRESS_SELECTIVE_EXTRA_BYTES},
	} {
		if f&m.field != 0 {
			s |= m.mask
		}
	}
	return s
}
