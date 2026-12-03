package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRelationsStageGoMissingMethodOwnerReceipt(t *testing.T) {
	const file = "pkg/methods.go"
	const owner = file + "::Owner"
	parsed, err := languages.NewGoExtractor().Extract(file, []byte(`package p
func (r *Owner) Handle() {}
`))
	require.NoError(t, err)
	t.Cleanup(parsed.ReleaseTree)
	var rawMethod *graph.Node
	var rawEdge *graph.Edge
	for _, n := range parsed.Nodes {
		if n.Kind == graph.KindMethod && n.ID == file+"::Owner.Handle" {
			require.Nil(t, rawMethod)
			rawMethod = n
		}
	}
	for _, e := range parsed.Edges {
		if e.Kind == graph.EdgeMemberOf && e.To == owner && e.From == file+"::Owner.Handle" {
			require.Nil(t, rawEdge)
			rawEdge = e
		}
	}
	require.NotNil(t, rawMethod)
	require.NotNil(t, rawEdge)
	require.Equal(t, rawMethod.StartLine, rawEdge.Line)
	// The seal negatives need types but no repair even without the directory key.
	ambiguousOtherDir := []string{"other/types.go", "other/second.go"}
	for _, tc := range []struct {
		name, change string
		candidates   []string
		active, keep bool
		moved        int
	}{
		{name: "active no types", active: true, keep: true},
		{name: "no pending", candidates: []string{"pkg/types.go"}, keep: true},
		{name: "present control", candidates: []string{file}, active: true, keep: true},
		{name: "active unique", candidates: []string{"pkg/types.go"}, active: true, keep: true, moved: 1},
		{name: "active ambiguous", candidates: []string{"pkg/a.go", "pkg/b.go"}, active: true, keep: true},
		{name: "active cross directory", candidates: []string{"other/types.go"}, active: true, keep: true},
		{name: "enriched metadata", change: "enrich source", active: true, keep: true},
		{name: "first payload wins", change: "duplicate raw", active: true, keep: true},
		{name: "unproved incumbent wins", change: "unproved incumbent"},
		{name: "wrong extractor at replay", change: "receipt extractor"},
		{name: "wrong extractor at seal", change: "seal extractor"},
		{name: "wrong receiver", change: "receipt receiver"},
		{name: "wrong site", change: "receipt line"},
		{name: "wrong file", change: "receipt site"},
		{name: "raw path differs from NFC receipt", change: "raw path"},
		{name: "non-identifier receiver", change: "receiver token"},
		{name: "duplicate method ID", change: "duplicate method"},
		{name: "wrong declaration file", change: "receipt node file"},
		{name: "wrong source language", change: "receipt node language"},
		{name: "raw receipt field", change: "receipt kind"},
		{name: "wrong owner", change: "wrong owner"},
		{name: "foreign owner", change: "foreign owner"},
		{name: "foreign source scope", change: "receipt repo"},
		{name: "foreign replay scope", change: "replay repo"},
		{name: "cross repo edge", change: "edge repo"},
		{name: "non member of", change: "edge kind"},
		{name: "arbitrary absent target", change: "arbitrary target"},
		{name: "receipt does not contain source", change: "missing receipt source"},
		{name: "missing receipt", change: "missing receipt"},
		{name: "unbound receipt", change: "unbound receipt"},
		{name: "unbound declaration receipt", change: "unbound declaration"},
		{name: "malformed receipt", change: "malformed receipt"},
		{name: "missing winner", change: "missing winner"},
		{name: "unbound winner", change: "unbound winner"},
		{name: "malformed winner", change: "malformed winner"},
		{name: "mismatched live key", change: "live key"},
		{name: "stale live payload", change: "live bytes"},
		{name: "missing frontier", change: "missing frontier", active: true},
		{name: "malformed frontier", change: "malformed frontier", active: true},
		{name: "missing active outcome", change: "missing outcome", active: true},
		{name: "conflicting active outcome", change: "conflict outcome", active: true, candidates: ambiguousOtherDir},
		{name: "malformed outcome", change: "malformed outcome", active: true},
		{name: "no pending with repair outcome", change: "unexpected outcome"},
		{name: "missing repair row", change: "missing repair", active: true, candidates: ambiguousOtherDir},
		{name: "stale repair row", change: "stale repair", active: true, candidates: ambiguousOtherDir},
		{name: "malformed repair row", change: "malformed repair", active: true, candidates: ambiguousOtherDir},
		{name: "no pending with repair row", change: "unexpected repair"},
		{name: "absent source", change: "absent source"},
		{name: "wrong same ID field", change: "live kind"},
		{name: "wrong same ID name", change: "live name"},
		{name: "wrong same ID start", change: "live start"},
		{name: "wrong same ID end", change: "live end"},
		{name: "wrong same ID start column", change: "live start column"},
		{name: "wrong same ID end column", change: "live end column"},
		{name: "wrong same ID language", change: "live language"},
		{name: "wrong same ID repo", change: "live repo"},
		{name: "wrong same ID file", change: "live file"},
		{name: "replaced winner", change: "replace winner"},
		{name: "moved away and back", change: "move back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			method, edge := *rawMethod, *rawEdge
			facts := ParseFacts{EffectiveLanguage: "go", Nodes: []*graph.Node{&method}, Edges: []*graph.Edge{&edge},
				File: graph.FileMetaRow{FilePath: file, NodeCount: 1}}
			invalidReceipt := true
			switch tc.change {
			case "receipt extractor":
				facts.EffectiveLanguage = "typescript"
			case "receipt receiver":
				method.Meta = map[string]any{"receiver": "Other"}
			case "receipt line":
				edge.Line++
			case "receipt site":
				edge.FilePath = "other/methods.go"
			case "raw path":
				// Replay normalizes the receipt file key, not the node and edge paths.
				facts.File.FilePath = "caf\u00e9/methods.go"
				method.FilePath = "cafe\u0301/methods.go"
				method.ID = method.FilePath + "::Owner.Handle"
				edge.From, edge.To, edge.FilePath = method.ID, method.FilePath+"::Owner", method.FilePath
			case "receiver token":
				method.Meta = map[string]any{"receiver": "pkg.Owner"}
				method.ID = file + "::pkg.Owner.Handle"
				edge.From, edge.To = method.ID, file+"::pkg.Owner"
			case "duplicate method":
				// The last declaration matches the sole membership edge. Keeping
				// the last declaration alone would certify a duplicate ID.
				earlier := method
				earlier.StartLine, earlier.EndLine = 1, 1
				facts.Nodes = []*graph.Node{&earlier, &method}
				facts.File.NodeCount = len(facts.Nodes)
			case "receipt node file":
				method.FilePath = "other/methods.go"
			case "receipt node language":
				method.Language = "typescript"
			case "receipt kind":
				method.Kind = graph.KindField
			case "receipt repo":
				method.RepoPrefix = "foreign"
			case "replay repo":
				// The file replay itself is outside the single-repo B2 scope.
			case "edge repo":
				edge.CrossRepo = true
			case "wrong owner":
				edge.To = file + "::Other"
			case "foreign owner":
				edge.To = "foreign/" + owner
			case "edge kind":
				edge.Kind = graph.EdgeReferences
			case "arbitrary target":
				edge.To = "ordinary-absent"
			case "missing receipt source":
				facts.Nodes, facts.File.NodeCount = nil, 0
			case "unproved incumbent":
				// The incumbent is installed before the checked receipt below.
			default:
				invalidReceipt = false
			}
			if tc.change == "duplicate raw" {
				loser := edge
				loser.Confidence, loser.Meta = 0.19, map[string]any{"loser": true}
				facts.Edges = append(facts.Edges, &loser)
			}
			receipts := []ParseFacts{facts}
			for _, candidate := range tc.candidates {
				n := &graph.Node{ID: candidate + "::Owner", Name: "Owner", Kind: graph.KindType, FilePath: candidate, Language: "go"}
				if candidate == file {
					receipts[0].Nodes = append(receipts[0].Nodes, n)
					receipts[0].File.NodeCount++
				} else {
					receipts = append(receipts, ParseFacts{EffectiveLanguage: "go", Nodes: []*graph.Node{n},
						File: graph.FileMetaRow{FilePath: candidate, NodeCount: 1}})
				}
			}
			worker := newBuild(t, FullProfile)
			head, err := OpenHead(t.TempDir(), testHeadIncarnation, FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, head.Close()) })
			var files []ManifestFile
			for _, f := range receipts {
				files = append(files, ManifestFile{Path: f.File.FilePath, Language: f.EffectiveLanguage, Kind: 'f'})
			}
			manifest, err := PrepareManifest(ctx, t.TempDir(), files, Witness{
				Input: HeadDigest{1}, Recipe: HeadDigest{2}, Profile: FullProfile, Stage: StageManifest,
				PlatformCatalogRevision: graph.PlatformCatalogRevision,
			}, testHeadIncarnation)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, manifest)
			require.NoError(t, err)
			if tc.change == "unproved incumbent" {
				worker.AddEdge(&edge)
			}
			replayRepo := ""
			if tc.change == "replay repo" {
				replayRepo = "foreign"
			}
			for _, f := range receipts {
				require.NoError(t, worker.AddParsedFileSelected(replayRepo, f, func(string) (bool, error) { return true, nil }, false))
			}
			// For the unbound-receipt case, supply the same live method from
			// outside the receipt. It is present, but has no receipt authority.
			if tc.change == "missing receipt source" {
				worker.AddNode(&method)
			}
			key := pendingEdgeKey(&edge)
			receiptKey, winnerKey, repairKey := rebuildGoMethodReceiptKey(key), rebuildLinkRecorderKey(key), rebuildGoMethodRepairKey(key)
			get := func(key []byte) []byte {
				value, err := pendingGet(worker.pending, key, copyValue)
				require.NoError(t, err)
				return value
			}
			set := func(key, value []byte) { require.NoError(t, worker.pending.Set(key, value, pebble.NoSync)) }
			del := func(key []byte) { require.NoError(t, worker.pending.Delete(key, pebble.NoSync)) }
			if invalidReceipt {
				require.Nil(t, get(receiptKey), "unqualified raw receipt")
			} else {
				raw, err := encodeEdge(rawEdge)
				require.NoError(t, err)
				require.Equal(t, raw, get(key), "first raw winner payload")
				digest := sha256.Sum256(raw)
				receipt := get(receiptKey)
				require.Len(t, receipt, 2*sha256.Size)
				require.Equal(t, digest[:], receipt[:sha256.Size], "complete raw codec digest")
				require.Equal(t, key, get(winnerKey), "explicit raw winner")
			}
			fg, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, testHeadIncarnation)
			require.NoError(t, err)
			base, err := worker.RetainFileGraph(ctx, fg)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, fg)
			require.NoError(t, err)
			prior := stageRead(t, head)
			priorWitness, err := prior.Publication()
			require.NoError(t, err)
			priorRows := relationsSavedRows(t, prior)
			require.NotEmpty(t, priorRows)

			require.NoError(t, worker.RecordRebuildGoMethodFrontier(tc.active))
			if tc.active {
				moved, err := worker.RebuildGoMethodReceivers(ctx, func(yield func(ParseFacts, error) bool) {
					for _, f := range receipts {
						if !yield(f, nil) {
							return
						}
					}
				})
				require.NoError(t, err)
				require.Equal(t, tc.moved, moved)
			} else {
				require.Nil(t, get(rebuildGoMethodOutcomeKey), "no pending must not start repair")
			}

			// Each mutation changes one proof input after the real replay and
			// repair. Direct pending writes avoid incidental recorder refresh.
			savedReceipt, savedEdge := get(receiptKey), get(key)
			switch tc.change {
			case "missing receipt":
				del(receiptKey)
			case "unbound receipt", "unbound declaration":
				bad := bytes.Clone(savedReceipt)
				if tc.change == "unbound declaration" {
					bad[sha256.Size] ^= 1
				} else {
					bad[0] ^= 1
				}
				set(receiptKey, bad)
			case "malformed receipt":
				set(receiptKey, []byte{1})
				require.Equal(t, []byte{1}, get(receiptKey), "present malformed proof")
			case "missing winner":
				del(winnerKey)
			case "unbound winner":
				other := edge
				other.Line++
				set(winnerKey, pendingEdgeKey(&other))
			case "malformed winner":
				set(winnerKey, []byte{1})
			case "live key", "live bytes":
				bad := edge
				if tc.change == "live key" {
					bad.Line++
				} else {
					bad.Meta = map[string]any{"changed": true}
				}
				encoded, err := encodeEdge(&bad)
				require.NoError(t, err)
				set(key, encoded)
			case "missing frontier":
				del(rebuildGoMethodFrontierKey)
			case "malformed frontier":
				set(rebuildGoMethodFrontierKey, []byte{0, 0})
			case "missing outcome":
				del(rebuildGoMethodOutcomeKey)
			case "conflict outcome":
				set(rebuildGoMethodOutcomeKey, []byte{rebuildGoMethodNoTypes})
			case "malformed outcome":
				set(rebuildGoMethodOutcomeKey, []byte{1, 2})
			case "unexpected outcome":
				set(rebuildGoMethodOutcomeKey, []byte{rebuildGoMethodScanned})
			case "missing repair":
				del(repairKey)
			case "stale repair":
				bad := sha256.Sum256(savedEdge)
				bad[0] ^= 1
				set(repairKey, bad[:])
			case "malformed repair":
				set(repairKey, []byte{1})
			case "unexpected repair":
				stamp := sha256.Sum256(savedEdge)
				set(repairKey, stamp[:])
			case "absent source":
				require.NoError(t, worker.deleteNodeRecord(&method)) // keep raw edge fixed
			case "live kind", "live name", "live start", "live end", "live start column", "live end column", "live language", "live repo", "live file", "enrich source":
				bad := method
				switch tc.change {
				case "live kind":
					bad.Kind = graph.KindField
				case "live name":
					bad.Name = "Other"
				case "live start":
					bad.StartLine++
				case "live end":
					bad.EndLine++
				case "live start column":
					bad.StartColumn++
				case "live end column":
					bad.EndColumn++
				case "live language":
					bad.Language = "typescript"
				case "live repo":
					bad.RepoPrefix = "foreign"
				case "live file":
					bad.FilePath = "other/methods.go"
				case "enrich source":
					bad.Meta = map[string]any{"receiver": "Owner", "enriched": true}
				}
				worker.AddNode(&bad)
				live, err := worker.RebuildView().Node(ctx, method.ID)
				require.NoError(t, err)
				require.NotNil(t, live, "present replacement under the same ID")
				require.Equal(t, bad.ID, live.ID)
				require.Equal(t, bad.Kind, live.Kind)
				require.Equal(t, bad.Name, live.Name)
				require.Equal(t, bad.Language, live.Language)
				require.Equal(t, bad.RepoPrefix, live.RepoPrefix)
				require.Equal(t, bad.FilePath, live.FilePath)
				require.Equal(t, bad.StartLine, live.StartLine)
				require.Equal(t, bad.EndLine, live.EndLine)
				require.Equal(t, bad.StartColumn, live.StartColumn)
				require.Equal(t, bad.EndColumn, live.EndColumn)
				require.Equal(t, savedReceipt, get(receiptKey), "raw receipt fixed")
				require.Equal(t, savedEdge, get(key), "live edge fixed")
			case "replace winner":
				worker.AddEdge(&edge) // same bytes, no checked winning receipt
			case "move back":
				moved := edge
				moved.To = "other/methods.go::Owner"
				require.NoError(t, worker.ApplyLinkReindexes(ctx, []graph.EdgeReindex{{Edge: &moved, OldTo: edge.To}}))
				require.Nil(t, get(receiptKey), "retargeting invalidates original receipt")
				require.NoError(t, worker.ApplyLinkReindexes(ctx, []graph.EdgeReindex{{Edge: &edge, OldTo: moved.To}}))
			}
			if tc.change == "malformed receipt" || tc.change == "malformed winner" || tc.change == "malformed repair" {
				require.Equal(t, savedEdge, get(key), "valid live edge fixed despite malformed evidence")
			}
			sealedExtractor := "go"
			if tc.change == "seal extractor" {
				sealedExtractor = "typescript"
			}
			tables, err := worker.PrepareRelations(ctx, t.TempDir(), base, func(string) string { return sealedExtractor })
			if !tc.keep {
				require.ErrorIs(t, err, ErrRelationsSeal, "invalid proof must refuse")
				switch tc.change {
				case "malformed receipt", "malformed frontier", "malformed outcome", "malformed repair":
					require.ErrorContains(t, err, "Go method owner evidence format")
				case "malformed winner":
					require.ErrorContains(t, err, "edge custody format")
				case "live key":
					require.ErrorContains(t, err, "working edge identity does not match key")
				case "absent source":
					require.ErrorContains(t, err, "dangling relations endpoint \""+method.ID+"\"")
				case "raw path", "receiver token", "duplicate method":
					require.ErrorContains(t, err, "dangling relations endpoint \""+edge.To+"\"")
				}
				require.Empty(t, tables, "no Relations offer")
				current := stageRead(t, head)
				w, err := current.Publication()
				require.NoError(t, err)
				require.Equal(t, StageFileGraph, w.Stage)
				require.Equal(t, priorWitness, w)
				require.Equal(t, priorRows, relationsSavedRows(t, current))
				require.Equal(t, priorWitness.Families, relationsSavedWitness(t, current))
				require.NoError(t, current.ReadError())
				return
			}
			require.NoError(t, err, "valid proof must seal")
			_, err = head.PublishStage(ctx, tables)
			require.NoError(t, err)
			current := stageRead(t, head)
			want := *rawEdge
			if tc.moved != 0 {
				want.To = tc.candidates[0] + "::Owner"
				require.Empty(t, current.GetInEdges(owner))
			}
			if want.To != owner || slices.Contains(tc.candidates, file) {
				require.NotNil(t, current.GetNode(want.To))
			} else {
				require.Nil(t, current.GetNode(want.To), "no invented owner")
			}
			require.Equal(t, []*graph.Edge{&want}, current.GetOutEdges(method.ID))
			require.Equal(t, []*graph.Edge{&want}, current.GetInEdges(want.To))
			require.Equal(t, []*graph.Edge{&want}, slices.Collect(current.EdgesByKind(graph.EdgeMemberOf)))
			owned, exact, err := current.GetInEdgesByNodeIDsFromRepos([]string{want.To}, []string{""})
			require.NoError(t, err)
			require.True(t, exact)
			require.Equal(t, []*graph.Edge{&want}, owned[want.To])
			foreign, exact, err := current.GetInEdgesByNodeIDsFromRepos([]string{want.To}, []string{"foreign"})
			require.NoError(t, err)
			require.True(t, exact)
			require.Empty(t, foreign)
			require.Equal(t, 1, current.count("repo edges", ""))
			require.Equal(t, 1, current.EdgeCount())
			require.Equal(t, 1, current.count("in total", want.To))
			require.Equal(t, 1, current.count("out total", method.ID))
			require.NoError(t, current.ReadError())
			w, err := current.Publication()
			require.NoError(t, err)
			require.Equal(t, w.Families, relationsSavedWitness(t, current))
		})
	}
}
