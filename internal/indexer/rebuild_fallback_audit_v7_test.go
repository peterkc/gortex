package indexer

import (
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Use the real late chooser, both field writers, producer row election, frozen
// output replay and Contracts seal. The tied winner is an accepted known-wrong
// fallback; this fixture tests provenance, not which candidate ought to win.
func TestFallbackAuditV7CountsEachConsumedField(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tied, clear bool
	}{
		{"singleton", false, false},
		{"deciding tie", true, false},
		{"same value inline replacement", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const file, selected, contractID = "handler.go", "handler.go::Item", "http::GET::/items"
			type output struct {
				node     *graph.Node
				edges    []*graph.Edge
				families []store_pebble.FamilyWitness
			}
			root := t.TempDir()
			build := func() output {
				t.Helper()
				ctx := t.Context()
				idx := newTestIndexer(graph.New())
				defer idx.Close()
				idx.SetRootPath(root)
				job := rebuildFileStages{recipes: map[string]rebuildDigest{"go": {1}}}
				store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
				b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
				require.NoError(t, err)
				defer func() { require.NoError(t, b.Close()) }()
				head, err := store_pebble.OpenHead(t.TempDir(), rebuildTestIncarnation, store_pebble.FullProfile)
				require.NoError(t, err)
				defer func() { require.NoError(t, head.Close()) }()
				census := &rebuildExtractorCensus{byPath: map[string]string{}, originByGraphPath: map[string]string{}}
				sources := []struct{ file, src string }{
					{file, `package fixture

type Item struct{ ID string }
func Read() *Item { return nil }
func Serve() { item := Read(); _ = item }
`},
					{"routes_a.go", "package fixture\n"},
					{"routes_b.go", "package fixture\n"},
				}
				if tc.clear {
					sources = append(sources, struct{ file, src string }{"routes_c.go", "package fixture\n"})
				}
				if tc.tied {
					sources = append(sources, struct{ file, src string }{"z.go", "package fixture\ntype Item struct{ Wrong int }\n"})
				}
				var manifestFiles []store_pebble.ManifestFile
				for _, source := range sources {
					src := []byte(source.src)
					require.NoError(t, os.WriteFile(filepath.Join(root, source.file), src, 0o600))
					ext, ok := idx.registry.GetByLanguage("go")
					require.True(t, ok)
					parsed, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, source.file, ext, src, src)
					require.NoError(t, err)
					input := rebuildInput{Path: source.file, Language: "go", Size: int64(len(src))}
					wire, err := store_pebble.EncodeContractParseFacts(parsed, facts)
					require.NoError(t, err)
					require.NoError(t, store.write(input.parseKey(idx.rebuildExtractorRecipe(job.recipes["go"], input)), wire))
					job.inputs = append(job.inputs, input)
					manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: source.file, Kind: 'f', Language: "go", Size: input.Size})
					census.admitted++
					census.byPath[source.file], census.originByGraphPath[source.file] = "go", source.file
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
				require.NoError(t, b.IsolateRebuildLinks(ctx))
				reader := rebuildContractReceiptReader{idx: idx, job: job, store: store, linkView: b.RebuildView(), census: census,
					markIsolationAffected: func(path string, kind contracts.ContractType, lang string) error {
						return b.MarkRebuildContractIsolationAffected(ctx, "", path, kind, lang)
					},
				}
				primary := contracts.Contract{ID: contractID, Type: contracts.ContractHTTP, Role: contracts.RoleProvider,
					FilePath: "routes_a.go", SymbolID: file + "::Serve", Line: 10,
					Meta: map[string]any{"response_expr": "item", "response_envelope": []map[string]any{
						{"name": "one", "expr": "item"}, {"name": "two", "expr": "&item"},
						{"name": "pretyped", "expr": "item", "type": "already"},
					}},
				}
				sibling := primary
				sibling.FilePath, sibling.Line = "routes_b.go", 12
				sibling.Meta = map[string]any{"response_type": selected} // same-value late overwrite
				inputs := []contracts.Contract{primary, sibling}
				if tc.clear {
					consumer := primary
					consumer.FilePath, consumer.Line, consumer.Role = "routes_c.go", 13, contracts.RoleConsumer
					// Exactly the same typed envelope, but an independent untagged
					// writer. A final-value join would count both erased slots.
					consumer.Meta = map[string]any{"response_envelope": []map[string]any{
						{"name": "one", "expr": "item", "type": selected},
						{"name": "two", "expr": "&item", "type": selected},
						{"name": "pretyped", "expr": "item", "type": "already"},
					}}
					inputs = append(inputs, consumer)
				}
				var tables store_pebble.StageTables
				require.NoError(t, b.WithRebuildContractRecords(ctx, func(records *store_pebble.RebuildContractRecords) error {
					for _, c := range inputs {
						require.NoError(t, records.Add(store_pebble.RebuildContractRecord{Contract: c}))
					}
					return records.WithContractSelection(func(s *store_pebble.RebuildContractSelection) error {
						reader.noteLostCallShape = s.RememberShapeRefCoverage
						require.NoError(t, reader.resolveLateCallReturnTypes(ctx, b.RebuildView(), records))
						require.NoError(t, s.FreezeCompleteIDs())
						shape := &contracts.Shape{Kind: "struct"}
						require.NoError(t, inlineRebuildContractShapes(records, func(id string) (*contracts.Shape, error) {
							require.Equal(t, selected, id)
							return shape, nil
						}))
						return records.WithContractOutput(func(add func(store_pebble.RebuildContractBatch) error) error {
							return reader.captureRebuildContractRows(ctx, b.RebuildView(), records, s, add)
						}, func(batches iter.Seq2[store_pebble.RebuildContractBatch, error], coverage store_pebble.ContractCoverage) error {
							// Replay twice, without accepting either preflight.
							for range 2 {
								for _, err := range batches {
									require.NoError(t, err)
								}
							}
							require.NoError(t, b.RestoreRebuildDeclarations(ctx))
							relations, err := b.PrepareRelations(ctx, t.TempDir(), fileBase, reader.extractorOf)
							require.NoError(t, err)
							base, err := b.RetainRelations(ctx, fileBase, relations)
							require.NoError(t, err)
							_, err = head.PublishStage(ctx, relations)
							require.NoError(t, err)
							tables, err = prepareRebuildContracts(ctx, b, t.TempDir(), base, rebuildEarlyContractIDs{contractID: primary.FilePath}, s.CompleteIDs(), s.SelectedIDs(), batches, coverage, reader.extractorOf, nil)
							return err
						})
					})
				}))
				_, err = head.PublishStage(ctx, tables)
				require.NoError(t, err)
				snap := head.OpenSnapshot()
				defer snap.Close()
				n := snap.GetNode(contractID)
				require.NotNil(t, n)
				meta := n.Meta["contract_meta"].(map[string]any)
				require.Equal(t, selected, meta["response_type"])
				env := meta["response_envelope"].([]map[string]any)
				require.Len(t, env, 3)
				require.Equal(t, selected, env[0]["type"])
				require.Equal(t, selected, env[1]["type"])
				require.Equal(t, "already", env[2]["type"])
				edges := snap.GetInEdges(contractID)
				wantEdges := 4
				if tc.clear {
					wantEdges++
				}
				require.Len(t, edges, wantEdges)
				return output{n, edges, tables.Witness.Families}
			}
			off := build()
			o := rebuildfallbackaudit.StartExact(nil)
			defer o.Stop()
			on := build()
			require.Equal(t, off, on)
			for _, tier := range []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V1, rebuildfallbackaudit.V2, rebuildfallbackaudit.V3, rebuildfallbackaudit.V4, rebuildfallbackaudit.V5, rebuildfallbackaudit.V6, rebuildfallbackaudit.V8, rebuildfallbackaudit.V10} {
				rebuildfallbackaudit.Complete(tier)
			}
			rebuildfallbackaudit.Finish()
			rows, ok := o.ExactRows()
			require.True(t, ok)
			if !tc.tied {
				require.Empty(t, rows)
				return
			}
			// Two accepted Provides rows and one canonical node, not HandlesRoute.
			require.Len(t, rows, 3)
			fields := []string{"response_type", "response_envelope.0", "response_envelope.1"}
			if tc.clear {
				fields = fields[:1]
			}
			var want []rebuildfallbackaudit.FieldSite
			for _, field := range fields {
				want = append(want, rebuildfallbackaudit.FieldSite{FilePath: "routes_a.go", SymbolID: file + "::Serve", Name: "item", ContractID: contractID, Field: field, TypeID: selected})
			}
			for _, row := range rows {
				require.ElementsMatch(t, want, row.Fields)
			}
		})
	}
}

func TestFallbackAuditV7SiteBudgetInvalidatesEvidence(t *testing.T) {
	o := rebuildfallbackaudit.StartExact(nil)
	defer o.Stop()
	audit := newFallbackV7Sites()
	const budget = 16 << 20
	const selected = "target"
	fit := store_pebble.RebuildCallReturnSite{Name: strings.Repeat("a", budget-128-len(selected))}
	audit.remember(fit, selected)
	require.Equal(t, selected, audit.ids[fit])
	require.Zero(t, audit.remaining)

	extra := store_pebble.RebuildCallReturnSite{Name: "b"}
	audit.remember(extra, selected)
	require.NotContains(t, audit.ids, extra)
	report := o.Stop()
	require.True(t, report.Invalid[rebuildfallbackaudit.V7])
	require.Zero(t, report.Counts[rebuildfallbackaudit.V7])
}

func TestFallbackAuditV7ConsumedIDMismatchInvalidatesEvidence(t *testing.T) {
	o := rebuildfallbackaudit.StartExact(nil)
	defer o.Stop()
	c := contracts.Contract{ID: "test", FilePath: "routes.go", SymbolID: "handler.go::Serve"}
	audit := newFallbackV7Sites()
	audit.remember(rebuildCallReturnSite(c, "item"), "handler.go::Item")
	_, ok := audit.decision(c, "item", "response_type", "handler.go::Other")
	require.False(t, ok)
	report := o.Stop()
	require.True(t, report.Invalid[rebuildfallbackaudit.V7])
	require.Zero(t, report.Counts[rebuildfallbackaudit.V7])
}
