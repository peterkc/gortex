package store_pebble

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"iter"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

// The actual store chooser and receipt-checked writer own this contract.
// Supply the small rebind rules at their normal callback boundary, not a
// synthetic ObserveEdge or SetLink. Resolver callback semantics are covered
// separately by TestRebuildFallbackAuditDjango and TestRebuildFallbackAuditGRPC.
func TestRebuildFallbackV8DjangoPublication(t *testing.T) {
	const file = "query.py"
	caller := &graph.Node{ID: file + "::call", Name: "call", Kind: graph.KindFunction, FilePath: file, Language: "python", Meta: map[string]any{"receiver": "QuerySet"}}
	class := &graph.Node{ID: file + "::QuerySet", Name: "QuerySet", Kind: graph.KindType, FilePath: file, Language: "python", Meta: map[string]any{"django_iterable_class": "Custom"}}
	winner := &graph.Node{ID: file + "::A.__iter__", Name: "__iter__", Kind: graph.KindMethod, FilePath: file, Language: "python", Meta: map[string]any{"receiver": "Custom"}}
	loser := *winner
	loser.ID = file + "::Z.__iter__"
	raw := &graph.Edge{From: caller.ID, Kind: graph.EdgeCalls, To: "unresolved::_iterable_class", FilePath: file, Line: 7}
	want := *raw
	want.To, want.Origin, want.Confidence = winner.ID, graph.OriginASTInferred, 0.7
	facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: 4}, EffectiveLanguage: "python", Nodes: []*graph.Node{caller, class, winner, &loser}, Edges: []*graph.Edge{raw}}
	checkFallbackV8Publication(t, facts, &want, func(t *testing.T, b *BuildStore, receipts iter.Seq2[ParseFacts, error]) {
		count, err := b.RebuildDjangoDescriptor(t.Context(), receipts, RebuildDjangoRules{
			ClaimsTo: func(to string) bool { return to == "unresolved::_iterable_class" },
			Rebind: func(e *graph.Edge, target string) {
				e.To, e.Origin, e.Confidence = target, graph.OriginASTInferred, 0.7
			},
			DefaultClass: "ModelIterable",
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
	})
}

func TestRebuildFallbackV8GRPCPublication(t *testing.T) {
	const file = "pkg/rpc.go"
	caller := &graph.Node{ID: file + "::Call", Name: "Call", Kind: graph.KindFunction, FilePath: file, Language: "go"}
	owner := &graph.Node{ID: file + "::aServer", Name: "server", Kind: graph.KindType, FilePath: file, Language: "go"}
	second := *owner
	second.ID = file + "::zServer"
	handler := &graph.Node{ID: file + "::aServer.Hello", Name: "Hello", Kind: graph.KindMethod, FilePath: file, Language: "go"}
	reg := &graph.Edge{From: caller.ID, Kind: graph.EdgeCalls, To: "unresolved::RegisterGreeterServer", FilePath: file, Line: 4, Meta: map[string]any{"grpc_register_service": "Greeter", "grpc_register_impl": "server"}}
	member := &graph.Edge{From: handler.ID, Kind: graph.EdgeMemberOf, To: owner.ID, FilePath: file, Line: 1}
	raw := &graph.Edge{From: caller.ID, Kind: graph.EdgeCalls, To: "unresolved::Hello", FilePath: file, Line: 7, Meta: map[string]any{"via": "grpc.stub", "grpc_service": "Greeter", "grpc_method": "Hello"}}
	want := *raw
	want.To, want.Origin, want.Confidence = handler.ID, graph.OriginASTResolved, 0.9
	want.Meta = map[string]any{"via": "grpc.stub", "grpc_service": "Greeter", "grpc_method": "Hello", "grpc_resolution": graph.OriginASTResolved}
	facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: 4}, EffectiveLanguage: "go", Nodes: []*graph.Node{caller, owner, &second, handler}, Edges: []*graph.Edge{raw, reg, member}}
	checkFallbackV8Publication(t, facts, &want, func(t *testing.T, b *BuildStore, receipts iter.Seq2[ParseFacts, error]) {
		stats, err := b.RebuildGRPC(t.Context(), nil, receipts, func(e *graph.Edge, _, _, target, origin string) bool {
			if e.To == target {
				return false
			}
			e.To, e.Origin, e.Confidence = target, origin, 0.9
			e.Meta["grpc_resolution"] = origin
			return true
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, stats.Moves)
		require.Equal(t, stats.Stubs, stats.Resolved)
	})
}

// The same proposed output is published in both cases. Without the stationary
// row the mover writes it; with the stationary row the proposal loses. Only
// the former may contribute one exact V8 row. Compare all physical graph rows
// across modes and across the two independently prepared receipt sets.
func checkFallbackV8Publication(t *testing.T, facts ParseFacts, want *graph.Edge, run func(*testing.T, *BuildStore, iter.Seq2[ParseFacts, error])) {
	t.Helper()
	expected := []*graph.Edge{want}
	expected = append(expected, facts.Edges[1:]...)
	var acceptedRows []row
	for _, stationary := range []bool{false, true} {
		t.Run(fmt.Sprintf("stationary=%t", stationary), func(t *testing.T) {
			var off []row
			for _, on := range []bool{false, true} {
				t.Run(fmt.Sprintf("exact=%t", on), func(t *testing.T) {
					require.False(t, rebuildfallbackaudit.Enabled())
					var o *rebuildfallbackaudit.Observer
					if on {
						o = rebuildfallbackaudit.StartExact(nil)
						defer o.Stop()
					}
					input := facts
					input.Edges = append([]*graph.Edge(nil), facts.Edges...)
					if stationary {
						input.Edges = append(input.Edges, want)
					}
					b, head, base := fallbackV8FileGraph(t, input)
					run(t, b, func(yield func(ParseFacts, error) bool) { yield(input, nil) })
					tables, err := b.PrepareRelations(t.Context(), t.TempDir(), base, nil)
					require.NoError(t, err)
					_, err = head.PublishStage(t.Context(), tables)
					require.NoError(t, err)
					owner := stageRead(t, head)
					require.ElementsMatch(t, expected, owner.AllEdges())
					require.ElementsMatch(t, facts.Nodes, owner.AllNodes())
					require.NoError(t, owner.ReadError())
					rows := relationsSavedRows(t, owner)
					if !on {
						off = rows
						if !stationary {
							acceptedRows = rows
						} else {
							require.Equal(t, acceptedRows, rows)
						}
						return
					}
					require.Equal(t, off, rows)
					marks, ok := finishFallbackEdgeFixture(o)
					require.True(t, ok)
					count := 1
					if stationary {
						count = 0
					}
					require.Len(t, marks, count)
					// Both paths actually proposed the fallback. The stationary
					// case is a writer loser, not an absent chooser event.
					require.EqualValues(t, 1, o.Stop().Counts[rebuildfallbackaudit.V8])
					if stationary {
						return
					}
					require.Equal(t, []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V8}, marks[0].Links)
					require.Empty(t, marks[0].Fields)
					key := outEdgeKey(want, edgeIdentity(want))
					require.Equal(t, hex.EncodeToString(key), marks[0].Key)
					matches := 0
					for _, r := range rows {
						if string(r.key) == string(key) {
							matches++
							require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(r.value)), marks[0].SHA256)
						}
					}
					require.Equal(t, 1, matches)
				})
			}
		})
	}
}

func fallbackV8FileGraph(t *testing.T, facts ParseFacts) (*BuildStore, *Head, FileGraphBase) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	b, err := OpenBuild(filepath.Join(dir, "working"), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	head, err := OpenHead(filepath.Join(dir, "head"), testHeadIncarnation, FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	file := ManifestFile{Path: facts.File.FilePath, Language: facts.EffectiveLanguage, Kind: 'f', Content: HeadDigest{3}, Extractor: HeadDigest{4}}
	w := Witness{Input: HeadDigest{1}, Recipe: HeadDigest{2}, Profile: FullProfile, Stage: StageManifest}
	manifest, err := PrepareManifest(ctx, t.TempDir(), []ManifestFile{file}, w, testHeadIncarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	require.NoError(t, b.AddParsedFile("", facts))
	stage, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, testHeadIncarnation)
	require.NoError(t, err)
	base, err := b.RetainFileGraph(ctx, stage)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, stage)
	require.NoError(t, err)
	return b, head, base
}
