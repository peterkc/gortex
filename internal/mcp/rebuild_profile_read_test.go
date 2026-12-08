package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/storage/backend"
	"go.uber.org/zap"
)

const rebuildTestIncarnation = "0198abcd-0123-7abc-8def-0123456789ab"

// Stage real tables, rather than manufacturing a snapshot with missing rows.
// The external edge uses the same checked receipt as the native emitter.
type rebuildProfileFixture struct {
	path       string
	profile    store_pebble.Profile
	head       *store_pebble.Head
	search     store_pebble.StageTables
	nodes      []*graph.Node
	edges      []*graph.Edge
	text       map[string]string
	danglingID string

	outlineRelations store_pebble.StageTables
	outlineContracts store_pebble.StageTables
}

func stageRebuildProfile(t *testing.T, profile store_pebble.Profile, marker byte, stop store_pebble.Stage, deferred []string) *rebuildProfileFixture {
	t.Helper()
	return stageRebuildProfileAtPath(t, profile, marker, stop, deferred, "repo/src/a.go")
}

func stageRebuildProfileAtPath(t *testing.T, profile store_pebble.Profile, marker byte, stop store_pebble.Stage, deferred []string, file string) *rebuildProfileFixture {
	t.Helper()
	ctx := t.Context()
	f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "head"), profile: profile, text: make(map[string]string)}
	worker, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	f.reopen(t)
	ids := []string{"seed", "middle", "tail", "local", "param", "generic", "closure"}
	if marker == 2 {
		ids[2] = "replacement"
	}
	if marker == 6 {
		ids[0] = file + "::Read"
	}
	kinds := []graph.NodeKind{graph.KindFunction, graph.KindFunction, graph.KindFunction, graph.KindLocal, graph.KindParam, graph.KindGenericParam, graph.KindClosure}
	for i, id := range ids {
		n := &graph.Node{ID: id, Name: id, FilePath: file, RepoPrefix: "repo", Kind: kinds[i], Language: "go", StartLine: i + 1}
		if (marker == 4 || marker == 11) && i == 1 {
			n.Name = "seed" // A second declaration for cursor continuation.
		}
		if marker == 6 && i == 0 {
			n.Name = "Read"
			graph.SetRetrievalMetadata(n, graph.RetrievalMetadata{Signature: "func Read()"})
		}
		f.nodes = append(f.nodes, n)
		f.text[id] = "ctx path"
		if i >= 3 {
			f.text[id] = strings.TrimSpace(strings.Repeat("ctx ", 4+i))
		}
	}
	edge := func(from, to string, kind graph.EdgeKind, line int) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: kind, FilePath: file, Line: line, Origin: graph.OriginASTInferred}
	}
	f.edges = []*graph.Edge{edge(ids[0], "middle", graph.EdgeCalls, 2), edge("middle", ids[2], graph.EdgeCalls, 3), edge(ids[0], "middle", graph.EdgeContains, 8)}
	if marker == 11 {
		// Confidence and metadata disagree on both of these saved edges.
		similar := edge("seed", "middle", graph.EdgeSimilarTo, 27)
		similar.Confidence, similar.Meta = 0.9, map[string]any{"similarity": 0.1}
		legacy := edge("seed", "tail", graph.EdgeReferences, 28)
		legacy.Origin, legacy.Confidence, legacy.Meta = "", 0.2, map[string]any{"semantic_source": "gopls"}
		f.edges = append(f.edges, similar, legacy)
	}
	if marker == 8 || marker == 10 {
		f.edges = append(f.edges, edge("tail", "seed", graph.EdgeReferences, 24))
	}
	if marker == 9 {
		for i := 1; i <= 15; i++ {
			id := fmt.Sprintf("Ring%02d", i)
			switch i {
			case 14:
				id = "Aardvark"
			case 15:
				id = "AaaAfter"
			}
			line := 30 + i
			f.nodes = append(f.nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "go", StartLine: line})
			f.edges = append(f.edges, edge(id, "seed", graph.EdgeCalls, line))
		}
		duplicate := edge("Ring01", "seed", graph.EdgeReferences, 60)
		duplicate.Origin = graph.OriginASTResolved
		f.edges = append(f.edges, duplicate)
		f.nodes = append(f.nodes, &graph.Node{ID: "LoneDecl", Name: "LoneDecl", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "go", StartLine: 70})
	}
	// No incoming-kind ties in the walk parity fixture. D61 covers edge
	// tie order separately from equal-score search ties.
	incoming := []graph.EdgeKind{graph.EdgeReferences, graph.EdgeTests, graph.EdgeImports, graph.EdgeImplements}
	for i, id := range ids[3:] {
		f.edges = append(f.edges, edge(ids[0], id, graph.EdgeCalls, 10+i), edge(id, ids[2], incoming[i], 20+i))
	}
	if marker == 5 {
		f.nodes[0].Name = "main"
		f.nodes = append(f.nodes, &graph.Node{ID: file, Name: "a.go", FilePath: file, RepoPrefix: "repo", Kind: graph.KindFile, Language: "go"})
		f.edges = append(f.edges, edge("seed", file, graph.EdgeImports, 31))
	}
	if marker == 7 {
		// Contract and config facts can be saved without being source declarations.
		f.nodes = append(f.nodes,
			&graph.Node{ID: "env::HiddenEvidence", Name: "HiddenEvidence", FilePath: file, RepoPrefix: "repo", Kind: graph.KindContract, Language: "contract", StartLine: 8},
			&graph.Node{ID: "bridge::HiddenEvidence", Name: "HiddenEvidence", FilePath: file, RepoPrefix: "repo", Kind: graph.KindContractBridge, Language: "go", StartLine: 9},
			&graph.Node{ID: "cfg::HiddenEvidence", Name: "HiddenEvidence", FilePath: file, RepoPrefix: "repo", Kind: graph.KindConfigKey, Language: "go", StartLine: 10},
		)
	}
	const specifier = "example.org/outside::Export"
	raw := edge(ids[0], "unresolved::import::example.org/outside::Export", graph.EdgeImports, 4)
	require.NoError(t, worker.AddParsedFile("repo", store_pebble.ParseFacts{
		EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: file, NodeCount: len(f.nodes)},
		Nodes: f.nodes, Edges: append(append([]*graph.Edge(nil), f.edges...), raw),
	}))
	manifestFiles := []store_pebble.ManifestFile{{Path: file, Kind: 'f', Language: "go"}}
	if marker == 3 || marker == 8 || marker == 9 || marker == 10 {
		const siblingFile = "sibling/src/b.go"
		n := &graph.Node{ID: "sibling/src/b.go::Reachable", Name: "Reachable", FilePath: siblingFile, RepoPrefix: "sibling", Kind: graph.KindFunction, Language: "go", StartLine: 1}
		require.NoError(t, worker.AddParsedFile("sibling", store_pebble.ParseFacts{
			EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: siblingFile, NodeCount: 1}, Nodes: []*graph.Node{n},
		}))
		f.nodes = append(f.nodes, n)
		f.text[n.ID] = "ctx path"
		cross := edge("seed", n.ID, graph.EdgeCalls, 30)
		cross.CrossRepo = true
		if marker == 9 {
			cross.From, cross.To = n.ID, "seed"
			cross.FilePath = siblingFile
			cross.Origin = graph.OriginLSPResolved
		}
		worker.AddEdge(cross)
		f.edges = append(f.edges, cross)
		manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: siblingFile, Kind: 'f', Language: "go"})
	}
	if marker == 11 {
		// D162 contrast: both have real node rows, but neither belongs to repo.
		for _, n := range []*graph.Node{
			{ID: "sibling/decoy.go::Callback", Name: "Callback", Kind: graph.KindFunction, RepoPrefix: "sibling", FilePath: "sibling/decoy.go", Language: "go"},
			{ID: "standalone.go::Callback", Name: "Callback", Kind: graph.KindFunction, FilePath: "standalone.go", Language: "go"},
		} {
			manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: n.FilePath, Kind: 'f', Language: "go"})
			require.NoError(t, worker.AddParsedFile(n.RepoPrefix, store_pebble.ParseFacts{
				EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: n.FilePath, NodeCount: 1}, Nodes: []*graph.Node{n},
			}))
			f.nodes = append(f.nodes, n)
			for line := 40; line < 43; line++ {
				foreign := edge(n.ID, "seed", graph.EdgeCalls, line)
				foreign.FilePath = n.FilePath
				worker.AddEdge(foreign)
			}
			worker.AddEdge(edge("middle", n.ID, graph.EdgeCalls, 43))
		}
		worker.AddEdge(edge("middle", "unresolved::unknown", graph.EdgeCalls, 44))
	}
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
		Input: store_pebble.HeadDigest{marker}, Recipe: store_pebble.HeadDigest{3}, Stage: store_pebble.StageManifest, Profile: profile,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	f.publish(t, manifest)
	if stop == store_pebble.StageManifest {
		return f
	}
	fileGraph, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	f.publish(t, fileGraph)
	if stop == store_pebble.StageFileGraph && marker != 5 && marker != 8 && marker != 10 {
		return f
	}
	var valid bool
	f.danglingID, valid = store_pebble.RebuildExternalImportTarget(specifier)
	require.True(t, valid)
	external := *raw
	external.To = f.danglingID
	moves := []graph.EdgeReindex{{Edge: &external, OldTo: raw.To, OldKind: raw.Kind}}
	require.NoError(t, worker.ApplyLinkReindexes(ctx, moves))
	require.NoError(t, worker.RecordRebuildExternalMoves(ctx, moves, map[*graph.Edge]string{&external: specifier}))
	f.edges = append(f.edges, &external)
	if marker != 12 { // Simulate a legacy Search head with no checked census.
		require.NoError(t, worker.CheckRebuildIsolationCoverage(deferred))
	}
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	if marker == 8 || marker == 10 {
		f.outlineRelations = relations
		retained, err := worker.RetainRelations(ctx, base, relations)
		require.NoError(t, err)
		match := &graph.Edge{From: "seed", To: "tail", Kind: graph.EdgeMatches, FilePath: file, Line: 25,
			Origin: graph.OriginASTResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"}
		require.NoError(t, worker.WithRebuildContractRecords(ctx, func(records *store_pebble.RebuildContractRecords) error {
			present, err := records.RememberMatchEndpoints(match, "repo")
			require.NoError(t, err)
			require.True(t, present)
			batch := store_pebble.RebuildContractBatch{Edges: []*graph.Edge{match}}
			if marker == 10 {
				batch.Omitted = []store_pebble.RebuildContractOmission{{
					RepoPrefix: "repo", FilePath: file, Type: contracts.ContractHTTP,
					ID: "http::GET::/omitted", RecordKey: store_pebble.HeadDigest{1},
				}}
			}
			f.outlineContracts, err = worker.PrepareContracts(ctx, t.TempDir(), retained, func(yield func(store_pebble.RebuildContractBatch, error) bool) {
				yield(batch, nil)
			}, store_pebble.ContractCoverage{OmittedRecords: uint64(len(batch.Omitted))})
			return err
		}))
		if stop != store_pebble.StageDerived && stop != store_pebble.StageSearch {
			return f
		}
		f.publish(t, relations)
		relations = f.outlineContracts
	}
	if marker == 5 {
		f.outlineRelations = relations
		if len(deferred) == 0 {
			retained, err := worker.RetainRelations(ctx, base, relations)
			require.NoError(t, err)
			f.outlineContracts, err = worker.PrepareContracts(ctx, t.TempDir(), retained, func(func(store_pebble.RebuildContractBatch, error) bool) {}, store_pebble.ContractCoverage{})
			require.NoError(t, err)
		}
		return f
	}
	f.publish(t, relations)
	if stop == store_pebble.StageRelations {
		return f
	}
	derived, err := store_pebble.PrepareDeferredDerived(t.TempDir(), relations)
	require.NoError(t, err)
	f.publish(t, derived)
	f.search, err = worker.PrepareSearch(ctx, t.TempDir(), derived.Witness, derived.Incarnation, func(n *graph.Node) (string, bool) {
		text, ok := f.text[n.ID]
		return text, ok
	})
	require.NoError(t, err)
	if stop == store_pebble.StageSearch {
		f.publish(t, f.search)
	}
	return f
}

func (f *rebuildProfileFixture) publish(t *testing.T, tables store_pebble.StageTables) {
	t.Helper()
	_, err := f.head.PublishStage(t.Context(), tables)
	require.NoError(t, err)
}

func (f *rebuildProfileFixture) reopen(t *testing.T) {
	t.Helper()
	if f.head != nil {
		require.NoError(t, f.head.Close())
	}
	head, err := store_pebble.OpenHead(f.path, rebuildTestIncarnation, f.profile)
	require.NoError(t, err)
	f.head = head
	t.Cleanup(func() {
		if f.head == head {
			require.NoError(t, head.Close())
		}
	})
}

func (f *rebuildProfileFixture) counts(t *testing.T, nodes, edges int) {
	t.Helper()
	snap := f.head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	require.Equal(t, nodes, snap.Stats().TotalNodes)
	require.Equal(t, edges, snap.Stats().TotalEdges)
	require.NoError(t, snap.ReadError())
}

func rebuildFixtureServer(t *testing.T, f *rebuildProfileFixture, pin func(context.Context) (*store_pebble.Snapshot, func(), error)) *Server {
	t.Helper()
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	g, closeStore, err := backend.OpenRaw("sqlite", filepath.Join(t.TempDir(), "control.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeStore()) })
	fts, ok := g.(interface{ UpsertSymbolFTS(string, string) error })
	require.True(t, ok)
	ids := make(map[string]bool)
	for i, n := range f.nodes {
		// Independently declared fixture membership, not the profile predicate.
		if f.profile == store_pebble.DefaultProfile && i >= 3 && i < 7 {
			continue
		}
		g.AddNode(n)
		ids[n.ID] = true
		require.NoError(t, fts.UpsertSymbolFTS(n.ID, f.text[n.ID]))
	}
	for _, e := range f.edges {
		if ids[e.From] && (ids[e.To] || e.To == f.danglingID) {
			if f.profile == store_pebble.FullProfile || e.Kind != graph.EdgeContains {
				g.AddEdge(e)
			}
		}
	}
	require.Equal(t, len(ids), g.Stats().TotalNodes)
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewSymbolSearcherBackend(g.(graph.SymbolSearchReader)))
	eng.SetRerank(nil)
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{PinRebuildSnapshot: rebuildFixturePin(pin)})
	t.Cleanup(srv.retireSymbolPages)
	return srv
}

func rebuildFixturePin(pin func(context.Context) (*store_pebble.Snapshot, func(), error)) func(context.Context) (RebuildSnapshotPin, error) {
	if pin == nil {
		return nil
	}
	return func(ctx context.Context) (RebuildSnapshotPin, error) {
		snap, release, err := pin(ctx)
		return RebuildSnapshotPin{Snapshot: snap, Release: release}, err
	}
}

func (f *rebuildProfileFixture) pin(context.Context) (*store_pebble.Snapshot, func(), error) {
	return f.head.OpenSnapshot(), func() {}, nil
}

func rebuildWireText(t *testing.T, frame string, isError bool, wantNote ...bool) string {
	t.Helper()
	var envelope struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(frame), &envelope))
	require.NotNil(t, envelope.Result, frame)
	require.Equal(t, isError, envelope.Result.IsError, frame)
	content := envelope.Result.Content
	if len(wantNote) > 0 && wantNote[0] {
		require.False(t, isError, frame)
		require.Len(t, content, 2, frame)
		require.Equal(t, "text", content[1].Type, frame)
		require.Equal(t, momentumNote(momentumReadThreshold), content[1].Text, frame)
	} else {
		require.Len(t, content, 1, frame)
	}
	require.Equal(t, "text", content[0].Type, frame)
	return content[0].Text
}

func rebuildWireJSON(t *testing.T, srv *Server, name string, args map[string]any, isError bool, wantNote ...bool) map[string]any {
	t.Helper()
	return rebuildWireJSONContext(t, t.Context(), srv, name, args, isError, wantNote...)
}

func rebuildWireJSONContext(t *testing.T, ctx context.Context, srv *Server, name string, args map[string]any, isError bool, wantNote ...bool) map[string]any {
	t.Helper()
	text := rebuildWireText(t, callToolFrame(t, srv, ctx, name, args), isError, wantNote...)
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &obj), text)
	return obj
}

func rebuildResultIDs(t *testing.T, obj map[string]any, key string) []string {
	t.Helper()
	rows, ok := obj[key].([]any)
	require.True(t, ok, obj)
	var ids []string
	for _, row := range rows {
		id, ok := row.(map[string]any)["id"].(string)
		require.True(t, ok, row)
		ids = append(ids, id)
	}
	return ids
}

// AC-78: when the independent control arrives, compare the full replies from
// the same dispatch here. These focused profile fixtures are not that oracle.
func requireRebuildProfile(t *testing.T, obj map[string]any, profile store_pebble.Profile) {
	t.Helper()
	require.Equal(t, map[string]any{"profile": string(profile)}, obj["index"])
	require.Equal(t, map[string]any{"stage": "search", "pending": []any{}}, obj["freshness"])
}

func TestRebuildMCPGetSymbolDeclarations(t *testing.T) {
	manifest := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil)
	manifest.counts(t, 0, 0)
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageFileGraph, nil)
	f.counts(t, 3, 0)
	var opens, releases atomic.Int32
	current := manifest
	checkout := t.TempDir()
	srv := rebuildFixtureServer(t, f, nil)
	srv.graph.AddNode(&graph.Node{ID: "sibling::OnlyNative", Name: "OnlyNative", Kind: graph.KindFunction, RepoPrefix: "sibling"})
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens.Add(1)
		return RebuildSnapshotPin{Snapshot: current.head.OpenSnapshot(), Release: func() { releases.Add(1) }, RepoPrefix: "repo", CheckoutRoot: checkout}, nil
	}
	got := rebuildWireJSON(t, srv, "get_symbol", map[string]any{"id": "seed"}, true)
	require.Equal(t, "stage_pending", got["error_code"])
	require.Equal(t, map[string]any{"need": "file_graph", "published": "manifest"}, got["data"])
	require.NotContains(t, got, "id")
	current = f
	pending := map[string]any{"stage": "file_graph", "pending": []any{"relations", "contracts", "derived", "search"}, "complete": false}
	decl := rebuildWireJSON(t, srv, "get_symbol", map[string]any{"id": "seed"}, false)
	require.Equal(t, "seed", decl["id"])
	require.Equal(t, "repo/src/a.go", decl["file_path"])
	require.Equal(t, filepath.Join(checkout, "src/a.go"), decl["absolute_file_path"])
	require.Equal(t, pending, decl["freshness"])
	require.Equal(t, "declarations", decl["scope"])
	require.Equal(t, map[string]any{"profile": "default"}, decl["index"])
	for i, args := range []map[string]any{
		{"id": "missing"}, {"id": "sibling::OnlyNative"}, {"id": filepath.Join(filepath.Dir(checkout), "a.go") + "::seed"}, {"id": "seed", "repo": "sibling"},
	} {
		got := rebuildWireJSONContext(t, WithSessionID(t.Context(), []string{"missing", "sibling", "outside", "repo"}[i]), srv, "get_symbol", args, false)
		require.Equal(t, "symbol_not_found", got["condition"])
		require.Equal(t, "declarations", got["scope"])
		require.Contains(t, got["message"], "no source declaration")
		require.Equal(t, pending, got["freshness"])
		require.NotContains(t, got, "file_path")
	}
	for _, args := range []map[string]any{{"id": "config::PORT"}, {"id": "seed", requiredCapabilitiesArgName: []any{"graph.contracts"}}} {
		got := rebuildWireJSON(t, srv, "get_symbol", args, true)
		require.Equal(t, "stage_pending", got["error_code"])
		require.Equal(t, map[string]any{"need": "contracts", "published": "file_graph"}, got["data"])
	}
	require.EqualValues(t, 8, opens.Load())
	require.Equal(t, opens.Load(), releases.Load())
	native := rebuildFixtureServer(t, f, nil)
	args := map[string]any{"id": "seed", "detail": "full"}
	got = rebuildWireJSON(t, srv, "get_symbol", args, false)
	require.Equal(t, rebuildWireJSON(t, native, "get_symbol", args, false), got)
	require.NotContains(t, got, "freshness")
	require.EqualValues(t, 8, opens.Load())
}

func TestRebuildMCPRepoOutlineStages(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, nil)
	f.counts(t, 4, 0)
	srv := rebuildFixtureServer(t, f, nil)
	srv.graph.AddNode(&graph.Node{ID: "native-only", Kind: graph.KindFile, FilePath: "native.go", Language: "python"})
	native := rebuildWireJSON(t, srv, "get_repo_outline", nil, false)
	require.NotContains(t, native, "sections")
	require.NotContains(t, native, "freshness")
	var opened, released atomic.Int32
	srv.pinRebuildSnapshot = func(ctx context.Context) (RebuildSnapshotPin, error) {
		snap := f.head.OpenSnapshot()
		if opened.Add(1) == 1 {
			if _, err := f.head.PublishStage(ctx, f.outlineRelations); err != nil {
				_ = snap.Close()
				return RebuildSnapshotPin{}, err
			}
		}
		return RebuildSnapshotPin{Snapshot: snap, Release: func() { released.Add(1) }, RepoPrefix: "repo"}, nil
	}
	readOutlineJSON := func(server *Server) (map[string]any, string) {
		t.Helper()
		text := rebuildWireText(t, callToolFrame(t, server, t.Context(), "get_repo_outline", map[string]any{"format": "json"}), false)
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &body))
		return body, text
	}
	checkCommon := func(got map[string]any) map[string]any {
		t.Helper()
		require.NotContains(t, got, "files")
		require.NotContains(t, got, "communities")
		require.NotContains(t, got, "hotspots")
		require.Equal(t, []string{"seed"}, rebuildResultIDs(t, got, "entry_points"))
		summary := got["summary"].(map[string]any)
		require.Equal(t, float64(1), summary["files"])
		require.Equal(t, float64(4), summary["total_nodes"])
		require.Equal(t, []any{map[string]any{"name": "go", "nodes": float64(4)}}, summary["languages"])
		return summary
	}
	first, firstText := readOutlineJSON(srv)
	require.Equal(t, map[string]any{"relations": "pending", "summary": "available", "entry_points": "available", "communities": "unsupported", "hotspots": "unsupported"}, first["sections"])
	firstSummary := checkCommon(first)
	require.NotContains(t, firstSummary, "total_edges")
	require.NotContains(t, first, "most_imported_files")
	require.Equal(t, map[string]any{"stage": "file_graph", "pending": []any{"relations", "contracts", "derived", "search"}, "complete": false}, first["freshness"])
	require.Equal(t, `{"entry_points":[{"file_path":"repo/src/a.go","id":"seed","name":"main"}],"freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"index":{"profile":"default"},"sections":{"communities":"unsupported","entry_points":"available","hotspots":"unsupported","relations":"pending","summary":"available"},"summary":{"files":1,"languages":[{"name":"go","nodes":4}],"primary_language":"go","total_nodes":4}}`, firstText)
	require.EqualValues(t, 1, released.Load())
	f.counts(t, 4, 4)
	ctx := WithSessionID(t.Context(), t.Name())
	srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
	imports := []any{map[string]any{"path": "repo/src/a.go", "import_count": float64(1)}}
	relations := rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{"operation": "outline", "format": "json"}, false)
	require.Equal(t, map[string]any{"relations": "pending", "summary": "available", "entry_points": "available", "communities": "unsupported", "hotspots": "unsupported"}, relations["sections"])
	relationsSummary := checkCommon(relations)
	require.NotContains(t, relationsSummary, "total_edges")
	require.NotContains(t, relations, "most_imported_files")
	require.Equal(t, map[string]any{"stage": "relations", "pending": []any{"contracts", "derived", "search"}, "complete": false}, relations["freshness"])
	f.publish(t, f.outlineContracts)
	f.reopen(t)
	f.counts(t, 4, 4)
	complete := rebuildWireJSON(t, srv, "get_repo_outline", nil, false)
	require.Equal(t, map[string]any{"relations": "available", "summary": "available", "entry_points": "available", "communities": "unsupported", "hotspots": "unsupported"}, complete["sections"])
	completeSummary := checkCommon(complete)
	require.Equal(t, float64(3), completeSummary["total_edges"])
	require.Equal(t, imports, complete["most_imported_files"])
	require.Equal(t, map[string]any{"stage": "contracts", "pending": []any{"derived", "search"}}, complete["freshness"])
	require.EqualValues(t, 3, opened.Load())
	require.Equal(t, opened.Load(), released.Load())
	wrongCtx := outlineBoundContext(srv, "outline-wrong-owner", "", map[string]bool{"other": true})
	wrong := rebuildWireJSONContext(t, wrongCtx, srv, "get_repo_outline", map[string]any{"format": "json"}, false)
	require.Equal(t, float64(0), wrong["summary"].(map[string]any)["files"])
	require.Equal(t, float64(0), wrong["summary"].(map[string]any)["total_nodes"])
	require.Equal(t, "available", wrong["sections"].(map[string]any)["relations"])

	mixed := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, []string{"python"})
	mixed.publish(t, mixed.outlineRelations)
	mixed.counts(t, 4, 4)
	got, mixedText := readOutlineJSON(rebuildFixtureServer(t, mixed, mixed.pin))
	require.Equal(t, map[string]any{"relations": "links_not_available", "summary": "available", "entry_points": "available", "communities": "unsupported", "hotspots": "unsupported"}, got["sections"])
	mixedSummary := checkCommon(got)
	require.NotContains(t, mixedSummary, "total_edges")
	require.NotContains(t, got, "most_imported_files")
	require.Equal(t, map[string]any{"stage": "relations", "pending": []any{"contracts", "derived", "search"}, "complete": false, "coverage": "links not available for python"}, got["freshness"])
	require.Equal(t, `{"entry_points":[{"file_path":"repo/src/a.go","id":"seed","name":"main"}],"freshness":{"complete":false,"coverage":"links not available for python","pending":["contracts","derived","search"],"stage":"relations"},"index":{"profile":"default"},"sections":{"communities":"unsupported","entry_points":"available","hotspots":"unsupported","relations":"links_not_available","summary":"available"},"summary":{"files":1,"languages":[{"name":"go","nodes":4}],"primary_language":"go","total_nodes":4}}`, mixedText)

	manifest := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil)
	manifest.counts(t, 0, 0)
	pending := rebuildWireJSON(t, rebuildFixtureServer(t, manifest, manifest.pin), "get_repo_outline", nil, true)
	require.Equal(t, "stage_pending", pending["error_code"])
	require.Equal(t, map[string]any{"need": "file_graph", "published": "manifest"}, pending["data"])
	require.NotContains(t, pending, "summary")
}

func TestRebuildMCPLeaseExcludesSibling(t *testing.T) {
	const sibling = "sibling/src/b.go::Reachable"
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 3, store_pebble.StageFileGraph, nil)
	f.counts(t, 4, 0)
	snap := f.head.OpenSnapshot()
	row, err := snap.GetNodeContext(t.Context(), sibling)
	closeErr := snap.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	require.NotNil(t, row)
	require.Equal(t, "sibling", row.RepoPrefix)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
	}
	t.Run("symbol", func(t *testing.T) {
		got := rebuildWireJSON(t, srv, "get_symbol", map[string]any{"id": sibling}, false)
		require.Equal(t, "symbol_not_found", got["condition"])
		require.Equal(t, "declarations", got["scope"])
		require.NotContains(t, got, "file_path")
	})
	t.Run("outline", func(t *testing.T) {
		got := rebuildWireJSON(t, srv, "get_repo_outline", map[string]any{"format": "json"}, false)
		require.Equal(t, float64(3), got["summary"].(map[string]any)["total_nodes"])
		require.Equal(t, "pending", got["sections"].(map[string]any)["relations"])
	})
}

func TestRebuildMCPProfileSearch(t *testing.T) {
	for _, profile := range []store_pebble.Profile{store_pebble.DefaultProfile, store_pebble.FullProfile} {
		t.Run(string(profile), func(t *testing.T) {
			f := stageRebuildProfile(t, profile, 1, store_pebble.StageSearch, nil)
			if profile == store_pebble.DefaultProfile {
				f.counts(t, 3, 3)
			} else {
				f.counts(t, 7, 12)
			}
			snap := f.head.OpenSnapshot()
			t.Cleanup(func() { require.NoError(t, snap.Close()) })
			docs, err := snap.SymbolFTSCount()
			require.NoError(t, err)
			require.Equal(t, snap.NodeCount(), docs, "saved FTS documents must admit ranked search")
			srv, native := rebuildFixtureServer(t, f, f.pin), rebuildFixtureServer(t, f, nil)
			nativeRank, ok := native.graph.(interface {
				SearchSymbolsRepoScopedContext(context.Context, string, []string, int) ([]graph.SymbolHit, error)
			})
			require.True(t, ok, "native JSON omits scores; read them from its ranked store")
			for i, text := range []string{"ctx", "path", "ctx ctx", "seed"} {
				args := map[string]any{"query": text, "assist": "off", "limit": 1, "repo": "repo"}
				got := rebuildWireJSON(t, srv, "search_symbols", args, false)
				want := rebuildWireJSON(t, native, "search_symbols", args, false)
				requireRebuildProfile(t, got, profile)
				ids := rebuildResultIDs(t, got, "results")
				require.Len(t, ids, 1, text)
				require.Equal(t, want["total"], got["total"], text)

				args["limit"] = docs + 1
				wantNote := 2*(i+1) == momentumReadThreshold // two MCP calls per query on each server
				nativeAll := rebuildWireJSON(t, native, "search_symbols", args, false, wantNote)
				nativeIDs := rebuildResultIDs(t, nativeAll, "results")
				require.Equal(t, float64(len(nativeIDs)), nativeAll["total"], text)

				hits, err := nativeRank.SearchSymbolsRepoScopedContext(t.Context(), text, []string{"repo"}, docs+1)
				require.NoError(t, err, text)
				require.NotEmpty(t, hits, text)
				require.Len(t, hits, len(nativeIDs), text)
				var top []string
				for i, hit := range hits {
					require.Equal(t, nativeIDs[i], hit.NodeID, text)
					if hit.Score == hits[0].Score {
						top = append(top, hit.NodeID)
					}
				}
				if text == "seed" {
					require.Equal(t, []string{"seed"}, top, "unique exact-name result in both profiles")
				}
				if text == "path" || text == "ctx" && profile == store_pebble.DefaultProfile {
					require.ElementsMatch(t, []string{"seed", "middle", "tail"}, top, text)
				}
				if len(top) == 1 {
					require.Equal(t, rebuildResultIDs(t, want, "results"), ids, text)
				} else {
					require.Contains(t, top, ids[0], text)
					require.Equal(t, slices.Min(top), ids[0], text)
				}
				if text == "ctx ctx" && profile == store_pebble.FullProfile {
					require.Contains(t, []string{"local", "param", "generic", "closure"}, ids[0])
				}

				ordered := slices.Clone(hits)
				sort.SliceStable(ordered, func(i, j int) bool {
					if ordered[i].Score != ordered[j].Score {
						return ordered[i].Score > ordered[j].Score
					}
					return ordered[i].NodeID < ordered[j].NodeID
				})
				expected := make([]string, len(ordered))
				for i, hit := range ordered {
					expected[i] = hit.NodeID
				}
				pinnedAll := rebuildWireJSON(t, srv, "search_symbols", args, false, wantNote)
				require.Equal(t, expected, rebuildResultIDs(t, pinnedAll, "results"), text)
				require.Equal(t, nativeAll["total"], pinnedAll["total"], text)
			}
			const session = "rebuild-profile-search"
			srv.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
			ctx := WithSessionID(t.Context(), session)
			alias := rebuildWireJSONContext(t, ctx, srv, "search", map[string]any{
				"operation": "symbols",
				"query":     "path",
				"options":   map[string]any{"limit": 1, "assist": "off"},
				"format":    "json",
			}, false)
			requireRebuildProfile(t, alias, profile)
			require.Len(t, rebuildResultIDs(t, alias, "results"), 1)
			got := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "search_symbols", map[string]any{"query": "ctx ctx", "assist": "off", "format": "toon"}), false)
			require.True(t, strings.HasPrefix(got, "stage=search pending=[] index.profile="+string(profile)+"\n"), got)
		})
	}
}

func TestRebuildMCPSessionMomentum(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	f.counts(t, 3, 3)
	args := map[string]any{"query": "seed", "assist": "off", "format": "json"}
	for _, name := range []string{"native", "pinned"} {
		t.Run(name, func(t *testing.T) {
			var pin func(context.Context) (*store_pebble.Snapshot, func(), error)
			if name == "pinned" {
				pin = f.pin
			}
			srv := rebuildFixtureServer(t, f, pin)
			check := func(ctx context.Context, wantNote bool) {
				t.Helper()
				frame := callToolFrame(t, srv, ctx, "search_symbols", args)
				var body map[string]any
				require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, false, wantNote)), &body))
				require.Equal(t, []string{"seed"}, rebuildResultIDs(t, body, "results"))
				if pin != nil {
					requireRebuildProfile(t, body, f.profile)
				} else {
					require.NotContains(t, body, "index")
				}
			}
			ctx := WithSessionID(t.Context(), "rebuild-momentum-"+name)
			for read := 1; read <= momentumReadThreshold+1; read++ {
				check(ctx, read == momentumReadThreshold)
			}
			check(WithSessionID(t.Context(), "rebuild-momentum-fresh"), false)
		})
	}
}

func TestRebuildMCPPinnedResponseRecut(t *testing.T) {
	// Seven hits with a realistic long repo-relative path cross the capture floor.
	file := "repo/src/" + strings.Repeat("capture", 16) + ".go"
	f := stageRebuildProfileAtPath(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil, file)
	f.counts(t, 7, 12)
	var opens atomic.Int32
	srv := rebuildFixtureServer(t, f, func(ctx context.Context) (*store_pebble.Snapshot, func(), error) {
		opens.Add(1)
		return f.pin(ctx)
	})
	ctx := WithSessionID(t.Context(), "rebuild-recut")
	args := map[string]any{"query": "ctx", "assist": "off", "format": "json", "max_bytes": 0}
	text := rebuildWireText(t, callToolFrame(t, srv, ctx, "search_symbols", args), false)
	require.Greater(t, len(text), minCapturedResponseBytes)
	var searchReply map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &searchReply))
	require.ElementsMatch(t, []string{"seed", "middle", "tail", "local", "param", "generic", "closure"}, rebuildResultIDs(t, searchReply, "results"))
	requireRebuildProfile(t, searchReply, f.profile)
	readJSON := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		var body map[string]any
		wire := rebuildWireText(t, callToolFrame(t, srv, ctx, tool, args), false)
		require.NoError(t, json.Unmarshal([]byte(wire), &body))
		return body
	}
	stats := readJSON("ctx_stats", nil)
	require.Equal(t, float64(1), stats["count"])
	entries, ok := stats["buffered"].([]any)
	require.True(t, ok)
	require.Len(t, entries, 1)
	entry, ok := entries[0].(map[string]any)
	require.True(t, ok)
	id, ok := entry["response_id"].(string)
	require.True(t, ok)
	require.NotEmpty(t, id)
	require.Equal(t, "search_symbols", entry["tool"])

	selector := map[string]any{"response_id": id}
	recut := readJSON("ctx_slice", selector)
	require.Equal(t, id, recut["response_id"])
	content, ok := recut["content"].(string)
	require.True(t, ok)
	require.JSONEq(t, text, content)
	other := WithSessionID(t.Context(), "rebuild-recut-other")
	refusal := callToolFrame(t, srv, other, "ctx_slice", selector)
	require.Contains(t, rebuildWireText(t, refusal, true), "no buffered response with id "+id)
	require.EqualValues(t, 1, opens.Load(), "re-cutting does not pin the graph again")

	refusal = callToolFrame(t, srv, ctx, "search_symbols", map[string]any{"query": "ctx", "corpus": "content"})
	require.Contains(t, rebuildWireText(t, refusal, true), `"error_code":"unsupported"`)
	require.Equal(t, recut, readJSON("ctx_slice", nil), "a refusal must not replace the latest capture")
	require.EqualValues(t, 2, opens.Load(), "only the two original graph reads acquire a pin")
}

func TestRebuildMCPProfileWalk(t *testing.T) {
	for _, profile := range []store_pebble.Profile{store_pebble.DefaultProfile, store_pebble.FullProfile} {
		t.Run(string(profile), func(t *testing.T) {
			f := stageRebuildProfile(t, profile, 1, store_pebble.StageSearch, nil)
			saved := f.head.OpenSnapshot()
			t.Cleanup(func() { require.NoError(t, saved.Close()) })
			require.Nil(t, saved.GetNode(f.danglingID))
			require.Len(t, saved.GetInEdges(f.danglingID), 1)
			require.Positive(t, saved.EdgeCount())
			srv, native := rebuildFixtureServer(t, f, f.pin), rebuildFixtureServer(t, f, nil)
			for _, dir := range []string{"out", "in", "both"} {
				seed := "seed"
				if dir == "in" {
					seed = "tail"
				}
				args := map[string]any{"id": seed, "direction": dir, "edge_kinds": "calls,imports,references,tests,implements,calls", "max_depth": 2}
				got := rebuildWireJSON(t, srv, "walk_graph", args, false)
				want := rebuildWireJSON(t, native, "walk_graph", args, false)
				requireRebuildProfile(t, got, profile)
				ids := rebuildResultIDs(t, got, "nodes")
				require.Contains(t, ids, "middle")
				require.NotContains(t, ids, f.danglingID)
				require.Equal(t, rebuildResultIDs(t, want, "nodes"), ids)
				require.Equal(t, want["edges"], got["edges"])
				require.Equal(t, want["total_nodes"], got["total_nodes"])
			}
			got := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "walk_graph", map[string]any{"id": "seed", "format": "gcx"}), false)
			header, _, _ := strings.Cut(got, "\n")
			require.Contains(t, header, "index.profile="+string(profile)+" pending=[] stage=search")
			limited := rebuildWireJSON(t, srv, "walk_graph", map[string]any{"id": "seed", "token_budget": 8}, false)
			require.Equal(t, []string{"seed"}, rebuildResultIDs(t, limited, "nodes"))
			require.Equal(t, true, limited["budget_hit"])
		})
	}
	t.Run("alias_scope", func(t *testing.T) {
		f := stageRebuildProfile(t, store_pebble.DefaultProfile, 3, store_pebble.StageSearch, nil)
		f.counts(t, 4, 4)
		root := t.TempDir()
		checkout := filepath.Join(root, "repo")
		require.NoError(t, os.Mkdir(checkout, 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(root, "sibling"), 0o755))
		alias := filepath.Join(root, "alias")
		require.NoError(t, os.Symlink(checkout, alias))
		real, err := filepath.EvalSymlinks(alias)
		require.NoError(t, err)
		canonical, err := filepath.EvalSymlinks(checkout)
		require.NoError(t, err)
		require.Equal(t, canonical, real)
		srv := rebuildFixtureServer(t, f, f.pin)
		wide := rebuildWireJSON(t, srv, "walk_graph", map[string]any{"id": "seed", "edge_kinds": "calls"}, false)
		require.Contains(t, rebuildResultIDs(t, wide, "nodes"), "sibling/src/b.go::Reachable")
		const session = "rebuild-profile-walk"
		srv.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
		ctx := WithSessionCWD(WithSessionID(t.Context(), session), alias)
		frame := callToolFrame(t, srv, ctx, "trace", map[string]any{
			"operation": "walk",
			"target":    map[string]any{"symbol": "seed"},
			"options":   map[string]any{"repo": "repo", "edge_kinds": "calls"},
		})
		text := rebuildWireText(t, frame, false)
		var narrow map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &narrow))
		requireRebuildProfile(t, narrow, f.profile)
		require.Equal(t, []string{"seed", "middle", "tail"}, rebuildResultIDs(t, narrow, "nodes"))
		require.Contains(t, text, "repo/src/a.go")
		require.NotContains(t, text, alias)
	})
}

func TestRebuildMCPReadPinAcrossPublish(t *testing.T) {
	old := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	next := stageRebuildProfile(t, store_pebble.FullProfile, 2, store_pebble.StageSearch, nil)
	old.counts(t, 3, 3)
	next.counts(t, 7, 12)
	var opens, releases atomic.Int32
	current := old
	srv := rebuildFixtureServer(t, old, func(context.Context) (*store_pebble.Snapshot, func(), error) {
		snap := current.head.OpenSnapshot()
		if opens.Add(1) == 1 {
			// Switch only after the first snapshot exists and before the leaf starts.
			current = next
		}
		return snap, func() { releases.Add(1) }, nil
	})
	args := map[string]any{"id": "seed", "edge_kinds": "calls", "max_depth": 2}
	got := rebuildWireJSON(t, srv, "walk_graph", args, false)
	requireRebuildProfile(t, got, old.profile)
	require.Equal(t, []string{"seed", "middle", "tail"}, rebuildResultIDs(t, got, "nodes"), "first leaf must read the original pin")
	require.EqualValues(t, 1, opens.Load())
	require.EqualValues(t, 1, releases.Load())
	got = rebuildWireJSON(t, srv, "walk_graph", args, false)
	requireRebuildProfile(t, got, next.profile)
	require.Contains(t, rebuildResultIDs(t, got, "nodes"), "replacement")
	require.EqualValues(t, 2, opens.Load())
	require.EqualValues(t, 2, releases.Load())
	next.reopen(t)
	next.counts(t, 7, 12)
	require.Equal(t, got, rebuildWireJSON(t, rebuildFixtureServer(t, next, next.pin), "walk_graph", args, false))

	stage := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageDerived, nil)
	stage.counts(t, 3, 3)
	var published atomic.Bool
	stagedServer := rebuildFixtureServer(t, stage, func(ctx context.Context) (*store_pebble.Snapshot, func(), error) {
		snap := stage.head.OpenSnapshot()
		if published.CompareAndSwap(false, true) {
			if _, err := stage.head.PublishStage(ctx, stage.search); err != nil {
				_ = snap.Close()
				return nil, nil, err
			}
		}
		return snap, func() {}, nil
	})
	searchArgs := map[string]any{"query": "path", "assist": "off", "limit": 1}
	pending := rebuildWireJSON(t, stagedServer, "search_symbols", searchArgs, true)
	require.Equal(t, "stage search is pending (published through derived)", pending["message"])
	first := rebuildWireJSON(t, stagedServer, "search_symbols", searchArgs, false)
	requireRebuildProfile(t, first, stage.profile)
	require.Len(t, rebuildResultIDs(t, first, "results"), 1)
	cursor, ok := first["next_cursor"].(string)
	require.True(t, ok, first)
	require.NotEmpty(t, cursor)
	searchArgs["cursor"] = cursor
	second := rebuildWireJSON(t, stagedServer, "search_symbols", searchArgs, false)
	requireRebuildProfile(t, second, stage.profile)
	require.NotEqual(t, rebuildResultIDs(t, first, "results"), rebuildResultIDs(t, second, "results"))
	stage.counts(t, 3, 3)
	stagedServer.pinRebuildSnapshot = rebuildFixturePin(next.pin)
	frame := callToolFrame(t, stagedServer, t.Context(), "search_symbols", searchArgs)
	refusal := rebuildWireText(t, frame, true)
	require.Contains(t, refusal, "query, scope, or view changed")
	require.NotContains(t, refusal, `"results"`)
	require.NotContains(t, refusal, `"profile"`)
	next.counts(t, 7, 12)
}

func TestRebuildMCPReadRefusals(t *testing.T) {
	pending := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageFileGraph, nil)
	pending.counts(t, 3, 0)
	srv := rebuildFixtureServer(t, pending, pending.pin)
	got := rebuildWireJSON(t, srv, "search_symbols", map[string]any{"query": "ctx", "assist": "off"}, true)
	require.Equal(t, "stage_pending", got["error_code"])
	require.Equal(t, "stage search is pending (published through file_graph)", got["message"])
	require.Equal(t, map[string]any{"need": "search", "published": "file_graph"}, got["data"])
	require.Equal(t, map[string]any{"stage": "file_graph", "pending": []any{"relations", "contracts", "derived", "search"}, "complete": false}, got["freshness"])
	require.NotContains(t, got, "results")
	decls := rebuildWireJSON(t, srv, "search_symbols", map[string]any{"query": "name:seed", "assist": "off"}, false)
	require.Equal(t, []string{"seed"}, rebuildResultIDs(t, decls, "results"))
	require.Equal(t, "declarations", decls["scope"])
	require.Equal(t, "lexical_name", decls["ranking"])
	require.Equal(t, got["freshness"], decls["freshness"])
	pending.counts(t, 3, 0)
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	f.counts(t, 3, 3)
	srv = rebuildFixtureServer(t, f, f.pin)
	got = rebuildWireJSON(t, srv, "walk_graph", map[string]any{"id": "seed", "edge_kinds": "contains", "format": "gcx"}, true)
	require.Equal(t, string(ErrCodeInvalidArgument), got["error_code"])
	require.Contains(t, got["message"], `unknown edge kind "contains"`)
	got = rebuildWireJSON(t, srv, "walk_graph", map[string]any{"id": "seed", "edge_kinds": "defines", "format": "gcx"}, true)
	require.Equal(t, "group_off", got["error_code"])
	require.Equal(t, "graph group is off: structure (index.profile=default)", got["message"])
	requireRebuildProfile(t, got, f.profile)
	got = rebuildWireJSON(t, srv, "search_symbols", map[string]any{"query": "ctx kind:param", "assist": "off"}, true)
	require.Equal(t, "group_off", got["error_code"])
	require.Equal(t, "graph group is off: locals and parameters (index.profile=default)", got["message"])
	got = rebuildWireJSON(t, srv, "search_symbols", map[string]any{"query": "ctx", "corpus": "content", "format": "toon"}, true)
	require.Equal(t, "unsupported", got["error_code"])
	require.Equal(t, "content search family is not built: unsupported operation", got["message"])
	require.NotContains(t, got, "results")
	for _, tc := range []struct {
		name string
		caps []graphview.CapabilityID
	}{
		{"vector", []graphview.CapabilityID{graphview.CapSearchVector}},
		{"hybrid", []graphview.CapabilityID{graphview.CapSearchText, graphview.CapSearchVector}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"query": "ctx", "assist": "off", requiredCapabilitiesArgName: tc.caps}
			refusal := rebuildWireJSON(t, srv, "search_symbols", args, true)
			require.Equal(t, "unsupported", refusal["error_code"])
			require.NotContains(t, refusal, "results")
			require.NotContains(t, refusal, "next_cursor")
			f.counts(t, 3, 3)
		})
	}
	t.Run("manifest_declarations", func(t *testing.T) {
		manifest := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil)
		manifest.counts(t, 0, 0)
		srv := rebuildFixtureServer(t, manifest, manifest.pin)
		got := rebuildWireJSON(t, srv, "search_symbols", map[string]any{"query": "name:seed", "assist": "off"}, true)
		require.Equal(t, "stage_pending", got["error_code"])
		require.Equal(t, map[string]any{"need": "file_graph", "published": "manifest"}, got["data"])
		require.Equal(t, false, got["freshness"].(map[string]any)["complete"])
		require.NotContains(t, got, "results")
		require.NotContains(t, got, "next_cursor")
	})
	t.Run("off_group_before_stage", func(t *testing.T) {
		got := rebuildWireJSON(t, rebuildFixtureServer(t, pending, pending.pin), "walk_graph", map[string]any{"id": "seed", "edge_kinds": "defines"}, true)
		require.Equal(t, "group_off", got["error_code"])
		require.Equal(t, map[string]any{"profile": string(pending.profile)}, got["index"])
		require.Equal(t, map[string]any{
			"stage": "file_graph", "pending": []any{"relations", "contracts", "derived", "search"},
		}, got["freshness"])
		require.NotContains(t, got, "nodes")
	})
	t.Run("community", func(t *testing.T) {
		got := rebuildWireJSON(t, rebuildFixtureServer(t, f, f.pin), "walk_graph", map[string]any{"id": "seed", "community": "some-community"}, true)
		require.Equal(t, "unsupported", got["error_code"])
		require.Equal(t, "community filter: unsupported operation", got["message"])
		require.NotContains(t, got, "nodes")
	})
	t.Run("unknown_corpus", func(t *testing.T) {
		got := rebuildWireJSON(t, rebuildFixtureServer(t, f, f.pin), "search_symbols", map[string]any{"query": "ctx", "corpus": "docz"}, true)
		require.Equal(t, string(ErrCodeInvalidArgument), got["error_code"])
		require.Equal(t, `invalid corpus: "docz" (want code, docs, content, or all)`, got["message"])
		require.NotContains(t, got, "results")
	})
	t.Run("search_read_failure", func(t *testing.T) {
		rebuildCheckSearchReadFailure(t, f)
	})
	t.Run("cancel_pinned_worker", func(t *testing.T) {
		rebuildCheckCanceledRead(t)
	})
}

func TestRebuildMCPContractStage(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	f.counts(t, 3, 3)
	srv := rebuildFixtureServer(t, f, f.pin)
	const session = "rebuild-contracts"
	srv.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"search_kind", "search_symbols", map[string]any{"query": "name:seed kind:config_key"}},
		{"walk_kind", "walk_graph", map[string]any{"id": "seed", "edge_kinds": "matches"}},
		{"contract_id", "walk_graph", map[string]any{"id": "config::PORT"}},
		{"required", "search_symbols", map[string]any{"query": "ctx", requiredCapabilitiesArgName: []any{"graph.contracts"}}},
		{"facade", "trace", map[string]any{"operation": "walk", "target": map[string]any{"symbol": "seed"}, "options": map[string]any{"edge_kinds": "reads_config"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.tool == "trace" {
				ctx = WithSessionID(ctx, session)
			}
			got := rebuildWireJSONContext(t, ctx, srv, tc.tool, tc.args, true)
			require.Equal(t, "stage_pending", got["error_code"])
			require.Equal(t, "stage contracts is pending (published through search)", got["message"])
			require.Equal(t, map[string]any{"need": "contracts", "published": "search"}, got["data"])
			require.Equal(t, map[string]any{"stage": "search", "pending": []any{}, "complete": false}, got["freshness"])
			require.NotContains(t, got, "results")
			require.NotContains(t, got, "nodes")
			require.NotContains(t, got, "next_cursor")
		})
	}
	// A core walk on a real Relations head does not need Contracts.
	relations := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageRelations, nil)
	relations.counts(t, 3, 3)
	core := rebuildWireJSON(t, rebuildFixtureServer(t, relations, relations.pin), "walk_graph", map[string]any{"id": "seed"}, false)
	require.Equal(t, []string{"seed", "middle", "tail"}, rebuildResultIDs(t, core, "nodes"))
}

func TestRebuildMCPCheckoutPaths(t *testing.T) {
	const rel = "src/a.go"
	f := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil, rel)
	f.counts(t, 3, 3)
	main, linked := t.TempDir(), t.TempDir()
	for _, dir := range []string{main, linked} {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package fixture\n"), 0o644))
	}
	srv := rebuildFixtureServer(t, f, f.pin)
	srv.indexer = indexer.New(srv.graph, testRegistry(), config.IndexConfig{}, zap.NewNop())
	srv.indexer.SetRootPath(main)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo", CheckoutRoot: linked}, nil
	}
	for _, tc := range []struct {
		tool string
		rows string
		args map[string]any
	}{
		{"search_symbols", "results", map[string]any{"query": "name:seed", "assist": "off", "format": "json"}},
		{"walk_graph", "nodes", map[string]any{"id": "seed", "format": "json"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			got := rebuildWireJSON(t, srv, tc.tool, tc.args, false)
			rows := got[tc.rows].([]any)
			require.NotEmpty(t, rows)
			for _, value := range rows {
				row := value.(map[string]any)
				require.Equal(t, rel, row["file_path"])
				require.Equal(t, filepath.Join(linked, rel), row["absolute_file_path"])
			}
		})
	}
	args := map[string]any{"query": "ctx", "limit": 1, "assist": "off", "format": "json"}
	first := rebuildWireJSON(t, srv, "search_symbols", args, false)
	cursor, ok := first["next_cursor"].(string)
	require.True(t, ok, first)
	require.NotEmpty(t, cursor)
	linked = main // same saved publication, different selected checkout
	args["cursor"] = cursor
	got := rebuildWireJSON(t, srv, "search_symbols", args, true)
	require.Contains(t, got["message"], "query, scope, or view changed")
	require.NotContains(t, got, "results")
}

func TestRebuildMCPFacadeOptions(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	f.counts(t, 3, 3)
	srv := rebuildFixtureServer(t, f, f.pin)
	for _, tc := range []struct {
		name string
		caps []any
	}{
		{"vector", []any{"search.vector"}},
		{"hybrid", []any{"search.text", "search.vector"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
			ctx := WithSessionID(t.Context(), t.Name())
			for _, args := range []map[string]any{
				{"operation": "symbols", "query": "ctx", requiredCapabilitiesArgName: tc.caps},
				{"operation": "symbols", "query": "ctx", "options": map[string]any{requiredCapabilitiesArgName: tc.caps}},
			} {
				got := rebuildWireJSONContext(t, ctx, srv, "search", args, true)
				require.Equal(t, "unsupported", got["error_code"])
				require.NotContains(t, got, "results")
				require.NotContains(t, got, "next_cursor")
			}
		})
	}
	for _, tc := range []struct {
		format  string
		comment string
		body    string
	}{
		{"mermaid", "%% ", "graph LR\n"},
		{"dot", "// ", "digraph gortex {\n"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
			ctx := WithSessionID(t.Context(), t.Name())
			var texts []string
			for _, output := range []map[string]any{{"format": tc.format}, {"output": map[string]any{"format": tc.format}}} {
				output["operation"] = "walk"
				output["target"] = map[string]any{"symbol": "seed"}
				text := rebuildWireText(t, callToolFrame(t, srv, ctx, "trace", output), false)
				require.True(t, strings.HasPrefix(text, tc.comment+"stage=search pending=[] index.profile=default\n"+tc.body), text)
				texts = append(texts, text)
			}
			require.Equal(t, texts[0], texts[1])
		})
	}
}

func TestRebuildMCPDeclarationContinuation(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 4, store_pebble.StageFileGraph, nil)
	f.counts(t, 3, 0)
	srv := rebuildFixtureServer(t, f, f.pin)
	args := map[string]any{"query": "name:seed", "limit": 1, "assist": "off", "format": "json"}
	first := rebuildWireJSON(t, srv, "search_symbols", args, false)
	require.Len(t, rebuildResultIDs(t, first, "results"), 1)
	require.Equal(t, false, first["freshness"].(map[string]any)["complete"])
	cursor, ok := first["next_cursor"].(string)
	require.True(t, ok, first)
	require.NotEmpty(t, cursor)
	args["cursor"] = cursor
	second := rebuildWireJSON(t, srv, "search_symbols", args, false)
	require.ElementsMatch(t, []string{"seed", "middle"}, append(rebuildResultIDs(t, first, "results"), rebuildResultIDs(t, second, "results")...))
	require.Equal(t, first["freshness"], second["freshness"])
	require.Equal(t, "declarations", second["scope"])
	require.Equal(t, "lexical_name", second["ranking"])
	require.Equal(t, second, rebuildWireJSON(t, srv, "search_symbols", args, false))
}

func TestRebuildMCPRelationCoverage(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, []string{"python"})
	f.counts(t, 3, 3)
	srv := rebuildFixtureServer(t, f, f.pin)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"search_symbols", map[string]any{"query": "ctx", "limit": 1, "assist": "off"}},
		{"walk_graph", map[string]any{"id": "seed", "edge_kinds": "calls"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			got := rebuildWireJSON(t, srv, tc.tool, tc.args, true)
			require.Equal(t, "links_not_available", got["error_code"])
			require.Equal(t, map[string]any{"languages": []any{"python"}}, got["data"])
			require.Equal(t, map[string]any{"stage": "search", "pending": []any{}, "complete": false, "coverage": "links not available for python"}, got["freshness"])
			require.NotContains(t, got, "results")
			require.NotContains(t, got, "nodes")
			require.NotContains(t, got, "next_cursor")
		})
	}
}

type rebuildFrontierProbe struct {
	*store_pebble.Snapshot
	before func(context.Context, string)
}

func (p *rebuildFrontierProbe) VisitFrontier(ctx context.Context, id string, dir graph.Direction, kinds []graph.EdgeKind, visit func(graph.FrontierHop)) error {
	p.before(ctx, id)
	return p.Snapshot.VisitFrontier(ctx, id, dir, kinds, visit)
}

func TestRebuildMCPWalkFrontierCancellation(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageRelations, nil)
	f.counts(t, 3, 3)
	srv := rebuildFixtureServer(t, f, nil)
	snap := f.head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	witness, err := snap.Publication()
	require.NoError(t, err)
	type mark struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), mark{}, true))
	defer cancel()
	var ids []string
	var received context.Context
	var entryErr error
	probe := &rebuildFrontierProbe{Snapshot: snap, before: func(frontierCtx context.Context, id string) {
		ids = append(ids, id)
		if len(ids) == 1 {
			received, entryErr = frontierCtx, frontierCtx.Err()
			cancel()
		}
	}}
	read := &rebuildRead{snapshot: snap, witness: witness, engine: srv.engine.WithReader(probe)}
	ctx = context.WithValue(ctx, rebuildReadKey{}, read)
	var req mcp.CallToolRequest
	req.Params.Name = "walk_graph"
	req.Params.Arguments = map[string]any{"id": "seed", "max_depth": 1}
	result, err := srv.handleWalkGraph(ctx, req)
	require.Equal(t, []string{"seed"}, ids)
	require.NoError(t, entryErr)
	require.Equal(t, true, received.Value(mark{}))
	require.ErrorIs(t, received.Err(), context.Canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}

type rebuildBrokenSearch struct {
	*store_pebble.Snapshot
	rows atomic.Int32
}

var errRebuildSearchRead = errors.New("injected search read failure after materializing rows")

func (s *rebuildBrokenSearch) SearchSymbolBundlesContext(ctx context.Context, q string, limit int) ([]graph.SymbolBundle, error) {
	rows, err := s.Snapshot.SearchSymbolBundlesContext(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	s.rows.Add(int32(len(rows)))
	return nil, errRebuildSearchRead
}

func (s *rebuildBrokenSearch) SearchSymbolBundlesRepoScopedContext(ctx context.Context, q string, repos []string, limit int) ([]graph.SymbolBundle, error) {
	rows, err := s.Snapshot.SearchSymbolBundlesRepoScopedContext(ctx, q, repos, limit)
	if err != nil {
		return nil, err
	}
	s.rows.Add(int32(len(rows)))
	return nil, errRebuildSearchRead
}

func rebuildCheckSearchReadFailure(t *testing.T, f *rebuildProfileFixture) {
	t.Helper()
	f.counts(t, 3, 3)
	var releases atomic.Int32
	srv := rebuildFixtureServer(t, f, func(context.Context) (*store_pebble.Snapshot, func(), error) {
		return f.head.OpenSnapshot(), func() { releases.Add(1) }, nil
	})
	args := map[string]any{"query": "path", "assist": "off", "limit": 1}
	good := rebuildWireJSON(t, srv, "search_symbols", args, false)
	require.Len(t, rebuildResultIDs(t, good, "results"), 1)
	require.NotEmpty(t, good["next_cursor"])
	require.EqualValues(t, 1, releases.Load())
	cache := srv.symbolPages(t.Context())
	cache.mu.Lock()
	before := len(cache.entries)
	cache.mu.Unlock()
	require.Positive(t, before)

	var broken *rebuildBrokenSearch
	// Use the actual pin and search handler. Change only the adapter's read
	// leg so its real failure observer sees an error after saved rows exist.
	handler := srv.wrapToolHandler(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		read := rebuildReadFromContext(ctx)
		if read == nil {
			return nil, errors.New("search leaf ran without a snapshot")
		}
		broken = &rebuildBrokenSearch{Snapshot: read.snapshot}
		read.engine.SetSearch(search.NewSymbolSearcherBackend(broken))
		return srv.handleSearchSymbols(ctx, req)
	})
	var req mcp.CallToolRequest
	req.Params.Name = "search_symbols"
	req.Params.Arguments = args
	res, err := handler(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.True(t, res.IsError)
	require.NotNil(t, broken)
	require.Positive(t, broken.rows.Load())
	var refusal map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &refusal))
	require.Equal(t, "read_error", refusal["error_code"])
	require.Equal(t, errRebuildSearchRead.Error(), refusal["message"])
	require.NotContains(t, refusal, "results")
	require.NotContains(t, refusal, "next_cursor")
	cache.mu.Lock()
	after := len(cache.entries)
	cache.mu.Unlock()
	require.Equal(t, before, after)
	require.EqualValues(t, 2, releases.Load())
	f.counts(t, 3, 3)
}

func rebuildCheckCanceledRead(t *testing.T) {
	t.Helper()
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	f.counts(t, 3, 3)
	var opens, releases, lateReads atomic.Int32
	entered := make(chan string, 1)
	unblock := make(chan struct{})
	released := make(chan error, 1)
	head := f.head
	srv := rebuildFixtureServer(t, f, func(context.Context) (*store_pebble.Snapshot, func(), error) {
		opens.Add(1)
		return head.OpenSnapshot(), func() {
			if releases.Add(1) == 1 {
				// Closing the owning DB detects a leaked snapshot. The request
				// must have closed it before handing the lease back.
				released <- head.Close()
			}
		}, nil
	})
	guard, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(guard)
	defer func() {
		cancel()
		close(unblock)
		if opens.Load() != 0 {
			select {
			case err := <-released:
				f.head = nil // the release callback owned the close
				require.NoError(t, err)
			case <-guard.Done():
				t.Error("the request worker did not relinquish its lease")
			}
		}
	}()
	handler := srv.wrapToolHandler(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		read := rebuildReadFromContext(ctx)
		if read == nil {
			return nil, errors.New("walk leaf ran without a snapshot")
		}
		seed := read.snapshot.GetNode("seed")
		if seed == nil {
			return nil, errors.New("walk fixture seed is missing")
		}
		entered <- seed.ID
		select {
		case <-unblock:
		case <-guard.Done():
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lateReads.Add(1)
		_ = read.snapshot.GetNode("middle")
		return mcp.NewToolResultText("read after cancellation"), nil
	})
	var req mcp.CallToolRequest
	req.Params.Name = "walk_graph"
	done := make(chan error, 1)
	go func() {
		_, err := handler(ctx, req)
		done <- err
	}()
	select {
	case id := <-entered:
		require.Equal(t, "seed", id)
	case err := <-done:
		t.Fatalf("walk left before entering with a pin: %v", err)
	case <-guard.Done():
		t.Fatal("walk did not enter with a pin")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-guard.Done():
		t.Fatal("client did not receive cancellation")
	}
	require.EqualValues(t, 1, opens.Load())
	require.Zero(t, releases.Load(), "client cancellation must not release a running worker's pin")
	t.Cleanup(func() {
		require.Zero(t, lateReads.Load())
		require.EqualValues(t, 1, releases.Load())
	})
}

func TestRebuildMCPReadNativeControls(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	f.counts(t, 3, 3)
	srv := rebuildFixtureServer(t, f, nil)
	args := map[string]any{"id": "seed", "edge_kinds": "calls"}
	got := rebuildWireJSON(t, srv, "walk_graph", args, false)
	require.Equal(t, []string{"seed", "middle", "tail"}, rebuildResultIDs(t, got, "nodes"))
	require.NotContains(t, got, "index")
	other := rebuildFixtureServer(t, f, func(context.Context) (*store_pebble.Snapshot, func(), error) {
		panic("catalog-only operation must not open a snapshot")
	})
	res := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "graph_stats", nil), false)
	require.NotContains(t, res, "index.profile")
	require.Equal(t, 3, srv.graph.Stats().TotalNodes)
	sidecar, err := persistence.OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sidecar.Close()) })
	const key = "rebuild-native-sidecar"
	const body = "persisted note from the unchanged sidecar route"
	other.notes = newNotesManagerFromSidecar(sidecar, key, t.TempDir())
	before, err := sidecar.LoadNotesRows(key)
	require.NoError(t, err)
	require.Empty(t, before)
	saved := rebuildWireJSON(t, other, "save_note", map[string]any{"body": body, "no_autolink": true}, false)
	require.NotEmpty(t, saved["id"])
	require.NotContains(t, saved, "index")
	after, err := sidecar.LoadNotesRows(key)
	require.NoError(t, err)
	require.Len(t, after, 1)
	other.notes = newNotesManagerFromSidecar(sidecar, key, t.TempDir())
	queried := rebuildWireJSON(t, other, "query_notes", map[string]any{"text": body, "session_id": "all"}, false)
	require.Equal(t, float64(1), queried["total"])
	rows, ok := queried["notes"].([]any)
	require.True(t, ok, queried)
	require.Len(t, rows, 1)
	row, ok := rows[0].(map[string]any)
	require.True(t, ok, rows)
	require.Equal(t, saved["id"], row["id"])
	require.Equal(t, body, row["body"])
	require.NotContains(t, queried, "index")
	f.counts(t, 3, 3)
}
