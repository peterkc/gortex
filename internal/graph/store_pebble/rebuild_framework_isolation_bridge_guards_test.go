package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildBridgeIsolationMarkerGuards(t *testing.T) {
	ctx := t.Context()
	marker := &graph.Edge{From: "caller", To: "placeholder", Kind: graph.EdgeCalls, FilePath: "site.ts", Line: 4,
		Meta: map[string]any{"via": "rn.native", "rn_module": "Calendar", "rn_method": "create"}}
	t.Run("held key differs from payload", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		other := *marker
		other.Line++
		require.NoError(t, b.captureRebuildFrameworkHeldMarker(marker, pendingEdgeKey(&other), []string{"java"}))
		p := rebuildBridgeIsolation{rebuildFrameworkIsolation: rebuildFrameworkIsolation{b: b}}
		err := p.heldMarkers(ctx)
		require.ErrorIs(t, err, errInvalidRecord)
		require.ErrorContains(t, err, "framework held marker identity")
	})
	t.Run("indexed live marker disappears before replay", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		method := &graph.Node{ID: "method", Kind: graph.KindMethod, Name: "create", Language: "typescript", FilePath: "method.ts", Meta: marker.Meta}
		b.AddBatch([]*graph.Node{method}, []*graph.Edge{marker})
		receipts := func(yield func(ParseFacts, error) bool) {
			require.NoError(t, b.pending.Delete(pendingEdgeKey(marker), pebble.NoSync))
			yield(ParseFacts{EffectiveLanguage: "typescript", File: graph.FileMetaRow{FilePath: marker.FilePath}, Edges: []*graph.Edge{marker}}, nil)
		}
		err := b.MarkRebuildBridgeIsolation(ctx, receipts, false, false, []string{"java"}, func(string) string { return "typescript" })
		require.ErrorIs(t, err, errInvalidRecord)
		require.ErrorContains(t, err, "framework isolation lost bridge marker")
	})
}

// Built-in JS/TS marker emission requires a function node, so a dangling
// ordinary caller cannot pass Relations sealing. Still exercise the observer's
// ability to attribute the recorder on incomplete private input.
func TestRebuildBridgeIsolationMissingCallerRecorder(t *testing.T) {
	for _, expo := range []bool{false, true} {
		name, deferred := "RN", "java"
		if expo {
			name, deferred = "Expo", "swift"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			b := newBuild(t, FullProfile)
			marker := &graph.Edge{From: "ordinary-caller-id", To: "unresolved::rn::Calendar::create", Kind: graph.EdgeCalls, FilePath: "first.ts", Line: 17,
				Meta: map[string]any{"via": "rn.native", "rn_module": "Calendar", "rn_method": "create"}}
			method := &graph.Node{ID: "native.txt::create", Name: "create", Kind: graph.KindMethod, FilePath: "native.txt", Language: deferred,
				Meta: map[string]any{"rn_module": "Calendar", "rn_method": "create", "expo_module": "Calendar", "expo_method": "create"}}
			held := ParseFacts{File: graph.FileMetaRow{FilePath: method.FilePath, NodeCount: 1}, EffectiveLanguage: deferred, Nodes: []*graph.Node{method}}
			selected := ParseFacts{File: graph.FileMetaRow{FilePath: marker.FilePath, NodeCount: 1}, EffectiveLanguage: "typescript",
				Nodes: []*graph.Node{{ID: marker.FilePath, Name: marker.FilePath, FilePath: marker.FilePath, Kind: graph.KindFile, Language: "typescript"}}, Edges: []*graph.Edge{marker}}
			keep := func(string) (bool, error) { return true, nil }
			require.NoError(t, b.AddRebuildDeferredFile("", held, keep))
			require.NoError(t, b.AddParsedFileSelected("", selected, keep, true))
			require.NoError(t, b.IsolateRebuildLinks(ctx))
			caller, err := b.RebuildView().Node(ctx, marker.From)
			require.NoError(t, err)
			require.Nil(t, caller)
			receipts := func(yield func(ParseFacts, error) bool) { yield(selected, nil) }
			require.NoError(t, b.MarkRebuildBridgeIsolation(ctx, receipts, expo, false, []string{deferred}, func(file string) string {
				if file == marker.FilePath {
					return selected.EffectiveLanguage
				}
				return ""
			}))
			require.NoError(t, b.RestoreRebuildDeclarations(ctx))
			require.NoError(t, b.CheckRebuildIsolationCoverage([]string{deferred}))
			_, err = b.prepareIsolationScopes(ctx)
			require.NoError(t, err)
			var scopes []RebuildIsolationAffectedScope
			require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
				scope, err := decodeIsolationScope(r.key, r.value)
				scopes = append(scopes, scope)
				return err
			}))
			require.Equal(t, []RebuildIsolationAffectedScope{{FilePath: marker.FilePath, SupportedLanguage: "typescript", DeferredLanguage: deferred, Cause: "held-endpoint", Count: 1}}, scopes)
		})
	}
}
