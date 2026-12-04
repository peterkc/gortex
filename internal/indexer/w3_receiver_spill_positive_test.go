// Fixture-only D103 observation. Never copy to the Product branch.
package indexer

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestW3ReceiverSpillPositive(t *testing.T) {
	const threshold = 1 << 20
	if os.Getenv("W3_OUT") == "" {
		t.Fatal("missing W3_OUT for receiver positive")
	}
	nodes, edges := rebuildReceiverFixture(320)
	b := openRebuildReceiverFixture(t, nodes, edges)
	scratch := t.TempDir()
	rules := rebuildReceiverRules()
	rules.W3MeasureSort = true
	var got []string
	stats, err := b.RebuildView().VisitReceiverMutations(t.Context(), scratch, threshold, rules, func(e *graph.Edge) error {
		got = append(got, rebuildReceiverRow(t, e))
		return nil
	})
	if err != nil || stats.Facts != 6 || stats.Rounds != 3 || stats.RoundBound != 12 || stats.Emitted != 6 {
		t.Fatalf("receiver stats = %+v, %v", stats, err)
	}
	if stats.MaxSpilledSortInputBytes <= threshold || stats.MaxSpilledSortInputBytes > stats.MaxChargedSortBytes ||
		stats.MaxSpilledSortPhysicalBytes == 0 || stats.MaxSpilledSortPhysicalBytes > stats.SpillBytes {
		t.Fatalf("no same-sort charged crossing with physical spill: %+v", stats)
	}
	assertRebuildReceiverScratchEmpty(t, scratch)

	// These are the six indirect winners of the fixed graph, not oracle output.
	row := func(from, field, via, file string, line int) string {
		return rebuildReceiverRow(t, &graph.Edge{
			From: "p/t.go::" + from, To: "p/a.go::" + field,
			Kind: graph.EdgeAccessesField, FilePath: file, Line: line,
			Origin: graph.OriginASTInferred,
			Meta: map[string]any{"access": "write", "indirect": true, "via": via},
		})
	}
	want := []string{
		row("A", "counter", "B", "p/t.go", 9),
		row("B", "counter", "C", "p/t.go", 5),
		row("C", "counter", "A", "p/t.go", 2),
		row("D", "guard", "0Foreign", "p/t.go", 12),
		row("D", "guard", "Lock", "p/t.go", 14),
		row("G", "guard", "Lock", "p/"+strings.Repeat("w", 4096)+".go", 1),
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("receiver rows differ: got %q, want %q", got, want)
	}
	if err := w3ProductAppend("receiver-spill-positive.ndjson", map[string]any{
		"pid": os.Getpid(), "effective_threshold_bytes": threshold,
		"charged_input_bytes": stats.MaxSpilledSortInputBytes,
		"max_charged_sort_bytes": stats.MaxChargedSortBytes,
		"physical_spill_bytes": stats.MaxSpilledSortPhysicalBytes,
		"facts": stats.Facts, "rounds": stats.Rounds, "round_bound": stats.RoundBound,
		"emitted": stats.Emitted, "spill_bytes": stats.SpillBytes,
	}); err != nil {
		t.Fatal(err)
	}
}
