package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func publishMVPUsageFixture(t *testing.T, facts store_pebble.ParseFacts, profile store_pebble.Profile) *rebuildProfileFixture {
	t.Helper()
	ctx := t.Context()
	f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: profile}
	f.reopen(t)
	worker, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), f.profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	require.NoError(t, worker.AddParsedFile("repo", facts))
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{{
		Path: facts.File.FilePath, Kind: 'f', Language: facts.EffectiveLanguage,
	}}, store_pebble.Witness{
		Input: store_pebble.HeadDigest{29}, Recipe: store_pebble.HeadDigest{3}, Stage: store_pebble.StageManifest,
		Profile: f.profile, PlatformCatalogRevision: graph.PlatformCatalogRevision,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	f.publish(t, manifest)
	files, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	f.publish(t, files)
	require.NoError(t, worker.CheckRebuildIsolationCoverage(nil))
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), base, func(string) string { return facts.EffectiveLanguage })
	require.NoError(t, err)
	retained, err := worker.RetainRelations(ctx, base, relations)
	require.NoError(t, err)
	f.publish(t, relations)
	contracts, err := worker.PrepareContracts(ctx, t.TempDir(), retained, func(func(store_pebble.RebuildContractBatch, error) bool) {}, store_pebble.ContractCoverage{})
	require.NoError(t, err)
	f.publish(t, contracts)
	return f
}

func usageWireNativeGraph(facts store_pebble.ParseFacts) *graph.Graph {
	g := graph.New()
	for _, n := range facts.Nodes {
		row := *n
		g.AddNode(&row)
	}
	for _, e := range facts.Edges {
		row := *e
		g.AddEdge(&row)
	}
	return g
}

func usageWirePilotServer(t *testing.T, f *rebuildProfileFixture) *Server {
	t.Helper()
	// Deliberately empty: Native fallthrough cannot manufacture a pin reply.
	srv := serverForGraph(t, graph.New())
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{
			Snapshot: f.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo",
		}).WithPilotAdmission(), nil
	}
	return srv
}

func usageWirePayload(t *testing.T, srv *Server, ctx context.Context, tool string, args map[string]any, maxBytes int) map[string]json.RawMessage {
	t.Helper()
	body := rebuildWireText(t, callToolFrame(t, srv, ctx, tool, args), false)
	if maxBytes > 0 {
		require.LessOrEqual(t, len(body), maxBytes)
	}
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &fields))
	return fields
}

func usageWireStripRider(t *testing.T, fields map[string]json.RawMessage, f *rebuildProfileFixture) {
	t.Helper()
	id, _ := readPilotPublicationSidecar(t, f.path)
	require.JSONEq(t, `{"stage":"contracts","pending":["derived","search"],"head_id":"`+id+`"}`, string(fields["freshness"]))
	require.JSONEq(t, `{"profile":"`+string(f.profile)+`"}`, string(fields["index"]))
	delete(fields, "freshness")
	delete(fields, "index")
}

type usageWireSite struct {
	Line        int            `json:"line"`
	Kind        graph.EdgeKind `json:"kind"`
	Context     string         `json:"context"`
	ReturnUsage string         `json:"return_usage"`
}

func usageWireSites(t *testing.T, fields map[string]json.RawMessage) []usageWireSite {
	t.Helper()
	var sites []usageWireSite
	require.NoError(t, json.Unmarshal(fields["edges"], &sites))
	return sites
}

func TestRebuildMVPUsageTypeSites(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/src/usages.ts"
	parsed, err := languages.NewTypeScriptExtractor().Extract(file, []byte(`type ParamType = string;
type UsageResult = string;
type ColdType = string;
type Alias = ColdType;
function use(input: ParamType): UsageResult { return ""; }
`))
	require.NoError(t, err)
	for _, n := range parsed.Nodes {
		n.RepoPrefix = "repo"
	}
	// Bind the three selected extractor facts to their known declarations.
	// The same complete input is independently fed to Native and the pin.
	var edges []*graph.Edge
	for _, e := range parsed.Edges {
		switch e.To {
		case "unresolved::ParamType", "unresolved::UsageResult", "unresolved::ColdType":
			e.To = file + "::" + strings.TrimPrefix(e.To, "unresolved::")
			edges = append(edges, e)
		}
	}
	require.Len(t, edges, 3)
	facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: parsed.Nodes, Edges: edges,
		File: graph.FileMetaRow{FilePath: file, NodeCount: len(parsed.Nodes)}}
	native := serverForGraph(t, usageWireNativeGraph(facts))
	f := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	pin := usageWirePilotServer(t, f)
	for _, tc := range []struct {
		name string
		site usageWireSite
	}{
		{"UsageResult", usageWireSite{Line: 5, Kind: graph.EdgeReturns, Context: "return_type"}},
		{"ParamType", usageWireSite{Line: 5, Kind: graph.EdgeTypedAs, Context: "parameter_type"}},
		{"ColdType", usageWireSite{Line: 4, Kind: graph.EdgeTypedAs, Context: "type"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"id": file + "::" + tc.name, "format": "json", "max_bytes": 0}
			want := usageWirePayload(t, native, t.Context(), "find_usages", args, 0)
			require.Equal(t, []usageWireSite{tc.site}, usageWireSites(t, want))
			got := usageWirePayload(t, pin, t.Context(), "find_usages", args, 0)
			usageWireStripRider(t, got, f)
			require.Equal(t, want, got)
		})
	}
}

// The control uses the real Native store and changes just its incoming order.
// Do not get the order from a Snapshot: a reverse scan there is the regression.
type usageWireOrderedNative struct{ *graph.Graph }

func (s usageWireOrderedNative) GetInEdges(id string) []*graph.Edge {
	rows := s.Graph.GetInEdges(id)
	slices.SortFunc(rows, func(a, b *graph.Edge) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return bytes.Compare(usageWirePersistedID(a), usageWirePersistedID(b))
	})
	return rows
}

// This fixture's ASCII fields contain no NUL, so each string component only
// needs its terminator. The persisted identity is BLAKE3 of the encoded key.
func usageWirePersistedID(e *graph.Edge) []byte {
	b := []byte(strings.Join([]string{e.From, string(e.Kind), e.To, e.FilePath, ""}, "\x00\x00"))
	b = binary.BigEndian.AppendUint64(b, uint64(e.Line)^(1<<63))
	b = append(b, e.Origin...)
	b = append(b, 0, 0)
	sum := blake3.Sum256(b)
	return sum[:16]
}

func TestRebuildMVPUsageIncomingOrder(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/order.ts"
	nodes := []*graph.Node{
		{ID: file + "::target", Name: "target", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 1},
		{ID: file + "::caller", Name: "caller", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 5},
	}
	// This forces Native to strip metadata while leaving room for the pin rider.
	nodes[1].Meta = map[string]any{"doc": strings.Repeat("x", 4096)}
	edge := func(kind graph.EdgeKind, line int, returnUsage string) *graph.Edge {
		e := &graph.Edge{From: nodes[1].ID, To: nodes[0].ID, Kind: kind, FilePath: file, Line: line, Origin: graph.OriginASTResolved, Confidence: 1}
		if returnUsage != "" {
			e.Meta = map[string]any{graph.MetaReturnUsage: returnUsage}
		}
		return e
	}
	discard30 := edge(graph.EdgeCalls, 30, graph.ReturnUsageDiscarded)
	assign20 := edge(graph.EdgeCalls, 20, graph.ReturnUsageAssigned)
	// Both primaries claim the earlier site. Native expansion keeps the
	// first claim; return_usage filtering can therefore change the page's site.
	graph.AppendCallSite(discard30, file, 10)
	graph.AppendCallSite(assign20, file, 10)
	facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: nodes,
		Edges: []*graph.Edge{edge(graph.EdgeReferences, 50, ""), discard30, assign20, edge(graph.EdgeCalls, 40, graph.ReturnUsageDiscarded)},
		File:  graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}}
	native := serverForGraph(t, usageWireNativeGraph(facts))
	forced := serverForGraph(t, usageWireOrderedNative{usageWireNativeGraph(facts)})
	f := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	pin := usageWirePilotServer(t, f)
	const sid = "usage-order-facade"
	for _, srv := range []*Server{native, forced, pin} {
		srv.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
	}
	for _, tool := range []string{"find_usages", "relations"} {
		t.Run(tool, func(t *testing.T) {
			ctx := t.Context()
			call := func(srv *Server, limit, maxBytes int, use string) map[string]json.RawMessage {
				args := map[string]any{"id": nodes[0].ID, "format": "json", "max_bytes": maxBytes, "limit": limit, "return_usage": use}
				if tool == "relations" {
					args = map[string]any{"operation": "usages", "target": map[string]any{"symbol": nodes[0].ID},
						"options": map[string]any{"limit": limit, "return_usage": use}, "output": map[string]any{"format": "json", "max_bytes": maxBytes}}
					return usageWirePayload(t, srv, WithSessionID(ctx, sid), tool, args, maxBytes)
				}
				return usageWirePayload(t, srv, ctx, tool, args, maxBytes)
			}
			lines := func(body map[string]json.RawMessage) []int {
				var out []int
				for _, site := range usageWireSites(t, body) {
					out = append(out, site.Line)
				}
				return out
			}
			original, ordered := call(native, 6, 0, ""), call(forced, 6, 0, "")
			require.Equal(t, []int{50, 30, 20, 40, 10}, lines(original))
			require.Equal(t, []int{40, 20, 30, 50, 10}, lines(ordered))
			got := call(pin, 6, 0, "")
			usageWireStripRider(t, got, f)
			require.Equal(t, ordered, got, "compare every non-rider field's bytes, not just the edge order")

			original, ordered = call(native, 1, 0, graph.ReturnUsageDiscarded), call(forced, 1, 0, graph.ReturnUsageDiscarded)
			require.Equal(t, []int{10}, lines(original))
			require.Equal(t, []int{30}, lines(ordered))
			for _, control := range []map[string]json.RawMessage{original, ordered} {
				require.Equal(t, json.RawMessage("true"), control["truncated"])
			}
			got = call(pin, 1, 0, graph.ReturnUsageDiscarded)
			usageWireStripRider(t, got, f)
			require.Equal(t, ordered, got, "different incoming order must not select the wrong capped site")
			require.JSONEq(t, `{"n_refs":2,"n_files":1,"n_test_refs":0}`, string(got["usage_summary"]))

			const byteCap = 4096
			ordered = call(forced, 6, byteCap, "")
			require.Equal(t, json.RawMessage("true"), ordered["_truncated_by_budget"])
			require.JSONEq(t, `["doc","meta"]`, string(ordered["_meta_stripped"]))
			require.Equal(t, []int{40, 20, 30, 50, 10}, lines(ordered))
			got = call(pin, 6, byteCap, "")
			usageWireStripRider(t, got, f)
			require.Equal(t, ordered, got, "the rider must not change the first Native byte cut when it fits")
		})
	}
}

func TestRebuildMVPUsagePrefitMatchesNative(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/large.ts"
	const target = file + "::target"
	const callers = 80
	const budget = 4096
	nodes := []*graph.Node{{ID: target, Name: "target", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 1}}
	var edges []*graph.Edge
	for i := range callers {
		name := fmt.Sprintf("caller_%03d", i)
		id := file + "::" + name
		nodes = append(nodes, &graph.Node{ID: id, Name: name, Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: i + 2})
		usage := graph.ReturnUsageAssigned
		if i == 0 {
			usage = graph.ReturnUsageDiscarded
		}
		edges = append(edges, &graph.Edge{From: id, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: i + 2, Origin: graph.OriginASTResolved, Confidence: 1,
			Meta: map[string]any{graph.MetaReturnUsage: usage}})
	}
	facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: nodes, Edges: edges,
		File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}}
	native := serverForGraph(t, usageWireNativeGraph(facts))
	published := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	pin := usageWirePilotServer(t, published)
	args := map[string]any{"id": target, "format": "json", "max_bytes": budget, "limit": 1, "return_usage": graph.ReturnUsageDiscarded}
	fit := func(srv *Server) (map[string]json.RawMessage, []int) {
		var counts []int
		ctx := context.WithValue(t.Context(), usageFitInputKey{}, func(n int) { counts = append(counts, n) })
		res := usageWirePayload(t, srv, ctx, "find_usages", args, budget)
		return res, counts
	}
	want, nativeCounts := fit(native)
	require.Equal(t, []int{callers + 1}, nativeCounts, "the row cap does not cut the pre-fit nodes")
	require.Equal(t, json.RawMessage("true"), want["_truncated_by_budget"])
	got, pinnedCounts := fit(pin)
	require.Equal(t, nativeCounts, pinnedCounts, "exactly the Native node count enters the pin's fitter")
	usageWireStripRider(t, got, published)
}

func TestRebuildMVPUsageResolvedDelegate(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/barrel.ts"
	node := func(name string, line int) *graph.Node {
		return &graph.Node{ID: file + "::" + name, Kind: graph.KindFunction, Name: name, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: line}
	}
	public, canonical, direct, delegate := node("Public", 1), node("Canonical", 2), node("ZDirect", 3), node("ADelegate", 4)
	public.Meta = map[string]any{"reexport": true}
	link := func(from, to *graph.Node, kind graph.EdgeKind, line int) *graph.Edge {
		return &graph.Edge{From: from.ID, To: to.ID, Kind: kind, FilePath: file, Line: line, Origin: graph.OriginASTResolved, Confidence: 1}
	}
	nodes := []*graph.Node{public, canonical, direct, delegate}
	facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: nodes,
		Edges: []*graph.Edge{link(public, canonical, graph.EdgeReExports, 1), link(direct, public, graph.EdgeCalls, 9), link(direct, canonical, graph.EdgeCalls, 10), link(delegate, canonical, graph.EdgeCalls, 11)},
		File:  graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}}
	native := serverForGraph(t, usageWireOrderedNative{usageWireNativeGraph(facts)})
	f := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	pin := usageWirePilotServer(t, f)
	args := map[string]any{"id": public.ID, "format": "json", "limit": 50, "max_bytes": 0}
	want := usageWirePayload(t, native, t.Context(), "find_usages", args, 0)
	got := usageWirePayload(t, pin, t.Context(), "find_usages", args, 0)
	usageWireStripRider(t, got, f)
	var rows []*graph.Node
	require.NoError(t, json.Unmarshal(want["nodes"], &rows))
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	require.Equal(t, []string{public.ID, direct.ID, delegate.ID, canonical.ID}, ids, "delegate nodes append after the direct leg; shared nodes do not repeat")
	require.Equal(t, want, got)
}

func TestRebuildMVPUsagePinnedProfile(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/profile.ts"
	const target = file + "::target"
	const caller = file + "::caller"
	nodes := []*graph.Node{
		{ID: target, Name: "target", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 1},
		{ID: caller, Name: "caller", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 2},
	}
	// Both profiles retain this Call. Without the guard Default can serve it.
	facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: nodes,
		Edges: []*graph.Edge{{From: caller, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginASTResolved, Confidence: 1}},
		File:  graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}}
	full := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	def := publishMVPUsageFixture(t, facts, store_pebble.DefaultProfile)
	native := serverForGraph(t, usageWireNativeGraph(facts))
	// The pin's Native graph could answer too. Refusal must win instead.
	marked := serverForGraph(t, usageWireNativeGraph(facts))
	marked.pinRebuildAllowsPilot = true
	selected := full
	marked.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: selected.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}
	const sid = "usage-profile-facade"
	for _, srv := range []*Server{native, marked} {
		srv.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"find_usages", map[string]any{"id": target, "format": "json", "max_bytes": 0}},
		{"relations", map[string]any{"operation": "usages", "target": map[string]any{"symbol": target}, "output": map[string]any{"format": "json", "max_bytes": 0}}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			ctx := t.Context()
			if tc.tool == "relations" {
				ctx = WithSessionID(ctx, sid)
			}
			call := func(srv *Server) string { return callToolFrame(t, srv, ctx, tc.tool, tc.args) }
			want := rebuildWireText(t, call(native), false)
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(want), &payload))
			require.Len(t, usageWireSites(t, payload), 1)
			selected = full
			got := rebuildWireText(t, call(marked), false)
			body, suffix, ok := strings.Cut(got, `,"freshness":`)
			require.True(t, ok, got)
			var rider map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(`{"freshness":`+suffix), &rider))
			require.Len(t, rider, 2)
			usageWireStripRider(t, rider, full)
			require.Equal(t, want, body+"}", "Full must keep the exact Native non-rider bytes")

			selected = def
			frame := call(marked)
			require.Contains(t, frame, `"isError":true`, "Default must refuse even when Native or the checked Call could answer")
			var refusal StructuredError
			require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, true)), &refusal))
			require.Equal(t, ErrorCode("unsupported"), refusal.ErrorCode)
			require.Contains(t, refusal.Message, "needs the Full profile (head profile: default)")
		})
	}
}
