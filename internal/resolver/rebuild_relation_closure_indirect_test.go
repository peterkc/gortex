package resolver

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildRelationClosureObserverChannel(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		rawFieldKind             graph.EdgeKind
		unresolved, fieldPending bool
	}{
		{name: "conditional resolved raw registration", rawFieldKind: graph.EdgeAccessesField},
		{name: "stock shaped unresolved registrar", rawFieldKind: graph.EdgeReads, unresolved: true},
		{name: "stock shaped field settles later", rawFieldKind: graph.EdgeReads, unresolved: true, fieldPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := rebuildEventNode("reg.ts", "subscribe", "typescript", "registrar")
			disp := rebuildEventNode("dispatch.ts", "notify", "typescript", "sink")
			cb := rebuildEventNode("callback.ts", "handle", "typescript", "sink")
			wrong := rebuildEventNode("wrong.ts", "inspect", "typescript", "sink")
			unrelated := rebuildEventNode("unrelated.ts", "notifyElsewhere", "typescript", "foreign")
			field := &graph.Node{ID: "state.ts::listeners", Name: "listeners", FilePath: "state.ts", Kind: graph.KindField, Language: "typescript"}
			caller := rebuildEventNode("mount.vue", "mount", "vue", "caller")
			call := &graph.Edge{From: caller.ID, To: reg.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 4}
			ref := &graph.Edge{From: caller.ID, To: cb.ID, Kind: graph.EdgeReferences, FilePath: caller.FilePath, Line: 4}
			if tc.unresolved {
				// Vue delegates script Calls and uses the unclassified native lookup.
				call.To = "unresolved::subscribe"
				caller.WorkspaceID = cb.WorkspaceID
				// Use a local callback rather than assuming prebound cross-file refs.
				local := rebuildEventNode(caller.FilePath, "localHandle", "vue", cb.WorkspaceID)
				ref.To = local.ID
				cb = local
			}
			access := func(n *graph.Node) *graph.Edge {
				to := field.ID
				if tc.fieldPending {
					to = "unresolved::*.listeners"
				}
				return &graph.Edge{From: n.ID, To: to, Kind: tc.rawFieldKind, FilePath: n.FilePath, Line: 2,
					Meta: map[string]any{"receiver_type": "State"}}
			}
			registrations := []*graph.Node{caller}
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(reg.FilePath, reg.Language, []*graph.Node{reg}, access(reg)),
				rebuildEventFacts(disp.FilePath, disp.Language, []*graph.Node{disp}, access(disp)),
				rebuildEventFacts(wrong.FilePath, wrong.Language, []*graph.Node{wrong}, access(wrong)),
				rebuildEventFacts(field.FilePath, field.Language, []*graph.Node{field}),
				rebuildEventFacts(unrelated.FilePath, unrelated.Language, []*graph.Node{unrelated}),
			}
			if tc.unresolved {
				registrations = append(registrations, cb)
			} else {
				facts = append(facts, rebuildEventFacts(cb.FilePath, cb.Language, []*graph.Node{cb}))
			}
			facts = append(facts, rebuildEventFacts(caller.FilePath, caller.Language, registrations, call, ref))

			// Native consumes edges after main linking and field capability synthesis.
			native := graph.New()
			for _, f := range facts {
				for _, n := range f.Nodes {
					native.AddNode(n)
				}
			}
			for _, n := range []*graph.Node{reg, disp, wrong} {
				native.AddEdge(&graph.Edge{From: n.ID, To: field.ID, Kind: graph.EdgeAccessesField, FilePath: n.FilePath, Line: 2})
			}
			settled := *call
			settled.To = reg.ID
			native.AddEdge(&settled)
			native.AddEdge(ref)
			require.Equal(t, 1, ResolveObserverChannelCalls(native))
			require.NotNil(t, observerChannelEdgeBetween(native, disp.ID, cb.ID))

			scopes, rows := sealRebuildIndirectClosure(t, facts, SynthObserverChannel)
			disabled, baseline := sealRebuildIndirectClosure(t, facts, SynthGRPCStub)
			require.Equal(t, baseline, rows)
			require.NoError(t, disabled("typescript", disp.FilePath))
			requireIndirectScope(t, scopes, disp.FilePath, "typescript", "vue", "held-scope")
			if !tc.unresolved {
				requireIndirectScope(t, scopes, cb.FilePath, "typescript", "vue", "held-endpoint")
			}
			require.NoError(t, scopes("typescript", wrong.FilePath))
			require.NoError(t, scopes("typescript", unrelated.FilePath))
		})
	}
}

func TestRebuildRelationClosureObserverRegistrationBridge(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthObserverChannel})
	require.NoError(t, err)
	reg := rebuildEventNode("r.ts", "subscribe", "typescript", "reg")
	field := &graph.Node{ID: "channel.ts::listeners", Kind: graph.KindField}
	for _, tc := range []struct {
		name, to, seed string
		target         *graph.Node
	}{
		{"resolved", reg.ID, "observer-channel:registrar-id\x00" + reg.ID, reg},
		{"unresolved", "unresolved::*.subscribe", "observer-channel:registrar-name\x00subscribe", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &graph.Edge{From: "mount.vue::mount", To: tc.to, Kind: graph.EdgeCalls}
			var seeds []string
			require.NoError(t, rebuildRelationIndirectEdge(func(kind store_pebble.RebuildRelationClosure, token string) error {
				require.Equal(t, store_pebble.RebuildRelationPass, kind)
				seeds = append(seeds, token)
				return nil
			}, call, nil, tc.target, true, selection))
			require.Equal(t, []string{tc.seed}, seeds)
			access := &graph.Edge{From: reg.ID, To: field.ID, Kind: graph.EdgeWrites}
			var outputs []string
			require.NoError(t, rebuildRelationIndirectBridge(func(input store_pebble.RebuildRelationClosure, token string, output store_pebble.RebuildRelationClosure, key string) error {
				require.Equal(t, store_pebble.RebuildRelationPass, input)
				require.Equal(t, store_pebble.RebuildRelationPass, output)
				if slices.Contains(seeds, token) {
					outputs = append(outputs, key)
				}
				return nil
			}, access, reg, field, selection))
			require.Equal(t, []string{"observer-channel:field\x00" + field.ID}, outputs)
		})
	}
}

func TestRebuildRelationClosureGodotAutoload(t *testing.T) {
	for _, tc := range []struct {
		name, manifestLang, scriptLang, deferred string
	}{
		{"stock held manifest and script", "godot_project", "gdscript", "godot_project"},
		{"conditional selected manifest", "typescript", "gdscript", "gdscript"},
		{"conditional selected script", "godot_project", "typescript", "godot_project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts, call, member := rebuildGodotAutoloadFacts()
			decl := facts[0].Nodes[0]
			facts[0].EffectiveLanguage = tc.manifestLang
			facts[0].Edges = []*graph.Edge{{From: decl.ID, To: "unresolved::import::src/Clock.gd", Kind: graph.EdgeImports, FilePath: decl.FilePath, Line: 2}}
			facts[1].EffectiveLanguage = tc.scriptLang
			for _, tc := range []struct {
				file, receiver, target string
				kind                   graph.EdgeKind
			}{
				{"other.go", "NotAutoload", call.To, graph.EdgeCalls},
				{"settled.go", "Clock", "settled.go::tick", graph.EdgeCalls},
				{"noncall.go", "Clock", call.To, graph.EdgeReads},
			} {
				n := rebuildEventNode(tc.file, "tick", "go", "")
				e := &graph.Edge{From: n.ID, To: tc.target, Kind: tc.kind, FilePath: tc.file, Line: 2, Meta: map[string]any{"receiver_type": tc.receiver}}
				facts = append(facts, rebuildEventFacts(tc.file, "go", []*graph.Node{n}, e))
			}
			native := graph.New()
			for _, f := range facts {
				for _, n := range f.Nodes {
					native.AddNode(n)
				}
				for _, raw := range f.Edges {
					e := *raw
					e.Meta = maps.Clone(raw.Meta)
					native.AddEdge(&e)
				}
			}
			require.Equal(t, 1, ResolveGDScriptAutoloads(native))
			require.Equal(t, member.ID, native.GetOutEdges(call.From)[0].To)

			scopes, rows := sealRebuildIndirectClosure(t, facts, SynthGodotAutoload)
			requireIndirectScope(t, scopes, call.FilePath, "go", tc.deferred, "held-scope")
			if tc.scriptLang == "typescript" {
				requireIndirectScope(t, scopes, member.FilePath, "typescript", "godot_project", "held-scope")
			}
			for _, file := range []string{"other.go", "settled.go", "noncall.go"} {
				require.NoError(t, scopes("go", file))
			}
			disabled, baseline := sealRebuildIndirectClosure(t, facts, SynthGRPCStub)
			require.NoError(t, disabled("go", call.FilePath))
			require.Equal(t, baseline, rows)
		})
	}
}

func TestRebuildRelationClosureGodotMemberProjection(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthGodotAutoload})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, language string
		kind           graph.NodeKind
		want           []string
	}{
		{"method", "gdscript", graph.KindMethod, []string{
			"godot-autoload:script\x00game/src/Clock.gd", "godot-autoload:script\x00src/Clock.gd", "godot-autoload:script\x00Clock.gd",
		}},
		{"wrong language", "typescript", graph.KindMethod, nil},
		{"wrong role", "gdscript", graph.KindType, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &graph.Node{ID: "game/src/Clock.gd::tick", Name: "tick", Language: tc.language, Kind: tc.kind}
			var got []string
			require.NoError(t, rebuildRelationIndirectNode(func(kind store_pebble.RebuildRelationClosure, token string) error {
				require.Equal(t, store_pebble.RebuildRelationPass, kind)
				got = append(got, token)
				return nil
			}, n, true, selection))
			require.Equal(t, tc.want, got)
		})
	}
}

func requireIndirectScope(t *testing.T, read func(string, string) error, file, language, deferred, cause string) {
	t.Helper()
	var missing *store_pebble.ErrLinksNotAvailable
	require.ErrorAs(t, read(language, file), &missing)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{
		FilePath: file, SupportedLanguage: language, DeferredLanguage: deferred, Cause: cause, Count: 1,
	}}, missing.Affected)
}

func sealRebuildIndirectClosure(t *testing.T, facts []store_pebble.ParseFacts, pass string) (func(string, string) error, rebuildEventRows) {
	t.Helper()
	ctx := t.Context()
	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	var deferred []string
	var files []store_pebble.ManifestFile
	keep := func(string) (bool, error) { return true, nil }
	for _, f := range facts {
		file, language := f.File.FilePath, f.EffectiveLanguage
		files = append(files, store_pebble.ManifestFile{Path: file, Language: language, Kind: 'f'})
		if store_pebble.RebuildLinkedExtractor(language) {
			require.NoError(t, b.AddParsedFileSelected("", f, keep, true))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", f, keep))
			deferred = append(deferred, language)
		}
	}
	slices.Sort(deferred)
	deferred = slices.Compact(deferred)
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), files, store_pebble.Witness{
		Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
	}, incarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	fileGraph, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, incarnation)
	require.NoError(t, err)
	base, err := b.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, fileGraph)
	require.NoError(t, err)

	selection, err := NewFrameworkSynthesizerSelection([]string{pass})
	require.NoError(t, err)
	before := rebuildEventSavedRows(t, b)
	_, err = b.MarkRebuildRelationClosures(ctx, deferred, store_pebble.RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit) error {
			return rebuildRelationIndirectNode(emit, n, held, selection)
		},
		Edge: func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, _ store_pebble.RebuildRelationClosureSeed) error {
			return rebuildRelationIndirectEdge(emit, e, source, target, held, selection)
		},
		Bridge: func(e *graph.Edge, source, target *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
			return rebuildRelationIndirectBridge(bridge, e, source, target, selection)
		},
	})
	require.NoError(t, err)
	require.Equal(t, before, rebuildEventSavedRows(t, b))
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
	rows := rebuildEventSavedRows(t, b)
	relations, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	snap := head.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	return func(language, file string) error {
		return snap.RequireRelationCoverageContext(ctx, []string{language}, []string{file})
	}, rows
}
