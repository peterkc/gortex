package store_pebble

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/exporter"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestParsedFileGraphPublishesDeclarationsWithoutRelations(t *testing.T) {
	ctx := t.Context()
	w := Witness{Input: HeadDigest{1}, Recipe: HeadDigest{2}, Profile: FullProfile, Stage: StageManifest}
	manifest, err := PrepareManifest(ctx, t.TempDir(), []ManifestFile{{
		Path: "a.go", Language: "go", Size: 64, Kind: 'f', Content: HeadDigest{3}, Extractor: HeadDigest{4},
	}}, w, testHeadIncarnation)
	require.NoError(t, err)
	h, err := OpenHead(filepath.Join(t.TempDir(), "head"), testHeadIncarnation, FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	base, err := h.PublishStage(ctx, manifest)
	require.NoError(t, err)
	pinned := stageRead(t, h)
	pending, err := pinned.ManifestFile("a.go")
	require.NoError(t, err)
	require.Equal(t, HeadDigest{3}, pending.Content)

	worker, err := OpenBuild(filepath.Join(t.TempDir(), "worker"), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	dir := t.TempDir()
	unsaved, err := worker.PrepareFileGraph(ctx, dir, manifest.Witness, testHeadIncarnation)
	require.ErrorContains(t, err, "not every admitted file")
	require.Empty(t, unsaved.Files)
	decl := &graph.Node{ID: "a.go::F", Name: "F", FilePath: "a.go", Language: "go", Kind: graph.KindFunction}
	importNode := &graph.Node{ID: "a.go::import::other", Name: "other", FilePath: "a.go", Language: "go", Kind: graph.KindImport}
	receipt := graph.FileMetaRow{FilePath: "a.go", ContentHash: "digest", Size: 64, NodeCount: 2, Errors: "[2:3]"}
	facts := ParseFacts{
		Nodes: []*graph.Node{decl, importNode},
		Edges: []*graph.Edge{{From: decl.ID, To: "unresolved::G", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3}},
		File:  receipt,
	}
	require.NoError(t, worker.AddParsedFile("", facts))
	stage, err := worker.PrepareFileGraph(ctx, dir, manifest.Witness, testHeadIncarnation)
	require.NoError(t, err)
	require.Equal(t, base, stage.Base)
	require.NotEmpty(t, stage.Files)
	_, err = h.PublishStage(ctx, stage)
	require.NoError(t, err)
	current := stageRead(t, h)
	require.NoError(t, current.RequireStage(StageFileGraph))
	seen, err := current.FileMetadata("", "a.go")
	require.NoError(t, err)
	require.Equal(t, receipt, seen)
	require.Equal(t, 2, current.NodeCount())
	require.Len(t, current.FindNodesByName("F"), 1)
	require.Equal(t, graph.KindImport, current.GetNode(importNode.ID).Kind)
	require.Zero(t, current.EdgeCount())
	require.Empty(t, current.GetOutEdges(decl.ID))
	private, err := worker.pendingEdge(pendingEdgeKey(facts.Edges[0]))
	require.NoError(t, err)
	require.NotNil(t, private, "the raw parse edge must still exist for later stages")
	require.Nil(t, pinned.GetNode(decl.ID))
	var stagePending *ErrStagePending
	_, err = pinned.FileMetadata("", "a.go")
	require.ErrorAs(t, err, &stagePending)
	require.Equal(t, StageManifest, stagePending.Published)
	require.ErrorContains(t, worker.AddParsedFile("", facts), "repeated parse facts")
}

func TestParsedFileGraphKeepsFirstEdgePayload(t *testing.T) {
	const file = "a.go"
	// Sink(http.StatusCreated, http.StatusCreated) emits the same ArgOf
	// identity for both arguments, with different positional metadata.
	first := &graph.Edge{
		From: "unresolved::extern::net/http::StatusCreated", To: "unresolved::Sink",
		Kind: graph.EdgeArgOf, FilePath: file, Line: 3, Origin: graph.OriginASTInferred,
		Meta: map[string]any{"arg_position": 0},
	}
	second := *first
	second.Meta = map[string]any{"arg_position": 1}
	edges := []*graph.Edge{first, &second}
	native, err := store_sqlite.Open(filepath.Join(t.TempDir(), "oracle.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	native.AddBatch(nil, edges)
	want := native.GetOutEdges(first.From)
	require.Len(t, want, 1)

	worker := newBuild(t, FullProfile)
	require.NoError(t, worker.AddParsedFile("", ParseFacts{
		EffectiveLanguage: "go", Edges: edges, File: graph.FileMetaRow{FilePath: file},
	}))
	var got []*graph.Edge
	require.NoError(t, worker.RebuildView().VisitEdges(t.Context(), func(e *graph.Edge) error {
		got = append(got, e)
		return nil
	}))
	require.Len(t, got, 1)
	position, err := json.Marshal(want[0].Meta["arg_position"])
	require.NoError(t, err)
	require.Equal(t, "0", string(position))
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)
	require.Equal(t, wantJSON, gotJSON)
	requireRebuildLinkCustody(t, worker, first, rebuildEdgeCustody{proof: rebuildProofGoDataflowSource})
}

func TestStagedCloneCorpusMatchesSQLite(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dropShingles []uint64
		dropTokens   int
	}{
		{name: "original", dropShingles: []uint64{2, 19}, dropTokens: 37},
		{name: "removed"},
		{name: "readded", dropShingles: []uint64{5, 23}, dropTokens: 41},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const survivorID, droppedID, heldID = "a.go::Survivor", "b.go::Dropped", "z.py::Held"
			wantRows := []graph.CloneCorpusRow{{
				NodeID: survivorID, Shingles: []uint64{3, 1<<63 + 7},
				TokenCount: 31, Signature: "survivor-signature", Finalized: true,
			}}
			if tc.dropShingles != nil {
				wantRows = append(wantRows, graph.CloneCorpusRow{
					NodeID: droppedID, Shingles: tc.dropShingles, TokenCount: tc.dropTokens, Finalized: true,
				})
			}

			worker := newBuild(t, FullProfile)
			native, err := store_sqlite.Open(filepath.Join(t.TempDir(), "oracle.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, native.Close()) })
			keep := func(string) (bool, error) { return true, nil }
			var files []ManifestFile
			receipt := func(n *graph.Node, shingles []uint64) ParseFacts {
				files = append(files, ManifestFile{
					Path: n.FilePath, Language: n.Language, Size: 64, Kind: 'f', Content: HeadDigest{3}, Extractor: HeadDigest{4},
				})
				facts := ParseFacts{
					EffectiveLanguage: n.Language, Nodes: []*graph.Node{n},
					File: graph.FileMetaRow{FilePath: n.FilePath, Size: 64, NodeCount: 1},
				}
				if shingles != nil {
					facts.Shingles = map[string][]uint64{n.ID: shingles}
				}
				return facts
			}
			var rawNodes, stamps []*graph.Node
			var updates []graph.CloneCorpusSignatureUpdate
			for _, row := range wantRows {
				path, name, _ := strings.Cut(row.NodeID, "::")
				n := &graph.Node{
					ID: row.NodeID, Name: name, FilePath: path, Language: "go", Kind: graph.KindFunction,
					StartLine: 1, EndLine: 2,
					Meta: map[string]any{"fixture": name, "clone_tokens": row.TokenCount, "clone_shingles": row.Shingles},
				}
				rawNodes = append(rawNodes, n)
				require.NoError(t, worker.AddParsedFileSelected("", receipt(n, row.Shingles), keep, true))
				stamp := *n
				stamp.Meta = map[string]any{"fixture": name}
				if row.Signature != "" {
					stamp.Meta["clone_sig"] = row.Signature
				}
				stamps = append(stamps, &stamp)
				updates = append(updates, graph.CloneCorpusSignatureUpdate{NodeID: row.NodeID, Signature: row.Signature})
			}
			const signedID = "c.go::Signed"
			signedSig := clones.EncodeSignature(clones.Signature{1})
			signed := &graph.Node{
				ID: signedID, Name: "Signed", FilePath: "c.go", Language: "go", Kind: graph.KindMethod,
				StartLine: 1, EndLine: 2,
				Meta: map[string]any{"clone_tokens": 47, "clone_sig": signedSig, "fixture": "Signed"},
			}
			rawNodes = append(rawNodes, signed)
			require.NoError(t, worker.AddParsedFileSelected("", receipt(signed, nil), keep, true))
			signedStamp := *signed
			signedStamp.Meta = map[string]any{"clone_sig": signedSig, "fixture": "Signed"}
			stamps = append(stamps, &signedStamp)

			heldShingles := []uint64{7, 29}
			held := &graph.Node{
				ID: heldID, Name: "Held", FilePath: "z.py", Language: "python", Kind: graph.KindFunction,
				Meta: map[string]any{"clone_tokens": 43, "clone_shingles": heldShingles},
			}
			require.NoError(t, worker.AddRebuildDeferredFile("", receipt(held, heldShingles), keep))

			// Feed the same finalizer outcomes to both stores. This tests storage,
			// not the clone detector's survivor/drop decision.
			native.AddBatch(rawNodes, nil)
			require.NoError(t, native.BulkSetCloneSignatures("", updates))
			oracle, err := native.CloneCorpusPage("", "", len(wantRows)+1)
			require.NoError(t, err)
			require.Equal(t, wantRows, oracle)
			wantShingles, err := native.LoadCloneShingles("")
			require.NoError(t, err)
			require.Len(t, wantShingles, len(wantRows))
			for _, row := range wantRows {
				require.Equal(t, row.Shingles, wantShingles[row.NodeID])
			}

			var heldRaw []byte
			checkShingles := func(t *testing.T, s *Snapshot) {
				t.Helper()
				got, err := s.LoadCloneShingles("")
				require.NoError(t, err)
				require.Equal(t, wantShingles, got)
			}
			checkRelations := func(t *testing.T, s *Snapshot) {
				t.Helper()
				require.NoError(t, s.RequireStage(StageRelations))
				checkShingles(t, s)
				var pager graph.CloneCorpusPager = s
				after := ""
				for _, want := range oracle {
					page, err := pager.CloneCorpusPage("", after, 1)
					require.NoError(t, err)
					require.Equal(t, []graph.CloneCorpusRow{want}, page)
					after = page[0].NodeID
				}
				page, err := pager.CloneCorpusPage("", after, 1)
				require.NoError(t, err)
				require.Empty(t, page)
				page, err = pager.CloneCorpusPage("other-repo", "", 1)
				require.NoError(t, err)
				require.Empty(t, page)

				// AllNodes reads the primary rows used by full export. Compare the
				// clone-bearing metadata, not backend-specific node timestamps.
				nodes := s.AllNodes()
				require.NoError(t, s.ReadError())
				require.Len(t, nodes, len(oracle)+2) // One signed-only node and one held node have no sidecar.
				signedNode := s.GetNode(signedID)
				require.NotNil(t, signedNode)
				require.Equal(t, signedSig, signedNode.Meta["clone_sig"])
				for _, n := range nodes {
					if n.ID == heldID {
						continue
					}
					exported := native.GetNode(n.ID)
					require.NotNil(t, exported)
					require.Equal(t, exported.Meta, n.Meta, n.ID)
					require.NotContains(t, n.Meta, "clone_tokens")
					require.NotContains(t, n.Meta, "clone_shingles")
				}
				var nativeExport, rebuildExport bytes.Buffer
				opts := exporter.Options{Languages: []string{"go"}}
				_, err = exporter.WriteCypher(&nativeExport, native, opts)
				require.NoError(t, err)
				_, err = exporter.WriteCypher(&rebuildExport, s, opts)
				require.NoError(t, err)
				require.Equal(t, nativeExport.String(), rebuildExport.String())
				raw, err := point(s, pendingNodeKey(heldID), copyValue)
				require.NoError(t, err)
				require.Equal(t, heldRaw, raw, "held declaration must retain its original bytes")
			}

			headPath := filepath.Join(t.TempDir(), "head")
			if !t.Run("publish", func(t *testing.T) {
				h, err := OpenHead(headPath, testHeadIncarnation, FullProfile)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, h.Close()) })
				w := Witness{Input: HeadDigest{1}, Recipe: HeadDigest{2}, Profile: FullProfile, Stage: StageManifest}
				manifest, err := PrepareManifest(ctx, t.TempDir(), files, w, testHeadIncarnation)
				require.NoError(t, err)
				_, err = h.PublishStage(ctx, manifest)
				require.NoError(t, err)
				fg, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, testHeadIncarnation)
				require.NoError(t, err)
				base, err := worker.RetainFileGraph(ctx, fg)
				require.NoError(t, err)
				_, err = h.PublishStage(ctx, fg)
				require.NoError(t, err)
				fileGraph := stageRead(t, h)
				checkShingles(t, fileGraph)
				rawSigned := fileGraph.GetNode(signedID)
				require.NotNil(t, rawSigned)
				require.Equal(t, signed.Meta, rawSigned.Meta)
				heldRaw, err = point(fileGraph, pendingNodeKey(heldID), copyValue)
				require.NoError(t, err)
				require.NotEmpty(t, heldRaw)
				page, err := fileGraph.CloneCorpusPage("", "", 1)
				var pending *ErrStagePending
				require.ErrorAs(t, err, &pending)
				require.Equal(t, StageFileGraph, pending.Published)
				require.Empty(t, page)

				require.NoError(t, worker.IsolateRebuildLinks(ctx))
				require.NoError(t, worker.ApplyRebuildCloneRelations(ctx, func(emit func(*graph.Node) error, _ func(*graph.Edge) error) error {
					for _, n := range stamps {
						if err := emit(n); err != nil {
							return err
						}
					}
					return nil
				}))
				require.NoError(t, worker.RestoreRebuildDeclarations(ctx))
				require.NoError(t, worker.CheckRebuildIsolationCoverage([]string{"python"}))
				relations, err := worker.PrepareRelations(ctx, t.TempDir(), base, nil)
				require.NoError(t, err)
				_, err = h.PublishStage(ctx, relations)
				require.NoError(t, err)
				checkRelations(t, stageRead(t, h))
				checkShingles(t, fileGraph)
				_, err = fileGraph.CloneCorpusPage("", "", 1)
				require.ErrorAs(t, err, &pending, "publishing Relations cannot promote a pinned FileGraph snapshot")
			}) {
				return
			}
			h, err := OpenHead(headPath, testHeadIncarnation, FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, h.Close()) })
			checkRelations(t, stageRead(t, h))
		})
	}
}
