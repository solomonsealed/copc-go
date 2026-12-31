package copc_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	zarr "github.com/solomonsealed/zarr-go"
)

// roundStore holds its reads back and lets them go in rounds: all that have come by the time
// nothing else can go on. A round is what the network takes to answer, so the number of
// rounds says how many requests follow one another.
type roundStore struct {
	zarr.Store
	mu      sync.Mutex
	on      bool
	waiting []chan struct{}
}

func (s *roundStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.mu.Lock()
	if s.on {
		gate := make(chan struct{})
		s.waiting = append(s.waiting, gate)
		s.mu.Unlock()
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	} else {
		s.mu.Unlock()
	}
	return s.Store.Get(ctx, key, r)
}

// rounds calls f, in a synctest bubble, and returns the number of reads in each round.
func (s *roundStore) rounds(t *testing.T, f func()) (reads []int) {
	t.Helper()
	s.on = true
	defer func() { s.on = false }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	for {
		synctest.Wait()
		select {
		case <-done:
			return reads
		default:
		}
		s.mu.Lock()
		gates := s.waiting
		s.waiting = nil
		s.mu.Unlock()
		if len(gates) == 0 {
			t.Fatal("no read is under way, and nothing goes on")
		}
		reads = append(reads, len(gates))
		for _, gate := range gates {
			close(gate)
		}
	}
}
