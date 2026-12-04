package store_pebble

import (
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

func TestRebuildFallbackAuditDjangoLosingClassReadFailure(t *testing.T) {
	const descriptor = "unresolved::_iterable_class"
	const file = "site.py"
	const receiver = "QuerySet"
	const class = "Custom"
	source := &graph.Node{ID: file + "::F", Name: "F", Kind: graph.KindFunction, FilePath: file, Language: "python",
		Meta: map[string]any{"receiver": receiver}}
	method := &graph.Node{ID: "a.py::__iter__", Name: "__iter__", Kind: graph.KindMethod, FilePath: "a.py", Language: "python",
		Meta: map[string]any{"receiver": class}}
	winner := &graph.Node{ID: "a.py::QuerySet", Name: receiver, Kind: graph.KindType, FilePath: "a.py", Language: "python",
		Meta: map[string]any{"django_iterable_class": class}}
	loser := *winner
	loser.ID, loser.FilePath = "z.py::QuerySet", "z.py"
	edge := &graph.Edge{From: source.ID, To: descriptor, Kind: graph.EdgeCalls, FilePath: file, Line: 1,
		Meta: map[string]any{"marker": "keep"}}
	facts := ParseFacts{
		EffectiveLanguage: "python",
		File:              graph.FileMetaRow{FilePath: file, NodeCount: 1},
		Nodes:             []*graph.Node{source},
		Edges:             []*graph.Edge{edge},
	}
	receipts := func(yield func(ParseFacts, error) bool) { yield(facts, nil) }
	rules := RebuildDjangoRules{
		ClaimsTo:     func(to string) bool { return to == descriptor },
		Rebind:       func(e *graph.Edge, target string) { e.To = target },
		DefaultClass: "DefaultIterable", // Only the winner's hint can reach the method.
	}
	moved := *edge
	moved.To = method.ID
	run := func() map[string][]byte {
		b := newBuild(t, FullProfile)
		require.NoError(t, b.AddParsedFile("", facts))
		b.AddBatch([]*graph.Node{method, winner, &loser}, nil)
		// Keep the indexed identity and light row readable. Only full metadata
		// decoding fails, so the diagnostic reads a real failing Pebble row.
		raw, err := encodeNodeRecord(&loser, func(b []byte, _ map[string]any) ([]byte, error) {
			return appendBytes(appendBool(b, true), []byte{0xff}), nil
		})
		require.NoError(t, err)
		light, err := decodeNodeLight(raw)
		require.NoError(t, err)
		require.Equal(t, loser.ID, light.ID)
		key := pendingNodeKey(loser.ID)
		require.NoError(t, b.pending.Set(key, raw, pebble.NoSync))
		_, err = b.rebuildNativeBridgeNode(t.Context(), loser.ID, "Django descriptor")
		require.ErrorIs(t, err, errInvalidRecord)

		count, err := b.RebuildDjangoDescriptor(t.Context(), receipts, rules)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
		got, err := b.pendingEdge(pendingEdgeKey(&moved))
		require.NoError(t, err)
		require.Equal(t, &moved, got)
		old, err := b.pendingEdge(pendingEdgeKey(edge))
		require.NoError(t, err)
		require.Nil(t, old)
		stored, err := pendingGet(b.pending, key, copyValue)
		require.NoError(t, err)
		require.Equal(t, raw, stored)
		return rebuildFrameworkCustodyRows(t, b)
	}

	require.False(t, rebuildfallbackaudit.Enabled())
	off := run()
	o := rebuildfallbackaudit.Start(nil)
	defer o.Stop()
	on := run()
	report := o.Stop()
	require.True(t, report.Invalid[rebuildfallbackaudit.V8])
	require.Zero(t, report.Counts[rebuildfallbackaudit.V8])
	require.Equal(t, off, on)
}

func TestRebuildFallbackAuditBareScopeCensusOverflow(t *testing.T) {
	const file = "a#tag.go"
	const owner = file + "::F"
	param := &graph.Node{ID: owner + "#param:x", Name: "x", Kind: graph.KindParam, FilePath: file}
	edge := &graph.Edge{From: owner, To: "unresolved::x", Kind: graph.EdgeReads, FilePath: file, Line: 1}
	moved := *edge
	moved.To = param.ID

	// A second, unrelated hash-path node tips the combined ID bytes over
	// the audit cap. Its primary row still fits Product's 16 MiB admission.
	const wideFile = "z#tag.go"
	const widePrefix = wideFile + "::"
	wide := &graph.Node{
		ID:       widePrefix + strings.Repeat("w", rebuildBareScopeAuditMaxIDBytes-len(widePrefix)),
		Kind:     graph.KindFunction,
		FilePath: wideFile,
	}
	wideKey := pendingNodeKey(wide.ID)
	wideRow, err := encodeNode(wide)
	require.NoError(t, err)
	require.LessOrEqual(t, len(wideKey)+len(wideRow), 16<<20)

	run := func() {
		b := newBuild(t, FullProfile)
		b.AddBatch([]*graph.Node{param}, []*graph.Edge{edge})
		require.NoError(t, b.pending.Set(wideKey, wideRow, pebble.NoSync))
		count, err := b.RebuildBareNameScope(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, count)
		got, err := b.pendingEdge(pendingEdgeKey(&moved))
		require.NoError(t, err)
		require.Equal(t, &moved, got)
		old, err := b.pendingEdge(pendingEdgeKey(edge))
		require.NoError(t, err)
		require.Nil(t, old)
	}

	require.False(t, rebuildfallbackaudit.Enabled())
	run() // Product saves the same complete edge without observation.
	o := rebuildfallbackaudit.Start(nil)
	defer o.Stop()
	run()
	report := o.Stop()
	require.True(t, report.Invalid[rebuildfallbackaudit.V10])
	require.Zero(t, report.Counts[rebuildfallbackaudit.V10])
}

func TestRebuildFallbackAuditBareScopeCensusIDLimit(t *testing.T) {
	const file = "a#tag.go"
	const owner = file + "::F"
	param := &graph.Node{ID: owner + "#param:x", Name: "x", Kind: graph.KindParam, FilePath: file}
	edge := &graph.Edge{From: owner, To: "unresolved::x", Kind: graph.EdgeReads, FilePath: file, Line: 1}
	moved := *edge
	moved.To = param.ID
	for _, tc := range []struct {
		name    string
		ids     int
		invalid bool
		hits    uint64
	}{
		{"exact_limit", 16_384, false, 1},
		{"one_over", 16_385, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			nodes := make([]*graph.Node, 0, tc.ids)
			nodes = append(nodes, param)
			for i := 1; i < tc.ids; i++ {
				nodes = append(nodes, &graph.Node{
					ID:       "z#tag.go::F" + strconv.Itoa(i),
					Kind:     graph.KindFunction,
					FilePath: "z#tag.go",
				})
			}
			b.AddBatch(nodes, []*graph.Edge{edge})
			o := rebuildfallbackaudit.Start(nil)
			defer o.Stop()
			count, err := b.RebuildBareNameScope(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, count)
			got, err := b.pendingEdge(pendingEdgeKey(&moved))
			require.NoError(t, err)
			require.Equal(t, &moved, got)
			report := o.Stop()
			require.Equal(t, tc.invalid, report.Invalid[rebuildfallbackaudit.V10])
			require.Equal(t, tc.hits, report.Counts[rebuildfallbackaudit.V10])
		})
	}
}
