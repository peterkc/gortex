package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildContractHeldRepoTiers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preferred bool
		heldRepo  string
		affected  bool
	}{
		{name: "preferred ignores held fallback", preferred: true, heldRepo: "z"},
		{name: "preferred can lose uniqueness", preferred: true, heldRepo: "r", affected: true},
		{name: "ambiguous fallback stays ambiguous", heldRepo: "z"},
		{name: "held preferred can replace ambiguous fallback", heldRepo: "r", affected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, b.Close()) })
			const name = "Payload"
			add := func(repo, base, name string, kind graph.NodeKind, held bool) {
				t.Helper()
				file := repo + "/" + base
				lang := "go"
				if held {
					lang = "python"
				}
				n := &graph.Node{ID: file + "::" + name, FilePath: file, RepoPrefix: repo, Name: name, Kind: kind, Language: lang, StartLine: 1}
				if kind == graph.KindFunction {
					signature := "func Read() Payload"
					if name == "ReadTier" {
						signature = "func ReadTier() LostPayload"
					}
					n.Meta = map[string]any{"signature": signature}
				}
				facts := store_pebble.ParseFacts{EffectiveLanguage: lang, File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, Nodes: []*graph.Node{n}}
				if held {
					require.NoError(t, b.AddRebuildDeferredFile(repo, facts, func(string) (bool, error) { return true, nil }))
				} else {
					require.NoError(t, b.AddParsedFile(repo, facts))
				}
			}
			if tc.preferred {
				add("r", "live.go", name, graph.KindType, false)
			} else {
				add("a", "live.go", name, graph.KindType, false)
				add("b", "live.go", name, graph.KindType, false)
			}
			add(tc.heldRepo, "held.py", name, graph.KindType, true)
			add(tc.heldRepo, "call.py", "Read", graph.KindFunction, true)
			add("r", "tier_call.py", "ReadTier", graph.KindFunction, true)
			add("a", "lost.go", "LostPayload", graph.KindType, false)
			if tc.preferred {
				add("r", "lost.go", "LostPayload", graph.KindType, false)
			} else {
				add("b", "lost.go", "LostPayload", graph.KindType, false)
			}
			add(tc.heldRepo, "lost.py", "LostPayload", graph.KindType, true)
			require.NoError(t, b.IsolateRebuildLinks(ctx))
			view := b.RebuildView()
			r := rebuildContractReceiptReader{linkView: view,
				markIsolationAffected: func(file string, kind contracts.ContractType, lang string) error {
					return b.MarkRebuildContractIsolationAffected(ctx, "r", file, kind, lang)
				},
			}
			r.noteLostCallShape = func(id string, kind contracts.ContractType, langs []string) error {
				return r.markHeldSelectedShape(ctx, view, kind, id, langs)
			}
			provider := func(file string, meta map[string]any) contracts.Contract {
				return contracts.Contract{ID: "http::GET::/x", Type: contracts.ContractHTTP, Role: contracts.RoleProvider, RepoPrefix: "r", FilePath: file, Line: 1, Meta: meta}
			}
			const bareFile, callableFile, typeFile, tierFile = "r/bare.go", "r/call.go", "r/type.go", "r/tier.go"
			require.NoError(t, b.WithRebuildContractRecords(ctx, func(records *store_pebble.RebuildContractRecords) error {
				c := provider(bareFile, map[string]any{"response_type": name})
				require.NoError(t, records.Add(store_pebble.RebuildContractRecord{Contract: c}))
				require.NoError(t, r.upgradeRebuildBareTypeRefs(ctx, view, records))
				expectedBareID := name
				if tc.preferred {
					expectedBareID = "r/live.go::Payload"
				}
				var seen int
				require.NoError(t, records.VisitByID(c.ID, func(item store_pebble.RebuildContractRecord) error {
					seen++
					require.Equal(t, expectedBareID, item.Meta["response_type"])
					return nil
				}))
				require.Equal(t, 1, seen)
				call, err := r.rebuildResolveCallBinding(ctx, view, records, provider(callableFile, nil), contracts.Binding{Kind: contracts.BindingFuncCall, CallExpr: "Read"})
				require.NoError(t, err)
				require.Empty(t, call.TypeID, "held signature must not become an answer")
				call, err = r.rebuildResolveCallBinding(ctx, view, records, provider(tierFile, nil), contracts.Binding{Kind: contracts.BindingFuncCall, CallExpr: "ReadTier"})
				require.NoError(t, err)
				require.Empty(t, call.TypeID, "the full deciding tier is coverage only")
				binding, err := r.rebuildResolveCallBinding(ctx, view, records, provider(typeFile, nil), contracts.Binding{TypeID: name})
				require.NoError(t, err)
				if tc.preferred {
					require.Equal(t, "r/live.go::Payload", binding.TypeID)
				} else {
					// The tied live fallback type pick: accepted known-wrong for now; a later
					// link-accuracy change must fix or withhold it.
					require.Equal(t, "a/live.go::Payload", binding.TypeID)
				}
				return nil
			}))
			var got []string
			count, err := b.VisitRebuildContractIsolationAffected(ctx, func(batch store_pebble.RebuildContractBatch) error {
				require.Len(t, batch.Omitted, 1)
				require.Equal(t, "r", batch.Omitted[0].RepoPrefix)
				require.Equal(t, contracts.ContractHTTP, batch.Omitted[0].Type)
				got = append(got, batch.Omitted[0].FilePath)
				return nil
			})
			require.NoError(t, err)
			want := []string{tierFile}
			if tc.affected {
				want = append(want, bareFile, callableFile)
			}
			if !tc.preferred || tc.affected {
				want = append(want, typeFile, tc.heldRepo+"/held.py")
			}
			if tc.affected && tc.preferred {
				want = append(want, "r/live.go")
			}
			if tc.preferred {
				want = append(want, "r/lost.go")
			} else if tc.heldRepo != "r" {
				want = append(want, "a/lost.go", "b/lost.go")
			}
			if !tc.preferred || tc.heldRepo == "r" {
				want = append(want, tc.heldRepo+"/lost.py")
			}
			require.ElementsMatch(t, want, got)
			require.EqualValues(t, len(want), count)
		})
	}
}
