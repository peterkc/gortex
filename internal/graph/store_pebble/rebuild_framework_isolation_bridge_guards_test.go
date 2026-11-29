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
	t.Run("lost marker has no candidate cohort", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		p := rebuildBridgeIsolation{rebuildFrameworkIsolation: rebuildFrameworkIsolation{b: b, cause: "rn-bridge"}, names: rebuildRNNames}
		method := &graph.Node{ID: "other::create", Kind: graph.KindMethod, Name: "create", FilePath: "other.java", Language: "java",
			Meta: map[string]any{"rn_module": "Other", "rn_method": "create"}}
		require.NoError(t, p.offer(method, "java"))
		require.NoError(t, p.lostSite(ctx, marker, pendingEdgeKey(marker)))
		// Without the cohort guard there is no edge to mark, but the
		// observer still writes a spurious uncertain-predecessor row.
		found, err := rebuildGuardHasPrefix(ctx, b.pending, rebuildRNKey('u'))
		require.NoError(t, err)
		require.False(t, found)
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

// Low-level receipt custody fixture: a synthetic held receipt records an edge
// at another file's site. Both receipts claim exactly the same raw key; the
// held non-marker payload comes first. This is not a stock extractor fixture.
func TestRebuildBridgeIsolationHeldFirstPayload(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	caller := &graph.Node{ID: "caller.ts::run", Name: "run", Kind: graph.KindFunction, FilePath: "caller.ts", Language: "typescript"}
	method := &graph.Node{ID: "native.java::create", Name: "create", Kind: graph.KindMethod, FilePath: "native.java", Language: "java",
		Meta: map[string]any{"rn_module": "Calendar", "rn_method": "create"}}
	marker := &graph.Edge{From: caller.ID, To: "unresolved::rn::Calendar::create", Kind: graph.EdgeCalls, FilePath: "site.ts", Line: 4,
		Meta: map[string]any{"via": "rn.native", "rn_module": "Calendar", "rn_method": "create"}}
	nonMarker := *marker
	nonMarker.Meta = nil
	held := ParseFacts{File: graph.FileMetaRow{FilePath: method.FilePath, NodeCount: 1}, EffectiveLanguage: "java", Nodes: []*graph.Node{method}, Edges: []*graph.Edge{&nonMarker}}
	selected := ParseFacts{File: graph.FileMetaRow{FilePath: marker.FilePath, NodeCount: 1}, EffectiveLanguage: "typescript",
		Nodes: []*graph.Node{{ID: marker.FilePath, Name: marker.FilePath, FilePath: marker.FilePath, Kind: graph.KindFile, Language: "typescript"}}, Edges: []*graph.Edge{marker}}
	keep := func(string) (bool, error) { return true, nil }
	callerFacts := ParseFacts{File: graph.FileMetaRow{FilePath: caller.FilePath, NodeCount: 1},
		EffectiveLanguage: "typescript", Nodes: []*graph.Node{caller}}
	require.NoError(t, b.AddParsedFileSelected("", callerFacts, keep, true))
	require.NoError(t, b.AddRebuildDeferredFile("", held, keep))
	require.NoError(t, b.AddParsedFileSelected("", selected, keep, true))
	key := pendingEdgeKey(marker)
	require.Equal(t, key, pendingEdgeKey(&nonMarker))
	owner, err := pendingGet(b.pending, rebuildHoldoutKey('e', key), copyValue)
	require.NoError(t, err)
	require.Equal(t, held.File.FilePath, string(owner))
	live, err := b.pendingEdge(key)
	require.NoError(t, err)
	require.NotNil(t, live)
	require.False(t, rebuildFrameworkBridgeMarker(live))
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	live, err = b.pendingEdge(key)
	require.NoError(t, err)
	require.Nil(t, live)
	found, err := rebuildGuardHasPrefix(ctx, b.pending, rebuildHoldoutKey('f', nil))
	require.NoError(t, err)
	require.False(t, found)
	receipts := func(yield func(ParseFacts, error) bool) {
		if yield(callerFacts, nil) {
			yield(selected, nil)
		}
	}
	require.NoError(t, b.MarkRebuildBridgeIsolation(ctx, receipts, false, true, nil, func(file string) string {
		switch file {
		case caller.FilePath, marker.FilePath:
			return "typescript"
		case method.FilePath:
			return "java"
		default:
			return ""
		}
	}))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage([]string{"java"}))
	_, err = b.prepareIsolationScopes(ctx)
	require.NoError(t, err)
	var scopes []RebuildIsolationAffectedScope
	require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
		scope, err := decodeIsolationScope(r.key, r.value)
		scopes = append(scopes, scope)
		return err
	}))
	require.Equal(t, []RebuildIsolationAffectedScope{{FilePath: caller.FilePath, SupportedLanguage: "typescript", DeferredLanguage: "java", Cause: "held-endpoint", Count: 1}}, scopes)
}
