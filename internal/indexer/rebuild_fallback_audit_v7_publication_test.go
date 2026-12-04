package indexer

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestFallbackAuditV7CanonicalPublication(t *testing.T) {
	t.Setenv("W3_PRODUCT_CHILD", "")
	const (
		id        = "http::GET::/v7-publication"
		canonical = "handlers.go::Canonical"
		later     = "handlers.go::Serve"
		laterFile = "z_routes.go"
		laterLine = 12
		// Accepted known-wrong fallback: two exact KindType hits for Item.
		selected = "handlers.go::Item"
	)
	for _, tc := range []struct {
		name, firstFile, language, source string
	}{
		{"noncanonical owner only", "a_routes.go", "go", "package fixture\n"},
		{"omitted canonical cannot be rescued", "a_routes.py", "python", "pass\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			type output struct {
				node         *graph.Node
				edges        []*graph.Edge
				shapes       map[string]*contracts.Shape
				witness      store_pebble.Witness
				physical     map[string][]byte
				partialFiles []string
			}
			build := func() output {
				t.Helper()
				root := t.TempDir()
				idx := newTestIndexer(graph.New())
				defer idx.Close()
				idx.SetRootPath(root)
				idx.registry.Register(languages.NewPythonExtractor())
				store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
				job := rebuildFileStages{recipes: map[string]rebuildDigest{"go": {1}, "python": {2}}}
				census := &rebuildExtractorCensus{byPath: map[string]string{}, originByGraphPath: map[string]string{}}
				b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
				require.NoError(t, err)
				defer func() { require.NoError(t, b.Close()) }()
				head, err := store_pebble.OpenHead(t.TempDir(), rebuildTestIncarnation, store_pebble.FullProfile)
				require.NoError(t, err)
				defer func() { require.NoError(t, head.Close()) }()
				var manifestFiles []store_pebble.ManifestFile
				// Path order is required by the checked receipt reader.
				for _, src := range []struct{ file, language, text string }{
					{tc.firstFile, tc.language, tc.source},
					{"handlers.go", "go", `package fixture

type Item struct{ ID string }
func Canonical() {}
func Read() *Item { return nil }
func Serve() { item := Read(); _ = item }
`},
					{laterFile, "go", "package fixture\n"},
					{"zz_types.go", "go", "package fixture\ntype Item struct{ Wrong int }\n"},
				} {
					writeFile(t, filepath.Join(root, src.file), src.text)
					ext, ok := idx.registry.GetByLanguage(src.language)
					require.True(t, ok)
					raw := []byte(src.text)
					parsed, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, src.file, ext, raw, raw)
					require.NoError(t, err)
					input := rebuildInput{Path: src.file, Language: src.language, Size: int64(len(raw))}
					wire, err := store_pebble.EncodeContractParseFacts(parsed, facts)
					require.NoError(t, err)
					require.NoError(t, store.write(input.parseKey(idx.rebuildExtractorRecipe(job.recipes[input.Language], input)), wire))
					job.inputs = append(job.inputs, input)
					census.admitted++
					census.byPath[src.file], census.originByGraphPath[src.file] = parsed.EffectiveLanguage, src.file
					manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: src.file, Kind: 'f', Language: src.language, Size: input.Size})
					require.NoError(t, b.AddParsedFile("", parsed))
				}
				manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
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

				// Seed the late producer input, not its output. Different symbols
				// prevent either field writer from copying the later decision back.
				// Feed the later record first to exercise frozen representative order.
				source := func(add func(contracts.Contract) error) error {
					if err := add(contracts.Contract{ID: id, Type: contracts.ContractHTTP, Role: contracts.RoleProvider,
						FilePath: laterFile, SymbolID: later, Line: laterLine,
						Meta: map[string]any{"response_expr": "item"}}); err != nil {
						return err
					}
					return add(contracts.Contract{ID: id, Type: contracts.ContractHTTP, Role: contracts.RoleProvider,
						FilePath: tc.firstFile, SymbolID: canonical, Line: 9,
						Meta: map[string]any{"response_type": selected, "schema_source": "extracted"}})
				}
				reader := rebuildContractReceiptReader{idx: idx, job: job, store: store, census: census}
				var tables store_pebble.StageTables
				err = reader.withRebuildContractProducer(ctx, b, source, rebuildEarlyContractIDs{id: tc.firstFile},
					func(_ iter.Seq2[store_pebble.RebuildContractBatch, error], seal func(string, store_pebble.RelationsBase) (store_pebble.StageTables, error)) error {
						relations, err := b.PrepareRelations(ctx, t.TempDir(), fileBase, reader.extractorOf)
						if err != nil {
							return err
						}
						// Bind the fixture's known link coverage to the retained witness.
						relations.Witness.Relations = &store_pebble.RelationCoverage{}
						if tc.language == "python" {
							relations.Witness.Relations.DeferredLanguages = []string{"python"}
						}
						base, err := b.RetainRelations(ctx, fileBase, relations)
						if err != nil {
							return err
						}
						if _, err := head.PublishStage(ctx, relations); err != nil {
							return err
						}
						tables, err = seal(t.TempDir(), base)
						return err
					})
				require.NoError(t, err)
				_, err = head.PublishStage(ctx, tables)
				require.NoError(t, err)
				snap := head.OpenSnapshot()
				defer snap.Close()
				shapes, err := snap.ContractShapesContext(ctx, []string{selected})
				require.NoError(t, err)
				var partialFiles []string
				for _, file := range []string{tc.firstFile, laterFile} {
					partial, err := snap.ContractCoverageContext(ctx, contracts.ReadScope{FilePaths: []string{file}, Types: []contracts.ContractType{contracts.ContractHTTP}, ContractIDs: []string{id}}, true)
					if partial {
						require.ErrorIs(t, err, contracts.ErrContractCoverageIncomplete)
						partialFiles = append(partialFiles, file)
					} else {
						require.NoError(t, err)
					}
				}
				physical := fallbackV7PublicationBytes(t, snap)
				node, edges := snap.GetNode(id), snap.GetInEdges(id)
				require.NoError(t, snap.ReadError())
				return output{node, edges, shapes, tables.Witness, physical, partialFiles}
			}

			off := build()
			o := rebuildfallbackaudit.StartExact(nil)
			defer o.Stop()
			on := build()
			require.Equal(t, off.witness, on.witness)
			require.Equal(t, off.physical, on.physical, "observer changed the published Product keys or bytes")
			// This fixture exercises only V7. Its completion comes from the seal.
			for _, tier := range []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V1, rebuildfallbackaudit.V2, rebuildfallbackaudit.V3, rebuildfallbackaudit.V4, rebuildfallbackaudit.V5, rebuildfallbackaudit.V6, rebuildfallbackaudit.V8, rebuildfallbackaudit.V10} {
				rebuildfallbackaudit.Complete(tier)
			}
			rebuildfallbackaudit.Finish()
			rows, ok := o.ExactRows()
			require.True(t, ok)
			require.Len(t, on.shapes, 1)
			require.NotNil(t, on.shapes[selected])
			require.NotNil(t, on.witness.Contracts)
			if tc.language == "python" {
				require.Empty(t, rows, "later provider rescued V7 lineage for an omitted canonical ID")
				require.Nil(t, on.node)
				require.Empty(t, on.edges)
				require.EqualValues(t, 2, on.witness.Contracts.OmittedRecords)
				require.Equal(t, []string{tc.firstFile, laterFile}, on.partialFiles)
				return
			}

			require.Len(t, rows, 1, "only the noncanonical Provides row may carry V7 lineage")
			require.Equal(t, []rebuildfallbackaudit.FieldSite{{FilePath: laterFile, SymbolID: later, Name: "item", ContractID: id, Field: "response_type", TypeID: selected}}, rows[0].Fields)
			require.Empty(t, rows[0].Links)
			require.Zero(t, on.witness.Contracts.OmittedRecords)
			require.Empty(t, on.partialFiles)
			require.NotNil(t, on.node)
			require.Equal(t, tc.firstFile, on.node.FilePath)
			require.Equal(t, canonical, on.node.Meta["symbol_id"])
			wantMeta := map[string]any{"response_type": selected, "schema_source": "extracted", "response_shape": on.shapes[selected]}
			require.Equal(t, wantMeta, on.node.Meta["contract_meta"])
			type ownerEdge struct {
				symbol, file string
				line         int
				kind         graph.EdgeKind
			}
			var gotEdges []ownerEdge
			for _, edge := range on.edges {
				require.Equal(t, id, edge.To)
				require.Equal(t, wantMeta, edge.Meta["contract_owner_meta"], "both provider payloads must match despite distinct provenance")
				gotEdges = append(gotEdges, ownerEdge{edge.From, edge.FilePath, edge.Line, edge.Kind})
			}
			require.ElementsMatch(t, []ownerEdge{
				{canonical, tc.firstFile, 9, graph.EdgeProvides}, {canonical, tc.firstFile, 9, graph.EdgeHandlesRoute},
				{later, laterFile, laterLine, graph.EdgeProvides}, {later, laterFile, laterLine, graph.EdgeHandlesRoute},
			}, gotEdges)

			// Physical out-edge key: family/side, owner, line, hash of the
			// full edge identity (including the empty origin of contract edges).
			line := binary.BigEndian.AppendUint64(nil, (1<<63)|laterLine)
			identity := append([]byte(later+"\x00\x00"+string(graph.EdgeProvides)+"\x00\x00"+id+"\x00\x00"+laterFile+"\x00\x00"), line...)
			hash := blake3.Sum256(append(identity, 0, 0))
			key := hex.EncodeToString(append(append([]byte("E\x01"+later+"\x00\x00"), line...), hash[:16]...))
			require.Equal(t, key, rows[0].Key)
			require.Contains(t, on.physical, key)
			digest := sha256.Sum256(on.physical[key])
			require.Equal(t, hex.EncodeToString(digest[:]), rows[0].SHA256)
		})
	}
}

func fallbackV7PublicationBytes(t *testing.T, snap *store_pebble.Snapshot) map[string][]byte {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("W3_OUT", dir)
	const tag = "published-contracts"
	require.NoError(t, snap.W3ProductPublished(t.Context(), tag))
	f, err := os.Open(filepath.Join(dir, tag+"-physical.ndjson.gz"))
	require.NoError(t, err)
	defer f.Close()
	z, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer z.Close()
	dec := json.NewDecoder(z)
	rows := make(map[string][]byte)
	for {
		var pair []json.RawMessage
		err := dec.Decode(&pair)
		if errors.Is(err, io.EOF) {
			return rows
		}
		require.NoError(t, err)
		require.Len(t, pair, 2)
		var key string
		var value []byte
		require.NoError(t, json.Unmarshal(pair[0], &key))
		require.NoError(t, json.Unmarshal(pair[1], &value))
		require.NotContains(t, rows, key)
		rows[key] = value
	}
}
