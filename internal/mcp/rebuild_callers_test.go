package mcp

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
	"go.uber.org/zap"
)

func publishMVPCallerFixture(t *testing.T, nodes []*graph.Node, edges []*graph.Edge, marker byte, stop store_pebble.Stage, deferred []string) *rebuildProfileFixture {
	t.Helper()
	return publishMVPCallerFixtureWithManifest(t, nodes, edges, marker, stop, deferred, nil)
}

func publishMVPCallerFixtureWithManifest(t *testing.T, nodes []*graph.Node, edges []*graph.Edge, marker byte, stop store_pebble.Stage, deferred []string, manifest []store_pebble.ManifestFile) *rebuildProfileFixture {
	t.Helper()
	return publishMVPCallerFixtureForProfile(t, store_pebble.DefaultProfile, nodes, edges, marker, stop, deferred, manifest)
}

func publishMVPCallerFixtureForProfile(t *testing.T, profile store_pebble.Profile, nodes []*graph.Node, edges []*graph.Edge, marker byte, stop store_pebble.Stage, deferred []string, manifest []store_pebble.ManifestFile) *rebuildProfileFixture {
	t.Helper()
	ctx := t.Context()
	f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: profile}
	f.reopen(t)
	worker, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), f.profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	byFile := map[string][]*graph.Node{}
	for _, n := range nodes {
		byFile[n.FilePath] = append(byFile[n.FilePath], n)
	}
	defaultManifest := manifest == nil
	for path, fileNodes := range byFile {
		var fileEdges []*graph.Edge
		for _, e := range edges {
			if e.FilePath == path {
				fileEdges = append(fileEdges, e)
			}
		}
		language := fileNodes[0].Language
		require.NoError(t, worker.AddParsedFile(fileNodes[0].RepoPrefix, store_pebble.ParseFacts{
			EffectiveLanguage: language, File: graph.FileMetaRow{FilePath: path, NodeCount: len(fileNodes)},
			Nodes: fileNodes, Edges: fileEdges,
		}))
		if defaultManifest {
			manifest = append(manifest, store_pebble.ManifestFile{Path: path, Kind: 'f', Language: language})
		}
	}
	tables, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifest, store_pebble.Witness{
		Input: store_pebble.HeadDigest{marker}, Recipe: store_pebble.HeadDigest{3}, Stage: store_pebble.StageManifest, Profile: f.profile,
		PlatformCatalogRevision: graph.PlatformCatalogRevision,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	f.publish(t, tables)
	fileGraph, err := worker.PrepareFileGraph(ctx, t.TempDir(), tables.Witness, tables.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	f.publish(t, fileGraph)
	if stop == store_pebble.StageFileGraph {
		return f
	}
	require.NoError(t, worker.CheckRebuildIsolationCoverage(deferred))
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), base, func(path string) string {
		if rows := byFile[path]; len(rows) > 0 {
			return rows[0].Language
		}
		return ""
	})
	require.NoError(t, err)
	if stop == store_pebble.StageRelations {
		f.publish(t, relations)
		return f
	}
	// Publication consumes the stage paths; Contracts needs the retained links.
	retained, err := worker.RetainRelations(ctx, base, relations)
	require.NoError(t, err)
	f.publish(t, relations)
	contracts, err := worker.PrepareContracts(ctx, t.TempDir(), retained, func(func(store_pebble.RebuildContractBatch, error) bool) {}, store_pebble.ContractCoverage{})
	require.NoError(t, err)
	f.publish(t, contracts)
	return f
}

func mvpCallerHeadID(t *testing.T, f *rebuildProfileFixture) string {
	t.Helper()
	id, _ := readPilotPublicationSidecar(t, f.path)
	return id
}

func TestRebuildMVPCallersScopeAndPublication(t *testing.T) {
	native, nodes, edges := newNativeCallersBudgetFixture(t)
	pinned, _, _ := newNativeCallersBudgetFixture(t)
	args := map[string]any{"id": nativeCallersSeedID, "format": "json", "max_bytes": 0, "exclude_tests": true}
	f := publishMVPCallerFixture(t, nodes, edges, 20, store_pebble.StageContracts, nil)
	selected := f
	nextEdges := []*graph.Edge{edges[0]}
	changed := *edges[0]
	changed.Line++
	nextEdges[0] = &changed
	next := publishMVPCallerFixture(t, nodes, nextEdges, 21, store_pebble.StageContracts, nil)
	oldID, newID := mvpCallerHeadID(t, f), mvpCallerHeadID(t, next)
	require.NotEqual(t, oldID, newID)
	pinned.pinRebuildAllowsPilot = true
	pinned.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		snap := selected.head.OpenSnapshotWithPublicationID()
		selected = next
		return (RebuildSnapshotPin{Snapshot: snap}).WithPilotAdmission(), nil
	}
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, callToolFrame(t, native, t.Context(), "get_callers", args), false)), &want))
	got := rebuildWireJSON(t, pinned, "get_callers", args, false)
	require.Equal(t, oldID, got["freshness"].(map[string]any)["head_id"], "the selected lease changed before render")
	delete(got, "freshness")
	delete(got, "index")
	require.Equal(t, want, got, "the direct pinned reply must match the independent Native control")
	next.reopen(t)
	const sid = "mvp-callers-facade"
	pinned.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
	fa := map[string]any{"operation": "callers", "target": map[string]any{"symbol": nativeCallersSeedID}, "output": map[string]any{"format": "json", "max_bytes": 0}}
	ctx := WithSessionID(t.Context(), sid)
	frame := callToolFrame(t, pinned, ctx, "relations", fa)
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, false)), &got))
	require.Equal(t, newID, got["freshness"].(map[string]any)["head_id"])
	require.EqualValues(t, changed.Line, got["edges"].([]any)[0].(map[string]any)["line"])
}

func TestRebuildMVPCallersD61IncomingOrder(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	const (
		file   = "d61.ts"
		seed   = file + "::seed"
		first  = file + "::first"
		second = file + "::second"
	)
	nodes := []*graph.Node{
		{ID: seed, Kind: graph.KindFunction, Name: "seed", FilePath: file, StartLine: 1, Language: "typescript"},
		{ID: first, Kind: graph.KindFunction, Name: "first", FilePath: file, StartLine: 29, Language: "typescript"},
		{ID: second, Kind: graph.KindFunction, Name: "second", FilePath: file, StartLine: 4, Language: "typescript"},
	}
	edges := []*graph.Edge{
		{From: second, To: seed, Kind: graph.EdgeCalls, FilePath: file, Line: 5, Origin: graph.OriginASTResolved, Confidence: 1},
		{From: first, To: seed, Kind: graph.EdgeCalls, FilePath: file, Line: 30, Origin: graph.OriginASTResolved, Confidence: 1},
	}
	// D61's incoming key ends with kind and the first 16 BLAKE3 bytes
	// (store_pebble/keys.go and walk.go). No field has a NUL, and the
	// lower hash is on the later line so page sorting cannot mask the check.
	identity := func(e *graph.Edge) [16]byte {
		prefix := strings.Join([]string{e.From, string(e.Kind), e.To, e.FilePath, ""}, "\x00\x00")
		key := binary.BigEndian.AppendUint64([]byte(prefix), uint64(e.Line)^(1<<63))
		sum := blake3.Sum256(append(key, e.Origin+"\x00\x00"...))
		return [16]byte(sum[:16])
	}
	a, b := identity(edges[1]), identity(edges[0])
	require.Less(t, string(a[:]), string(b[:]), "Native insertion order must oppose D61")

	newNative := func(incoming []*graph.Edge) *Server {
		g := graph.New()
		for _, n := range nodes {
			row := *n
			g.AddNode(&row)
		}
		for _, e := range incoming {
			row := *e
			g.AddEdge(&row)
		}
		return NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	}
	// exclude_tests uses Native's ordinary Go walk. The seed plus two
	// callers stay below limit, so neither walk sorts for capped admission.
	args := map[string]any{"id": seed, "format": "json", "max_bytes": 0, "exclude_tests": true, "depth": 1, "limit": 4}
	call := func(s *Server) string {
		return rebuildWireText(t, callToolFrame(t, s, t.Context(), "get_callers", args), false)
	}
	native := newNative(edges)
	original := call(native)
	forced := call(newNative([]*graph.Edge{edges[1], edges[0]}))
	var want map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(original), &want))
	require.Equal(t, "3", string(want["total_nodes"]))
	require.Equal(t, "2", string(want["total_edges"]))
	require.Equal(t, "false", string(want["truncated"]))
	// Swap the two whole wire rows, preserving membership and all other bytes.
	swap := func(key, field string, ids ...string) []byte {
		var rows []json.RawMessage
		require.NoError(t, json.Unmarshal(want[key], &rows))
		require.Len(t, rows, len(ids))
		for i, id := range ids {
			var row map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(rows[i], &row))
			require.Equal(t, `"`+id+`"`, string(row[field]))
		}
		last := len(rows) - 1
		rows[last-1], rows[last] = rows[last], rows[last-1]
		body, err := json.Marshal(rows)
		require.NoError(t, err)
		return body
	}
	forcedNodes, forcedEdges := swap("nodes", "id", seed, second, first), swap("edges", "from", second, first)
	require.Equal(t, strings.NewReplacer(string(want["nodes"]), string(forcedNodes), string(want["edges"]), string(forcedEdges)).Replace(original), forced)

	f := publishMVPCallerFixture(t, nodes, edges, 28, store_pebble.StageContracts, nil)
	native.pinRebuildAllowsPilot = true
	native.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
	}
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(call(native)), &got))
	var freshness struct {
		HeadID string `json:"head_id"`
	}
	require.NoError(t, json.Unmarshal(got["freshness"], &freshness))
	require.Equal(t, mvpCallerHeadID(t, f), freshness.HeadID)
	require.Contains(t, got, "index")
	delete(got, "freshness")
	delete(got, "index")
	want["nodes"], want["edges"] = forcedNodes, forcedEdges
	require.Equal(t, want, got, "pinned get_callers must render the independent D61 order")
}

func TestRebuildMVPCallersRefusesUnchecked(t *testing.T) {
	srv, nodes, edges := newNativeCallersBudgetFixture(t)
	args := map[string]any{"id": nativeCallersSeedID, "format": "json", "max_bytes": 0}
	for _, tc := range []struct {
		stage store_pebble.Stage
		need  string
	}{
		{store_pebble.StageFileGraph, "relations"},
		{store_pebble.StageRelations, "contracts"},
	} {
		f := publishMVPCallerFixture(t, nodes, edges, 22, tc.stage, nil)
		srv.pinRebuildAllowsPilot = true
		srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
			return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
		}
		frame := callToolFrame(t, srv, t.Context(), "get_callers", args)
		require.Contains(t, frame, `"isError":true`, "a marked caller must not fall through to Native")
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, true)), &got))
		require.Equal(t, "stage_pending", got["error_code"])
		require.Equal(t, tc.need, got["data"].(map[string]any)["need"], "the whole-pin proof must precede the answer")
		require.NotContains(t, got, "edges")
	}
}

func TestRebuildMVPCallersDynamicRefusal(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	srv, _ := newNativeCallersDynamicFixture(t)
	seed := &graph.Node{ID: nativeCallersRouteID, Kind: graph.KindMethod, Name: "route", FilePath: nativeCallersDynamicFile, StartLine: 10, EndLine: 12, Language: "typescript"}
	iface := &graph.Node{ID: nativeCallersDynamicFile + "::Router.route", Kind: graph.KindMethod, Name: "route", FilePath: nativeCallersDynamicFile, StartLine: 2, Language: "typescript"}
	sibling := &graph.Node{ID: nativeCallersCandidateID, Kind: graph.KindFunction, Name: "key", FilePath: nativeCallersDynamicFile, StartLine: 7, Language: "typescript"}
	edge := &graph.Edge{From: seed.ID, To: iface.ID, Kind: graph.EdgeImplements, FilePath: nativeCallersDynamicFile, Line: 10}
	f := publishMVPCallerFixture(t, []*graph.Node{seed, iface, sibling}, []*graph.Edge{edge}, 23, store_pebble.StageContracts, nil)
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
	}
	args := map[string]any{"id": seed.ID, "format": "json", "max_bytes": 0}
	frame := callToolFrame(t, srv, t.Context(), "get_callers", args)
	require.Contains(t, frame, `"isError":true`, "a pinned dynamic boundary must refuse rather than omit the section")
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, true)), &got))
	require.Equal(t, "unsupported", got["error_code"])
	require.Contains(t, got["message"], "source unreadable")
	args["id"] = sibling.ID
	plain := rebuildWireJSON(t, srv, "get_callers", args, false)
	require.Equal(t, sibling.ID, plain["nodes"].([]any)[0].(map[string]any)["id"])
	require.NotContains(t, plain, "dynamic_boundaries")
}

func TestRebuildMVPCallersNativeBudgetAndRider(t *testing.T) {
	native, nodes, edges := newNativeCallersBudgetFixture(t)
	pinned, _, _ := newNativeCallersBudgetFixture(t)
	args := map[string]any{"id": nativeCallersSeedID, "format": "json", "max_bytes": 430, "exclude_tests": true}
	req := makeReq("get_callers", args)
	plain := rebuildWireText(t, callToolFrame(t, native, t.Context(), "get_callers", args), false)
	// The handler decorates evidence before applying the shared Native fit.
	sg := &query.SubGraph{Nodes: nodes, Edges: edges, TotalNodes: 2, TotalEdges: 1}
	enrichSubGraphEdges(sg)
	projected, err := json.Marshal(fitNativeJSON(t.Context(), req, sg))
	require.NoError(t, err)
	require.Equal(t, plain, string(projected), "the pinned first cut uses the Native bytes at 430")
	install := func(nodes []*graph.Node, marker byte) string {
		f := publishMVPCallerFixture(t, nodes, edges, marker, store_pebble.StageContracts, nil)
		pinned.pinRebuildAllowsPilot = true
		pinned.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
			return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
		}
		return mvpCallerHeadID(t, f)
	}
	head := install(nodes, 24)
	call := func(s *Server) string {
		return rebuildWireText(t, callToolFrame(t, s, t.Context(), "get_callers", args), false)
	}
	body := call(pinned)
	require.LessOrEqual(t, len(body), 430)
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &obj))
	require.Equal(t, head, obj["freshness"].(map[string]any)["head_id"])
	require.EqualValues(t, 2, obj["_original_count_nodes"], "the pin recut must not reset the Native original count")
	require.EqualValues(t, 1, obj["_original_count_edges"])
	require.Empty(t, obj["nodes"], "the Native cut already removed both nodes")
	require.EqualValues(t, 0, obj["_max_returned_nodes"])
	require.EqualValues(t, 0, obj["_max_returned_edges"])
	require.Empty(t, obj["edges"], "the pin-only cut cannot keep an edge whose endpoint is absent")
	args["max_bytes"] = 680
	var solePinCut map[string]any
	require.NoError(t, json.Unmarshal([]byte(call(pinned)), &solePinCut))
	require.Len(t, solePinCut["nodes"], 1)
	require.EqualValues(t, 2, solePinCut["_original_count_nodes"])
	require.EqualValues(t, 1, solePinCut["_original_count_edges"])
	require.EqualValues(t, 0, solePinCut["_max_returned_edges"], "a final pin-only cut cannot orphan the caller endpoint")
	require.Empty(t, solePinCut["edges"])
	for _, cap := range []int{0, 4096} {
		args["max_bytes"] = cap
		var want, got map[string]any
		require.NoError(t, json.Unmarshal([]byte(call(native)), &want))
		require.NoError(t, json.Unmarshal([]byte(call(pinned)), &got))
		require.Equal(t, head, got["freshness"].(map[string]any)["head_id"])
		delete(got, "freshness")
		delete(got, "index")
		require.Equal(t, want, got)
	}

	// With a longer discarded node, the same Native orphan plus the rider
	// fit at a wider cap. It must not be mistaken for a pin-created orphan.
	bigNode := *nodes[1]
	bigNode.QualName = strings.Repeat("X", 512)
	longNodes := slices.Clone(nodes)
	longNodes[1] = &bigNode
	native.graph.AddNode(&bigNode)
	head = install(longNodes, 25)
	args["max_bytes"] = 640
	var want, pinnedAtWide map[string]any
	require.NoError(t, json.Unmarshal([]byte(call(native)), &want))
	require.Len(t, want["nodes"], 1)
	require.Len(t, want["edges"], 1)
	wide := call(pinned)
	require.LessOrEqual(t, len(wide), 640)
	require.NoError(t, json.Unmarshal([]byte(wide), &pinnedAtWide))
	require.Equal(t, head, pinnedAtWide["freshness"].(map[string]any)["head_id"])
	delete(pinnedAtWide, "freshness")
	delete(pinnedAtWide, "index")
	require.Equal(t, want, pinnedAtWide, "preserve the Native cut when the exact rider fits")
}

func TestRebuildMVPCallersExactOwnerAndNameOnly(t *testing.T) {
	srv, _, _ := newNativeCallersBudgetFixture(t)
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(root, alias))
	const file = "repo/src/main.ts"
	seed := &graph.Node{ID: file + "::seed", Kind: graph.KindFunction, Name: "seed", FilePath: file, RepoPrefix: "repo", Language: "typescript"}
	caller := &graph.Node{ID: file + "::caller", Kind: graph.KindFunction, Name: "caller", FilePath: file, RepoPrefix: "repo", Language: "typescript"}
	foreign := &graph.Node{ID: "repo/nested/main.ts::caller", Kind: graph.KindFunction, Name: "caller", FilePath: "repo/nested/main.ts", RepoPrefix: "repo/nested", Language: "typescript"}
	edges := []*graph.Edge{
		{From: caller.ID, To: seed.ID, Kind: graph.EdgeCalls, FilePath: file, Line: 20, Origin: graph.OriginASTResolved, Confidence: 1},
		{From: caller.ID, To: "unresolved::*.seed", Kind: graph.EdgeCalls, FilePath: file, Line: 21},
		{From: foreign.ID, To: seed.ID, Kind: graph.EdgeCalls, FilePath: foreign.FilePath, Line: 22, CrossRepo: true},
	}
	// One withheld unbound site in the lease owner's file, not a resolved alias.
	f := publishMVPCallerFixture(t, []*graph.Node{seed, caller, foreign}, edges, 26, store_pebble.StageContracts, nil)
	opens, closes := 0, 0
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens++
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), CheckoutRoot: root, RepoPrefix: "repo", Release: func() { closes++ }}).WithPilotAdmission(), nil
	}
	args := map[string]any{"id": "src/main.ts::seed", "format": "json", "max_bytes": 0, "exclude_tests": true}
	ctx := WithSessionCWD(t.Context(), alias)
	frame := callToolFrame(t, srv, ctx, "get_callers", args)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, false)), &body))
	require.Len(t, body["nodes"], 2)
	require.Len(t, body["edges"], 1, "nested sibling must not enter the owner reply")
	require.EqualValues(t, 1, body["name_only_candidates"], "the withheld TS site is counted")
	require.Equal(t, filepath.Join(root, "src", "main.ts"), body["nodes"].([]any)[0].(map[string]any)["absolute_file_path"])
	args["min_tier"] = graph.OriginTextMatched
	frame = callToolFrame(t, srv, ctx, "get_callers", args)
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, false)), &body))
	require.Len(t, body["edges"], 2)
	candidate := body["edges"].([]any)[1].(map[string]any)
	require.EqualValues(t, 21, candidate["line"])
	require.Equal(t, true, candidate["name_only"])
	require.Equal(t, seed.ID, candidate["to"])
	require.Equal(t, 2, opens)
	require.Equal(t, opens, closes)
}

func TestRebuildMVPCallersNodeFreeBuiltin(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	const file = "push.ts"
	owner := &graph.Node{ID: file + "::pushOne", Kind: graph.KindFunction, Name: "pushOne", FilePath: file, Language: "typescript"}
	fileNode := &graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file, Language: "typescript"}
	const target = "builtin::ts::array::push"
	call := &graph.Edge{From: owner.ID, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 8, Origin: graph.OriginASTResolved,
		Meta: map[string]any{graph.MetaLinkStatus: string(graph.LinkStatusProbablePlatform)}}
	call.SetBuiltinReceiverHint(graph.BuiltinReceiverHint{Language: "typescript", Form: "instance", Family: "array"})
	ref := &graph.Edge{From: owner.ID, To: target, Kind: graph.EdgeReferences, FilePath: file, Line: 9, Origin: graph.OriginASTResolved}
	for _, tc := range []struct {
		name  string
		edges []*graph.Edge
	}{
		{"call", []*graph.Edge{call}},
		{"call_and_reference", []*graph.Edge{call, ref}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			nodes := []*graph.Node{owner, fileNode}
			for _, n := range nodes {
				cp := *n
				g.AddNode(&cp)
			}
			for _, e := range tc.edges {
				cp := *e
				g.AddEdge(&cp)
			}
			native := serverForGraph(t, g)
			srv := serverForGraph(t, graph.New())
			f := publishMVPCallerFixture(t, nodes, tc.edges, 27, store_pebble.StageContracts, nil)
			srv.pinRebuildAllowsPilot = true
			srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
				return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
			}
			args := map[string]any{"id": target, "format": "json", "max_bytes": 0, "exclude_tests": true}
			want := rebuildWireJSON(t, native, "get_callers", args, false)
			frame := callToolFrame(t, srv, t.Context(), "get_callers", args)
			require.NotContains(t, frame, "builtin call lacks checked link status", "a checked Reference has no Call status")
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, false)), &got))
			require.Len(t, got["nodes"], 1, "do not synthesize a builtin sentinel")
			require.EqualValues(t, 2, want["total_nodes"], "Native counts the visited builtin seed")
			require.Equal(t, owner.ID, got["nodes"].([]any)[0].(map[string]any)["id"])
			require.Len(t, got["edges"], len(tc.edges))
			rows := got["edges"].([]any)
			first := rows[0].(map[string]any)
			require.Equal(t, target, first["to"])
			require.Equal(t, string(graph.LinkStatusProbablePlatform), first["link_status"], "checked K1 status must reach the wire")
			delete(first, "link_status")
			if len(rows) == 2 {
				reference := rows[1].(map[string]any)
				require.Equal(t, string(graph.EdgeReferences), reference["kind"])
				require.NotContains(t, reference, "link_status")
			}
			require.Equal(t, mvpCallerHeadID(t, f), got["freshness"].(map[string]any)["head_id"])
			require.Contains(t, got, "index")
			delete(got, "freshness")
			delete(got, "index")
			require.Equal(t, want, got, "the node-free pin matches Native outside the rider and Call status")
			for _, format := range []string{"gcx", "toon"} {
				t.Run(format, func(t *testing.T) {
					args["format"] = format
					text := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_callers", args), false)
					require.Contains(t, text, "link_status")
					require.Contains(t, text, string(graph.LinkStatusProbablePlatform))
				})
			}
		})
	}
}

func TestRebuildMVPCallersBuiltinStatusCheck(t *testing.T) {
	const probable = graph.LinkStatusProbablePlatform
	for _, tc := range []struct {
		name, target, receiver string
		status                 graph.LinkStatus
		revision               uint32
		ok                     bool
	}{
		{"legacy candidate", "repo::builtin::ts::array::push", "instance", probable, graph.PlatformCatalogRevision, true},
		{"exact web member", "repo::builtin::ts::array::slice", "instance", probable, graph.PlatformCatalogRevision, true},
		{"missing status", "repo::builtin::ts::array::push", "instance", "", graph.PlatformCatalogRevision, false},
		{"wrong status", "repo::builtin::ts::array::push", "instance", graph.LinkStatusPlatform, graph.PlatformCatalogRevision, false},
		{"wrong category", "repo::builtin::ts::string::push", "instance", probable, graph.PlatformCatalogRevision, false},
		{"shadowed receiver", "repo::builtin::ts::array::push", "shadowed", probable, graph.PlatformCatalogRevision, false},
		{"unknown revision", "repo::builtin::ts::array::push", "instance", probable, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &graph.Edge{Kind: graph.EdgeCalls, To: tc.target}
			e.SetBuiltinReceiverHint(graph.BuiltinReceiverHint{Language: "typescript", Form: tc.receiver, Family: "array"})
			if tc.status != "" {
				e.Meta[graph.MetaLinkStatus] = string(tc.status)
			}
			require.Equal(t, tc.ok, checkedRebuildCallerBuiltin(e, tc.revision))
		})
	}
}
