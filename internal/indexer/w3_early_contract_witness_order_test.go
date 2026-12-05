package indexer

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/contracts"
)

func TestW3EarlyRouterWitnessOrder(t *testing.T) {
	t.Setenv("W3_PRODUCT_CHILD", "1")
	// Registry.All can permute ID buckets, not the order within a bucket.
	// These same-ID records deliberately disagree with path order.
	buckets := [][]contracts.Contract{
		{{ID: "a", FilePath: "second.go", Line: 19}, {ID: "a", FilePath: "first.go", Line: 4}},
		{{ID: "b", FilePath: "b.go", Line: 7}},
		{{ID: "c", FilePath: "c.go", Line: 1}},
	}
	wantRecords := []contracts.Contract{buckets[0][0], buckets[0][1], buckets[1][0], buckets[2][0]}
	seeded := rand.New(rand.NewSource(72)).Perm(len(buckets))
	reverse := slices.Clone(seeded)
	slices.Reverse(reverse)

	for _, family := range []string{"pre-router-join", "post-router-join"} {
		t.Run(family, func(t *testing.T) {
			newPayload := func() map[string]any {
				if family == "pre-router-join" {
					return map[string]any{"facts": map[string]any{"b.go": []int{5, 3}}}
				}
				return map[string]any{"overlap": []string{"b.go", "c.go"}}
			}
			expected := newPayload()
			expected["records"] = wantRecords
			want, err := json.Marshal([]any{family, "repo", expected})
			if err != nil {
				t.Fatal(err)
			}
			for turn, slots := range [][]int{seeded, reverse} {
				dir := t.TempDir()
				t.Setenv("W3_OUT", dir)
				var records []contracts.Contract
				for _, slot := range slots {
					records = append(records, buckets[slot]...)
				}
				before, err := json.Marshal(records)
				if err != nil {
					t.Fatal(err)
				}
				if err := w3HoldoutRouterJoin(family, "repo", newPayload(), records); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(dir, "holdout-early-sources.ndjson"))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(bytes.TrimSpace(got), want) {
					t.Errorf("turn %d (buckets %v): witness = %s; want %s", turn, slots, got, want)
				}
				after, err := json.Marshal(records)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Errorf("turn %d: writer changed caller's records: before=%s after=%s", turn, before, after)
				}
			}
		})
	}

	t.Run("equal-ID-bucket-above-insertion-sort-cutoff", func(t *testing.T) {
		// Registry.All can return this order: ID buckets are contiguous,
		// with both m records in their original within-bucket order.
		var wantRecords []contracts.Contract
		for _, id := range []string{"a", "b", "c", "d", "e", "m", "n", "o", "p", "q", "r", "s"} {
			if id == "m" {
				wantRecords = append(wantRecords,
					contracts.Contract{ID: id, FilePath: "second.go", Line: 19},
					contracts.Contract{ID: id, FilePath: "first.go", Line: 4},
				)
				continue
			}
			wantRecords = append(wantRecords, contracts.Contract{ID: id, FilePath: id + ".go"})
		}
		records := slices.Clone(wantRecords)
		// Keep the equal-ID pair at slots 5/6. The inversion at 0/1
		// makes Go 1.27.3's unstable sort partition on the second m.
		records[0], records[1] = records[1], records[0]
		dir := t.TempDir()
		t.Setenv("W3_OUT", dir)
		const family = "post-router-join"
		overlap := []string{"b.go", "c.go"}
		if err := w3HoldoutRouterJoin(family, "repo", map[string]any{"overlap": overlap}, records); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "holdout-early-sources.ndjson"))
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal([]any{family, "repo", map[string]any{"overlap": overlap, "records": wantRecords}})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(bytes.TrimSpace(got), want) {
			t.Errorf("13-record witness changed equal-ID order: got %s; want %s", got, want)
		}
	})
}
