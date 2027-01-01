package copc

import (
	"runtime"
)

// Options sets limits and the amount of work done at once. A file's bytes decide
// how much a reader fetches and allocates, and a Worker may read URLs from users,
// so everything has a limit. The zero value of each field selects its default.
type Options struct {
	// MaxHeaderBytes limits the header and VLRs: 64 MiB by default.
	MaxHeaderBytes int64
	// MaxHierarchyPages limits the hierarchy pages a File loads: 1 << 20 by default.
	MaxHierarchyPages int
	// MaxPageBytes limits a hierarchy page: 64 MiB by default.
	MaxPageBytes int64
	// MaxHierarchyBytes limits the hierarchy pages a File keeps, all together:
	// 256 MiB by default, which holds 8 million nodes.
	MaxHierarchyBytes int64
	// MaxChunkBytes limits one read of a file: a compressed chunk, a chunk table,
	// EVLRs, an unchunked file's points, or a batch of uncompressed records. 4 GiB by
	// default.
	MaxChunkBytes int64
	// MaxChunks limits the chunks in a chunk table: 1 << 26 by default.
	MaxChunks int
	// MaxPoints limits the points a query or ReadAll decodes (before bounds
	// filter them): 1 << 31 by default. A Worker with 128 MB wants far fewer.
	MaxPoints uint64
	// MaxChunkPoints limits the points of one chunk: 1 << 26 by default. A few
	// bytes can claim many points, so a file can ask for this much memory at once.
	MaxChunkPoints uint64
	// MaxDecodedBytes limits the memory one read allocates for decoded points, for
	// their columns and their records while decoding: 16 GiB by default. Records can
	// be 64 KiB long, so counting points is not enough. A COPC query holds the records
	// of one node per goroutine at once. Each goroutine also has the decompressor's
	// models, which count past 8 MiB: no point format needs more, unless its records
	// have more than a thousand extra bytes. A Worker wants far less: Go can't recover from
	// running out of memory there.
	MaxDecodedBytes int64
	// Concurrency is the number of chunks decoded at once. By default it is
	// GOMAXPROCS, which is one in a Worker.
	Concurrency int
	// Requests is the number of requests that a query, or a batch of chunks, has under
	// way at once, while the chunks that have come are decoded. By default it is
	// Concurrency, and at least 6, the most that a Worker may wait for. With 1, each
	// request waits for the one before it.
	Requests int
	// MergeGap merges two chunks into one request if at most this many bytes
	// separate them: 1 MiB by default. A negative value disables merging. For
	// hierarchy pages, which are small, it is never more than 16 KiB.
	MergeGap int64
	// MaxRequestBytes limits a merged request: 16 MiB by default. A chunk larger
	// than this is requested alone. The requests that are under way or not decoded yet
	// hold up to four times this much together, twice if Concurrency is 1, or a chunk
	// for each goroutine if that is more.
	MaxRequestBytes int64
}

const (
	defaultMaxHeaderBytes  = 64 << 20
	defaultMaxPages        = 1 << 20
	defaultMaxPageBytes    = 64 << 20
	defaultMaxHierarchy    = 256 << 20
	defaultMaxChunkBytes   = 4 << 30
	defaultMaxChunks       = 1 << 26
	defaultMaxPoints       = 1 << 31
	defaultMaxChunkPoints  = 1 << 26
	defaultMaxDecodedBytes = 16 << 30
	defaultMinRequests     = 6
	defaultMergeGap        = 1 << 20
	defaultMaxRequestBytes = 16 << 20
)

// withDefaults returns the options with defaults in place of zeros.
func (o *Options) withDefaults() Options {
	var c Options
	if o != nil {
		c = *o
	}
	if c.MaxHeaderBytes <= 0 {
		c.MaxHeaderBytes = defaultMaxHeaderBytes
	}
	if c.MaxHierarchyPages <= 0 {
		c.MaxHierarchyPages = defaultMaxPages
	}
	if c.MaxPageBytes <= 0 {
		c.MaxPageBytes = defaultMaxPageBytes
	}
	if c.MaxHierarchyBytes <= 0 {
		c.MaxHierarchyBytes = defaultMaxHierarchy
	}
	if c.MaxChunkBytes <= 0 {
		c.MaxChunkBytes = defaultMaxChunkBytes
	}
	if c.MaxChunks <= 0 {
		c.MaxChunks = defaultMaxChunks
	}
	if c.MaxDecodedBytes <= 0 {
		c.MaxDecodedBytes = defaultMaxDecodedBytes
	}
	if c.MaxPoints == 0 {
		c.MaxPoints = defaultMaxPoints
	}
	if c.MaxChunkPoints == 0 {
		c.MaxChunkPoints = defaultMaxChunkPoints
	}
	if c.Concurrency <= 0 {
		c.Concurrency = runtime.GOMAXPROCS(0)
	}
	if c.Requests <= 0 {
		c.Requests = max(c.Concurrency, defaultMinRequests)
	}
	if c.MergeGap == 0 {
		c.MergeGap = defaultMergeGap
	}
	if c.MaxRequestBytes <= 0 {
		c.MaxRequestBytes = defaultMaxRequestBytes
	}
	return c
}
