package provider

import (
	"fmt"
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

func TestMappingRejectsExcessiveIDs(t *testing.T) {
	for name, tc := range map[string]struct {
		body  string
		limit uint64
	}{
		"one entry": {
			`[{"anilist_id":1,"tvdb_id":[1` + strings.Repeat(`,1`, 1_000_000) + `]}]`, 16 << 20,
		},
		"many entries": {
			`[{}` + strings.Repeat(`,{"anilist_id":1,"tvdb_id":[1`+strings.Repeat(`,1`, 1_999)+`]}`, 600) + `]`, 512 << 20,
		},
	} {
		used := allocated(func() {
			if _, err := parseFribbMapping(strings.NewReader(tc.body), 1); err == nil {
				t.Errorf("%s: accepted a mapping with more than a million IDs", name)
			}
		})
		if used > tc.limit {
			t.Errorf("%s: allocated %d bytes for a %d byte mapping, want at most %d", name, used, len(tc.body), tc.limit)
		}
	}
}

func TestLookupBoundsEntriesPerID(t *testing.T) {
	const entries = 20_000
	var body strings.Builder
	body.WriteString(`[{"type":"TV","anilist_id":1,"tvdb_id":70001}`)
	for id := 2; id <= entries; id++ {
		fmt.Fprintf(&body, `,{"type":"TV","anilist_id":%d,"tvdb_id":70001}`, id)
	}
	body.WriteString(`]`)
	idx, err := parseFribbMapping(strings.NewReader(body.String()), 1)
	if err != nil {
		t.Fatal(err)
	}
	// Sorting out duplicates compares every pair, so the entries must be few.
	if got := len(idx.find(numericKey(keyTVDB, "70001"))); got > 1000 {
		t.Fatalf("one ID resolved to %d entries, want at most 1000", got)
	}
	if got := lookupSeries(idx, map[string]string{"tvdb": "70001"}); got.Primary().AniListID != 1 || len(got.Entries) != maxSeriesEntries {
		t.Fatalf("lookup = %d entries, primary %+v", len(got.Entries), got.Primary())
	}
}
