package consistency

import (
	"testing"

	"github.com/solomonsealed/copc-go/las"
	zarr "github.com/solomonsealed/zarr-go"
)

// LASzip 3.5.0 reads all ten records in this LAS 1.4 format-1 fixture.
// Its legacy point and return counts are nonzero and the extended counts are zero.
func TestLAS14LegacyCountOnly(t *testing.T) {
	store := zarr.NewLocalStoreReadOnly("testdata")
	r, p, err := readCorpusFile(t.Context(), store, "legacy_count_only.las", las.All)
	if err != nil {
		t.Fatal(err)
	}
	h := r.Header()
	if h.PointCount != 10 || h.PointsByReturn[0] != 10 || p.Len() != 10 {
		t.Fatalf("header count %d, first return count %d, read %d points; want 10 each", h.PointCount, h.PointsByReturn[0], p.Len())
	}
	for i := range p.Len() {
		if p.X[i] != int32(i) || p.Y[i] != 0 || p.Z[i] != 0 || p.ReturnNumber[i] != 1 {
			t.Errorf("point %d differs from the recorded LASzip values", i)
		}
	}
}
