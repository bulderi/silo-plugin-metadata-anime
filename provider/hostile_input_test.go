package provider

import (
	"runtime"
	"strings"
	"testing"
)

// allocated returns how many bytes fn allocates. Callers must not be parallel.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestAniListIgnoresMediaBeyondOneBatch(t *testing.T) {
	const extra = 300_000
	body := []byte(`{"data":{"Page":{"media":[{"id":1}` + strings.Repeat(`,{}`, extra) + `]}}}`)
	used := allocated(func() {
		media, _, err := decodeAniListBatchResponse(body)
		if err != nil || media[1] == nil {
			t.Fatalf("decode = %v, %v; want the first entry", media, err)
		}
	})
	if limit := uint64(8 << 20); used > limit {
		t.Fatalf("decoding %d bytes allocated %d bytes, want at most %d", len(body), used, limit)
	}
}
