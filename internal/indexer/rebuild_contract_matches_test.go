package indexer

import (
	"iter"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRebuildContractsPublishesSelectedMatches(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile store_pebble.Profile
		spill   int
	}{
		{"full-spill", store_pebble.FullProfile, 1},
		{"default-no-spill", store_pebble.DefaultProfile, 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			idx := newTestIndexer(graph.New())
			core, logs := observer.New(zap.InfoLevel)
			idx.logger = zap.New(core)
			idx.SetRootPath(t.TempDir())
			t.Cleanup(idx.Close)
			b, err := store_pebble.OpenBuild(t.TempDir(), tc.profile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, b.Close()) })
			head, err := store_pebble.OpenHead(t.TempDir(), rebuildTestIncarnation, tc.profile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, head.Close()) })

			const file = "routes.go"
			src := []byte(`package p
import "net/http"
func Serve(w http.ResponseWriter, r *http.Request) {}
func Another(w http.ResponseWriter, r *http.Request) {}
func Register(m *http.ServeMux) {
 m.HandleFunc("GET /items", Serve)
 m.HandleFunc("GET /ambiguous", Serve)
}
func RegisterOther(m *http.ServeMux) {
 m.HandleFunc("GET /ambiguous", Another)
}
func GetItems() {
 http.Get("http://example.test/items")
}
func GetAmbiguous() {
 http.Get("http://example.test/ambiguous")
}
func GetRPC() {}
func ServeRPC() {}
func RegisterRPC() {}
func NewAudit() {}
func ServeAudit() {}
func CallMissing() {}
func CallWithCompetitor() {}
`)
			ext, ok := idx.registry.GetByLanguage("go")
			require.True(t, ok)
			parsed, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, file, ext, src, src)
			require.NoError(t, err)
			// Seed RPC descriptors at the checked receipt boundary. The real
			// Go declarations keep endpoint and source custody in the seal.
			const rpc = "grpc::v1.Items::Get"
			const service = "grpc::Items"
			const serviceClient = "grpc::v1.Audit"
			const audit = "grpc::Audit::Get"
			grpc := func(id string, role contracts.Role, symbol string, line int) contracts.Contract {
				return contracts.Contract{ID: id, Type: contracts.ContractGRPC, Role: role,
					FilePath: file, SymbolID: file + "::" + symbol, Line: line, Meta: map[string]any{}}
			}
			facts.Records = append(facts.Records,
				grpc(rpc, contracts.RoleConsumer, "GetRPC", 18),
				grpc(rpc, contracts.RoleProvider, "ServeRPC", 19),
				grpc(service, contracts.RoleProvider, "RegisterRPC", 20),
				grpc(serviceClient, contracts.RoleConsumer, "NewAudit", 21),
				grpc(audit, contracts.RoleProvider, "ServeAudit", 22),
			)
			facts.Records = append(facts.Records,
				contracts.Contract{ID: "http::GET::/items-alias", Type: contracts.ContractHTTP,
					Role: contracts.RoleConsumer, FilePath: file, SymbolID: file + "::GetItems", Line: 13, Meta: map[string]any{}},
				contracts.Contract{ID: "http::GET::/items-alias", Type: contracts.ContractHTTP,
					Role: contracts.RoleProvider, FilePath: file, SymbolID: file + "::Serve", Line: 6, Meta: map[string]any{}},
			)
			// Use distinct sites for the missing-only and missing-plus-present
			// cases. The missing symbol participates in voting in both cases.
			const missing, competing = "http::GET::/missing", "http::GET::/competing"
			addHTTP := func(id, symbol string, role contracts.Role, line int) {
				facts.Records = append(facts.Records, contracts.Contract{ID: id, Type: contracts.ContractHTTP,
					Role: role, FilePath: file, SymbolID: file + "::" + symbol, Line: line, Meta: map[string]any{}})
			}
			addHTTP(missing, "CallMissing", contracts.RoleConsumer, 23)
			addHTTP(missing, "express-handler@23", contracts.RoleProvider, 23)
			addHTTP(competing, "CallWithCompetitor", contracts.RoleConsumer, 24)
			addHTTP(competing, "express-handler@24", contracts.RoleProvider, 24)
			addHTTP(competing, "Serve", contracts.RoleProvider, 3)
			if tc.spill == 1 {
				slices.Reverse(facts.Records)
			}
			job := rebuildFileStages{inputs: []rebuildInput{{Path: file, Language: "go", Size: int64(len(src))}},
				recipes: map[string]rebuildDigest{"go": {1}}}
			store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
			wire, err := store_pebble.EncodeContractParseFacts(parsed, facts)
			require.NoError(t, err)
			input := job.inputs[0]
			require.NoError(t, store.write(input.parseKey(idx.rebuildExtractorRecipe(job.recipes["go"], input)), wire))
			require.NoError(t, b.AddParsedFile("", parsed))
			census := &rebuildExtractorCensus{admitted: 1,
				byPath: map[string]string{file: parsed.EffectiveLanguage}, originByGraphPath: map[string]string{file: file}}
			manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{
				{Path: file, Language: "go", Kind: 'f', Size: input.Size},
			}, store_pebble.Witness{Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
				Stage: store_pebble.StageManifest, Profile: tc.profile, PlatformCatalogRevision: graph.PlatformCatalogRevision}, rebuildTestIncarnation)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, manifest)
			require.NoError(t, err)
			files, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
			require.NoError(t, err)
			fileBase, err := b.RetainFileGraph(ctx, files)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, files)
			require.NoError(t, err)

			view := b.RebuildView()
			r := rebuildContractReceiptReader{idx: idx, job: job, store: store, census: census, linkView: view}
			earlyFacts, err := idx.readRebuildEarlyContractFacts(ctx, view, job, store, census, nil, nil, &rebuildEarlyBudget{ctx: ctx, limit: rebuildEarlyInventoryBytes})
			require.NoError(t, err)
			early, err := earlyFacts.finish(ctx, view, "", "", "")
			require.NoError(t, err)
			const items, ambiguous = "http::GET::/items", "http::GET::/ambiguous"
			for _, id := range []string{items, ambiguous, rpc, service, serviceClient, audit, missing, competing} {
				require.Contains(t, early, id, "fixture must supply a checked record for %s", id)
			}
			wantEdge := func(from, to string, line int) *graph.Edge {
				return &graph.Edge{From: file + "::" + from, To: file + "::" + to, Kind: graph.EdgeMatches,
					FilePath: file, Line: line, Confidence: 1, ConfidenceLabel: "EXTRACTED", Origin: graph.OriginASTResolved}
			}
			wantItems := wantEdge("GetItems", "Serve", 13)
			wantRPC := wantEdge("GetRPC", "ServeRPC", 18)
			var selected []*graph.Edge
			stats, err := r.withRebuildContractSources(ctx, b, t.TempDir(), rebuildGoManifest{Path: "go.mod"}, tc.spill,
				func(read func(func(contracts.Contract) error) error) error {
					return r.withRebuildContractProducer(ctx, b, read, orderedEarlyContractIDs(early),
						func(preflight iter.Seq2[store_pebble.RebuildContractBatch, error], seal func(string, store_pebble.RelationsBase) (store_pebble.StageTables, error)) error {
							owners := make(map[[3]string]bool)
							for batch, err := range preflight {
								require.NoError(t, err)
								for _, e := range batch.Edges {
									if e.Kind == graph.EdgeMatches {
										selected = append(selected, e)
									} else {
										owners[[3]string{e.From, string(e.Kind), e.To}] = true
									}
								}
							}
							for _, owner := range [][3]string{
								{file + "::GetItems", "consumes", items}, {file + "::Serve", "provides", items},
								{file + "::GetAmbiguous", "consumes", ambiguous}, {file + "::Serve", "provides", ambiguous},
								{file + "::Another", "provides", ambiguous}, {file + "::GetRPC", "consumes", rpc},
								{file + "::ServeRPC", "provides", rpc}, {file + "::RegisterRPC", "provides", service},
								{file + "::NewAudit", "consumes", serviceClient}, {file + "::ServeAudit", "provides", audit},
								{file + "::GetItems", "consumes", "http::GET::/items-alias"},
								{file + "::Serve", "provides", "http::GET::/items-alias"},
							} {
								require.True(t, owners[owner], "fixture must select owner %v", owner)
							}
							relations, err := b.PrepareRelations(ctx, t.TempDir(), fileBase, r.extractorOf)
							require.NoError(t, err)
							if relations.Witness.Relations == nil {
								relations.Witness.Relations = &store_pebble.RelationCoverage{}
							}
							base, err := b.RetainRelations(ctx, fileBase, relations)
							require.NoError(t, err)
							_, err = head.PublishStage(ctx, relations)
							require.NoError(t, err)
							before := head.OpenSnapshot()
							defer before.Close()
							require.Empty(t, rebuildTestMatches(before), "Relations must not publish matches")
							tables, err := seal(t.TempDir(), base)
							require.NoError(t, err)
							_, err = head.PublishStage(ctx, tables)
							return err
						})
				})
			require.NoError(t, err)
			if tc.spill == 1 {
				require.Positive(t, stats.SpillRuns)
				require.Positive(t, stats.SpillBytes)
			} else {
				require.Zero(t, stats.SpillRuns)
			}
			require.Contains(t, selected, wantItems, "missing selected same-repo matches edge")
			require.Contains(t, selected, wantRPC, "service registration must not suppress an exact method match")
			want := []*graph.Edge{wantItems, wantRPC}
			require.ElementsMatch(t, want, selected, "ambiguous HTTP and service-level RPC fan-out must not publish")
			matchLogs := logs.FilterMessage("rebuild contract matches").All()
			require.Len(t, matchLogs, 1)
			fields := matchLogs[0].ContextMap()
			require.EqualValues(t, 1, fields["unresolved_missing_endpoint"], "count the unique candidate with no live declaration")
			require.EqualValues(t, 2, fields["unresolved_ambiguous"], "a missing symbol also competes with a live declaration")
			checkpoint := filepath.Join(t.TempDir(), "head")
			require.NoError(t, head.Checkpoint(checkpoint))
			reopened, err := store_pebble.OpenHead(checkpoint, rebuildTestIncarnation, tc.profile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			snap := reopened.OpenSnapshot()
			defer snap.Close()
			require.ElementsMatch(t, want, rebuildTestMatches(snap))
			require.NoError(t, snap.ReadError())
		})
	}
}

func rebuildTestMatches(snap *store_pebble.Snapshot) []*graph.Edge {
	var matched []*graph.Edge
	for _, edge := range snap.AllEdges() {
		if edge.Kind == graph.EdgeMatches {
			matched = append(matched, edge)
		}
	}
	return matched
}
