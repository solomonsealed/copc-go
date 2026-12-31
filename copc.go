package copc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"

	zarr "github.com/solomonsealed/zarr-go"

	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/copc-go/laz"
)

// The COPC records.
const (
	// InfoUserID and InfoRecordID identify the info VLR, the first of a file.
	InfoUserID   = "copc"
	InfoRecordID = 1
	// InfoSize is the size of the info VLR's data.
	InfoSize = 160
	// HierarchyRecordID identifies the hierarchy EVLR, with InfoUserID as user ID.
	HierarchyRecordID = 1000
)

// ErrNotCOPC is returned for a file that is not COPC. It may well be LAZ.
var ErrNotCOPC = errors.New("copc: not a COPC file")

// Info is the COPC info record.
type Info struct {
	// CenterX, CenterY and CenterZ are the centre of the octree's root cube.
	CenterX, CenterY, CenterZ float64
	// HalfSize is half the length of the root cube's edge.
	HalfSize float64
	// Spacing is the space between points at the root, halved at each level.
	Spacing float64
	// RootHierOffset and RootHierSize locate the root hierarchy page.
	RootHierOffset uint64
	RootHierSize   uint64
	// GPSTimeMin and GPSTimeMax are the range of the points' GPS times.
	GPSTimeMin, GPSTimeMax float64
}

// ParseInfo parses the data of the info VLR.
func ParseInfo(data []byte) (Info, error) {
	if len(data) != InfoSize {
		return Info{}, fmt.Errorf("copc: info record of %d bytes", len(data))
	}
	le := binary.LittleEndian
	f := func(off int) float64 { return math.Float64frombits(le.Uint64(data[off:])) }
	return Info{
		CenterX: f(0), CenterY: f(8), CenterZ: f(16),
		HalfSize:       f(24),
		Spacing:        f(32),
		RootHierOffset: le.Uint64(data[40:]),
		RootHierSize:   le.Uint64(data[48:]),
		GPSTimeMin:     f(56),
		GPSTimeMax:     f(64),
	}, nil
}

// Marshal returns the data of the info VLR.
func (i Info) Marshal() []byte {
	data := make([]byte, InfoSize)
	le := binary.LittleEndian
	for off, v := range map[int]float64{0: i.CenterX, 8: i.CenterY, 16: i.CenterZ, 24: i.HalfSize, 32: i.Spacing, 56: i.GPSTimeMin, 64: i.GPSTimeMax} {
		le.PutUint64(data[off:], math.Float64bits(v))
	}
	le.PutUint64(data[40:], i.RootHierOffset)
	le.PutUint64(data[48:], i.RootHierSize)
	return data
}

// Cube returns the cube of a node, from the centre, the half-size and its key.
func (i Info) Cube(k Key) las.Bounds {
	side := 2 * i.HalfSize / math.Pow(2, float64(k.Level))
	minX, minY, minZ := i.CenterX-i.HalfSize, i.CenterY-i.HalfSize, i.CenterZ-i.HalfSize
	// The last node of level 31 is at 2^31 - 1, so the one after it is no int32.
	x, y, z := float64(k.X), float64(k.Y), float64(k.Z)
	return las.Bounds{
		MinX: minX + x*side, MaxX: minX + (x+1)*side,
		MinY: minY + y*side, MaxY: minY + (y+1)*side,
		MinZ: minZ + z*side, MaxZ: minZ + (z+1)*side,
	}
}

// File is an open COPC file. It is safe for concurrent use.
type File struct {
	src    source
	opts   Options
	reader *Reader
	info   Info

	pagesMu   sync.Mutex
	pages     map[uint64]*pageLoad // by offset
	pageBytes int64                // of the pages loaded and being loaded
}

// Open opens a COPC file: it reads the header, the info record and the other VLRs.
// Hierarchy pages load as queries reach them. opts may be nil.
func Open(ctx context.Context, store zarr.Store, key string, opts *Options) (*File, error) {
	r, err := OpenLAZ(ctx, store, key, opts)
	if err != nil {
		return nil, err
	}
	h := r.Header()
	if h.VersionMajor != 1 || h.VersionMinor != 4 || !h.Compressed || h.Format < 6 || h.Format > 8 {
		return nil, fmt.Errorf("%w: %s: LAS %d.%d, point format %d", ErrNotCOPC, key, h.VersionMajor, h.VersionMinor, h.Format)
	}
	if len(r.vlrs) == 0 || !r.vlrs[0].Is(InfoUserID, InfoRecordID) {
		return nil, fmt.Errorf("%w: %s: the first VLR is not COPC info", ErrNotCOPC, key)
	}
	info, err := ParseInfo(r.vlrs[0].Data)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrNotCOPC, key, err)
	}
	if h.PointCount > 0 && r.lazVLR == nil {
		return nil, fmt.Errorf("%w: %s: no LASzip record", ErrNotCOPC, key)
	}
	if r.lazVLR != nil && r.lazVLR.Compressor != laz.CompressorLayeredChunked {
		return nil, fmt.Errorf("%w: %s: LASzip compressor %d", ErrNotCOPC, key, r.lazVLR.Compressor)
	}
	return &File{src: r.src, opts: r.opts, reader: r, info: info, pages: map[uint64]*pageLoad{}}, nil
}

// Header returns the file's header.
func (f *File) Header() *las.Header { return f.reader.Header() }

// Info returns the COPC info record.
func (f *File) Info() Info { return f.info }

// CRS returns the coordinate reference system as WKT, for geozarr-go's ParseWKT, or "" if
// the VLRs have none: WKT looks in the EVLRs too.
func (f *File) CRS() string { return f.reader.CRS() }

// WKT returns the coordinate reference system as WKT, wherever the file keeps it, or ""
// if it has none. See Reader.WKT.
func (f *File) WKT(ctx context.Context) (string, error) { return f.reader.WKT(ctx) }

// VLRs returns the file's variable-length records.
func (f *File) VLRs() []las.VLR { return f.reader.VLRs() }

// EVLRs returns the file's extended VLRs, reading them the first time.
func (f *File) EVLRs(ctx context.Context) ([]las.VLR, error) { return f.reader.EVLRs(ctx) }

// ExtraDims returns the dimensions of the extra bytes, if the file describes them.
func (f *File) ExtraDims() []las.ExtraDim { return f.reader.ExtraDims() }

// Reader returns the file as a plain LAZ file.
func (f *File) Reader() *Reader { return f.reader }

// Input names a LAS or LAZ file in a store, for a program that reads several.
type Input struct {
	Store zarr.Store
	Key   string
}
