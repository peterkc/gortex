package indexer

import (
	"errors"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
)

func TestRebuildContractShapeBatchesRejectNilStream(t *testing.T) {
	var shapeRefusals int
	reader := rebuildContractReceiptReader{}
	for batch, err := range reader.shapeBatches(t.Context(), store_pebble.RebuildView{}, nil) {
		shapeRefusals++
		require.Zero(t, batch)
		require.ErrorIs(t, err, graph.ErrContractProjectionStale)
	}
	require.Equal(t, 1, shapeRefusals)
}

func TestRebuildContractShapeBatchesFromCheckedReceipts(t *testing.T) {
	const path = "schema.go"
	ctx, root := t.Context(), t.TempDir()
	nativeGraph := graph.New()
	idx := newTestIndexer(nativeGraph)
	idx.SetRootPath(root)
	t.Cleanup(idx.Close)
	src := []byte("package p\ntype Payload struct {\n ID int `json:\"id\"`\n Label string `json:\"label,omitempty\"`\n internal bool\n}\nfunc Handler() {}\ntype Scalar string\ntype Alias = string\ntype Sibling struct\n{\n Key string\n}\ntype Items []struct{ Key string }\ntype AliasS = struct{ Key string }\n")
	name := filepath.Join(root, path)
	require.NoError(t, os.WriteFile(name, src, 0o600))
	ext, ok := idx.registry.GetByLanguage("go")
	require.True(t, ok)
	parsed, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, path, ext, src, src)
	require.NoError(t, err)
	input := rebuildInput{Path: path, Language: "go", Size: int64(len(src))}
	job := rebuildFileStages{inputs: []rebuildInput{input}, recipes: map[string]rebuildDigest{"go": {1}}}
	store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
	// A repeated ID is legal in the receipt. Its last node is the live upsert.
	for _, n := range parsed.Nodes {
		if n.Kind == graph.KindType && n.Name == "Payload" {
			old := *n
			old.EndLine++
			parsed.Nodes = append([]*graph.Node{&old}, parsed.Nodes...)
			parsed.File.NodeCount++
			break
		}
	}
	wire, err := store_pebble.EncodeContractParseFacts(parsed, facts)
	require.NoError(t, err)
	key := input.parseKey(idx.rebuildExtractorRecipe(job.recipes[input.Language], input))
	require.NoError(t, store.write(key, wire))
	b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })

	reader := rebuildContractReceiptReader{idx: idx, job: job, store: store, linkView: b.RebuildView(),
		census: &rebuildExtractorCensus{byPath: map[string]string{path: "go"}, originByGraphPath: map[string]string{path: path}}}
	require.NoError(t, b.AddParsedFile("", parsed))
	view := b.RebuildView()
	nativeGraph.AddBatch(parsed.Nodes, parsed.Edges)
	var payload, handler, scalar, alias, sibling, items, aliasS string
	for _, n := range parsed.Nodes {
		switch {
		case n.Kind == graph.KindType && n.Name == "Payload":
			payload = n.ID
		case n.Kind == graph.KindFunction:
			handler = n.ID
		case n.Kind == graph.KindType && n.Name == "Scalar":
			scalar = n.ID
		case n.Kind == graph.KindType && n.Name == "Alias":
			alias = n.ID
		case n.Kind == graph.KindType && n.Name == "Sibling":
			sibling = n.ID
		case n.Kind == graph.KindType && n.Name == "Items":
			items = n.ID
		case n.Kind == graph.KindType && n.Name == "AliasS":
			aliasS = n.ID
		}
	}
	require.NotEmpty(t, payload)
	require.NotEmpty(t, handler)
	require.NotEmpty(t, scalar)
	require.NotEmpty(t, alias)
	require.NotEmpty(t, sibling)
	require.NotEmpty(t, items)
	require.NotEmpty(t, aliasS)
	wantSibling := &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{
		{Name: "Key", Type: "string", Required: true},
	}}
	require.Equal(t, wantSibling, facts.Shapes[sibling], "adjacent struct keeps its own fields")
	for _, tc := range []struct {
		name, id, message string
		want              *contracts.Shape
	}{
		{"Scalar", scalar, "D137 Scalar must not borrow the adjacent struct's fields", nil},
		{"Alias", alias, "D137 Alias must not borrow the adjacent struct's fields", nil},
		{"Items", items, "D137 Items must not use the slice element's struct fields", nil},
		{"AliasS", aliasS, "D137 AliasS must keep its literal struct shape", wantSibling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := nativeGraph.GetNode(tc.id)
			require.NotNil(t, node)
			require.Equal(t, wantSibling, contracts.ExtractShape(path, src, node.StartLine, node.EndLine), "shared extractor must supply the discriminating shape")
			require.Contains(t, facts.Shapes, tc.id)
			require.Equal(t, tc.want, facts.Shapes[tc.id], tc.message)
		})
	}
	if t.Failed() {
		return
	}
	siblingNode := nativeGraph.GetNode(sibling)
	require.NotNil(t, siblingNode)
	shortSpan := *siblingNode
	shortSpan.EndLine = shortSpan.StartLine
	short, err := idx.captureRebuildContractFacts(ctx, path, "go", src, src, &parser.ExtractionResult{Nodes: []*graph.Node{&shortSpan}}, true)
	require.NoError(t, err)
	require.Equal(t, wantSibling, short.Shapes[sibling], "valid short-span struct still uses the brace fallback")
	c := contracts.Contract{
		ID: "http::POST::/payload", Type: contracts.ContractHTTP, Role: contracts.RoleProvider,
		FilePath: path, SymbolID: handler, Line: 7,
		Meta: map[string]any{"request_type": payload, "response_type": scalar},
	}
	registry := contracts.NewRegistry()
	registry.Add(c)
	idx.snapshotContractShapes(registry)
	require.Equal(t, wantSibling, nativeGraph.GetNode(scalar).Meta["shape"], "native shape policy is unchanged")
	want, ok := nativeGraph.GetNode(payload).Meta["shape"].(*contracts.Shape)
	require.True(t, ok)
	require.NotNil(t, want)
	require.Len(t, want.Fields, 2)
	require.NoError(t, os.Remove(name))

	references := func(ids ...string) iter.Seq2[string, error] {
		return func(yield func(string, error) bool) {
			for _, id := range ids {
				if !yield(id, nil) {
					return
				}
			}
		}
	}
	for _, ids := range [][]string{{payload, payload}, {payload, "a.go::Missing"}, {"bare_name"}} {
		var rejected error
		for _, err := range reader.shapeBatches(ctx, view, references(ids...)) {
			if err != nil {
				rejected = err
			}
		}
		require.ErrorIs(t, rejected, graph.ErrContractProjectionStale, ids)
	}
	upstream := errors.New("test reference read failed")
	for batch, err := range reader.shapeBatches(ctx, view, func(yield func(string, error) bool) { yield("", upstream) }) {
		require.Zero(t, batch)
		require.ErrorIs(t, err, upstream)
	}
	original, err := view.Node(ctx, payload)
	require.NoError(t, err)
	require.NotNil(t, original)
	shapeAt := reader.shapeLookup(ctx, view)
	moved := *original
	moved.EndLine++ // exact older upsert, not the checked last declaration
	b.AddNode(&moved)
	_, err = shapeAt(payload)
	require.ErrorIs(t, err, graph.ErrContractProjectionStale)
	stamped := *original
	stamped.Meta = map[string]any{"shape": nil}
	b.AddNode(&stamped)
	_, err = shapeAt(payload)
	require.ErrorIs(t, err, graph.ErrContractProjectionStale)
	b.AddNode(original)

	head, err := store_pebble.OpenHead(t.TempDir(), rebuildTestIncarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{{Path: path, Kind: 'f', Language: "go"}}, store_pebble.Witness{
		Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Stage: store_pebble.StageManifest,
		Profile: store_pebble.FullProfile, PlatformCatalogRevision: graph.PlatformCatalogRevision,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	files, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
	require.NoError(t, err)
	fileBase, err := b.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, files)
	require.NoError(t, err)
	relations, err := b.PrepareRelations(ctx, t.TempDir(), fileBase, nil)
	require.NoError(t, err)
	relationBase, err := b.RetainRelations(ctx, fileBase, relations)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	before := head.OpenSnapshot()
	defer before.Close()
	ordinary := before.GetNode(payload)
	require.NotNil(t, ordinary)
	require.NotContains(t, ordinary.Meta, "shape")

	ids := []string{"missing.go::Unknown", handler, payload, scalar, alias, sibling, items, aliasS}
	slices.Sort(ids)
	shapeRows := reader.shapeBatches(ctx, view, references(ids...))
	batches := func(yield func(store_pebble.RebuildContractBatch, error) bool) {
		if !yield(store_pebble.RebuildContractBatch{
			Nodes: []*graph.Node{contractGraphNode(c, true)},
			Edges: appendContractGraphEdges(nil, c, handler),
		}, nil) {
			return
		}
		for batch, err := range shapeRows {
			if !yield(batch, err) || err != nil {
				return
			}
		}
	}
	tables, err := b.PrepareContracts(ctx, t.TempDir(), relationBase, batches, store_pebble.ContractCoverage{})
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, tables)
	require.NoError(t, err)
	after := head.OpenSnapshot()
	defer after.Close()
	shapes, err := after.ContractShapesContext(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, map[string]*contracts.Shape{payload: want, sibling: wantSibling, aliasS: wantSibling}, shapes)
	for _, id := range []string{scalar, alias, items, aliasS} {
		require.NotNil(t, after.GetNode(id), "ordinary declaration remains published")
	}
	require.Equal(t, ordinary, after.GetNode(payload))
	require.Equal(t, ordinary, before.GetNode(payload))
	full, err := after.FullNodesByIDsContext(ctx, []string{payload})
	require.NoError(t, err)
	require.Equal(t, want, full[payload].Meta["shape"])

	checkpoint := filepath.Join(t.TempDir(), "head")
	require.NoError(t, head.Checkpoint(checkpoint))
	reopened, err := store_pebble.OpenHead(checkpoint, rebuildTestIncarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	reopenedSnapshot := reopened.OpenSnapshot()
	defer reopenedSnapshot.Close()
	reopenedShapes, err := reopenedSnapshot.ContractShapesContext(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, shapes, reopenedShapes)

	// Use the real receipt replay. After the first yielded shape the
	// second type must reuse that already checked file receipt.
	got := make(map[string]*contracts.Shape)
	for batch, err := range reader.shapeBatches(ctx, view, references(payload, sibling)) {
		require.NoError(t, err)
		for id, shape := range batch.Shapes {
			got[id] = shape
			if id == payload {
				require.NoError(t, os.Remove(store.entry(key)))
			}
		}
	}
	require.Equal(t, map[string]*contracts.Shape{payload: want, sibling: wantSibling}, got)
	fresh := reader.shapeLookup(ctx, view)
	_, err = fresh(payload)
	require.ErrorIs(t, err, errParseEntryCorrupt)
	for _, n := range []*graph.Node{
		{ID: "absent.txt::Unsupported", FilePath: "absent.txt", Kind: graph.KindType, StartLine: 1},
		{ID: "absent.go::ZeroStart", FilePath: "absent.go", Kind: graph.KindType, Language: "go"},
	} {
		b.AddNode(n)
		require.Nil(t, contracts.ExtractShape(n.FilePath, src, n.StartLine, n.EndLine))
		shape, err := fresh(n.ID)
		require.NoError(t, err)
		require.Nil(t, shape)
	}
}
