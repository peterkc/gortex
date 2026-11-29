package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildContractHeldSiblingShapeCoverage(t *testing.T) {
	for _, independent := range []bool{false, true} {
		name := "lost sibling refs"
		if independent {
			name = "independent refs survive"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, b.Close()) })
			const sourceFile, siblingFile, oldFile, envelopeFile, lostFile, heldFile = "source.go", "sibling.go", "old.go", "old_envelope.go", "lost_model.go", "held.py"
			const oldID, envelopeID, lostID = oldFile + "::Old", envelopeFile + "::Envelope", lostFile + "::Lost"
			census := &rebuildExtractorCensus{byPath: map[string]string{}, originByGraphPath: map[string]string{}}
			add := func(file, name string, kind graph.NodeKind, lang string, meta map[string]any) {
				t.Helper()
				census.byPath[file], census.originByGraphPath[file] = lang, file
				n := &graph.Node{ID: file + "::" + name, Name: name, Kind: kind, FilePath: file, Language: lang, StartLine: 1, Meta: meta}
				facts := store_pebble.ParseFacts{EffectiveLanguage: lang, File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, Nodes: []*graph.Node{n}}
				if lang == "go" {
					require.NoError(t, b.AddParsedFile("", facts))
				} else {
					require.NoError(t, b.AddRebuildDeferredFile("", facts, func(string) (bool, error) { return true, nil }))
				}
			}
			add(sourceFile, "Serve", graph.KindFunction, "go", nil)
			add(siblingFile, "Register", graph.KindFunction, "go", nil)
			add(oldFile, "Old", graph.KindType, "go", nil)
			add(envelopeFile, "Envelope", graph.KindType, "go", nil)
			add(lostFile, "Lost", graph.KindType, "go", nil)
			add(heldFile, "Read", graph.KindFunction, "python", map[string]any{"signature": "func Read() Lost"})
			require.NoError(t, b.IsolateRebuildLinks(ctx))
			view := b.RebuildView()
			r := rebuildContractReceiptReader{census: census, linkView: view,
				markIsolationAffected: func(file string, kind contracts.ContractType, lang string) error {
					return b.MarkRebuildContractIsolationAffected(ctx, "", file, kind, lang)
				},
			}
			c := contracts.Contract{ID: "http::GET::/x", Type: contracts.ContractHTTP, Role: contracts.RoleProvider, FilePath: sourceFile, SymbolID: sourceFile + "::Serve", Line: 1,
				Meta: map[string]any{"response_expr": "result", "response_envelope": []map[string]any{{"name": "result", "expr": "result"}}}}
			sibling := c
			sibling.FilePath = siblingFile
			sibling.Meta = map[string]any{"response_type": oldID, "response_envelope": []map[string]any{{"name": "old", "type": envelopeID}}}
			// The same native plans replace both old refs when the held vote answers.
			native := cloneContractRecords([]contracts.Contract{c, sibling})
			lookup := func(name string) (string, bool, error) {
				require.Equal(t, "result", name)
				return lostID, false, nil
			}
			typeID, repeated, err := planContractResponse(native[0], lookup)
			require.NoError(t, err)
			require.True(t, contractReturnPatchTarget(native[1], native[0]))
			applyContractResponse(&native[1], typeID, repeated)
			env, changed, err := planContractEnvelope(native[0], lookup)
			require.NoError(t, err)
			require.True(t, changed)
			applyContractEnvelope(&native[1], env, envelopeFullyTyped(env))
			require.Equal(t, map[string]struct{}{lostID: {}}, rebuildShapeRefs(native[1]))

			require.NoError(t, b.WithRebuildContractRecords(ctx, func(records *store_pebble.RebuildContractRecords) error {
				source := store_pebble.RebuildContractRecord{Contract: c}
				require.NoError(t, records.Add(source))
				require.NoError(t, records.Add(store_pebble.RebuildContractRecord{Contract: sibling}))
				if independent {
					kept := cloneContractRecords([]contracts.Contract{sibling})[0]
					kept.ID = "http::GET::/independent"
					require.NoError(t, records.Add(store_pebble.RebuildContractRecord{Contract: kept}))
				}
				return records.WithContractSelection(func(s *store_pebble.RebuildContractSelection) error {
					r.noteLostCallShape = s.RememberShapeRefCoverage
					require.NoError(t, records.PrepareCallReturnBinding(rebuildCallReturnSite(c, "result"), func() (store_pebble.RebuildCallReturnBinding, error) {
						answer, err := r.rebuildResolveCallBinding(ctx, view, records, c, contracts.Binding{Kind: contracts.BindingFuncCall, CallExpr: "Read"})
						require.NoError(t, err)
						require.Empty(t, answer.TypeID)
						require.Equal(t, []string{"python"}, answer.HeldLanguages)
						return answer, err
					}))
					require.NoError(t, r.applyRebuildCallReturnBinding(records, source))
					var seen int
					require.NoError(t, records.VisitByID(c.ID, func(item store_pebble.RebuildContractRecord) error {
						seen++
						if item.FilePath == siblingFile {
							require.Equal(t, sibling.Meta, item.Meta, "coverage cannot change the sibling payload")
						} else {
							require.Equal(t, c.Meta, item.Meta)
						}
						return nil
					}))
					require.Equal(t, 2, seen)
					require.NoError(t, s.FreezeCompleteIDs())
					require.NoError(t, r.selectRebuildShapeRefs(ctx, view, records, s, func(batch store_pebble.RebuildContractBatch) error {
						require.Empty(t, batch.Omitted)
						return nil
					}))
					var refs []string
					for id, err := range s.ShapeRefs() {
						require.NoError(t, err)
						refs = append(refs, id)
					}
					require.ElementsMatch(t, []string{oldID, envelopeID}, refs, "shape selection is unchanged")
					return nil
				})
			}))
			var got []string
			count, err := b.VisitRebuildContractIsolationAffected(ctx, func(batch store_pebble.RebuildContractBatch) error {
				require.Len(t, batch.Omitted, 1)
				got = append(got, batch.Omitted[0].FilePath)
				return nil
			})
			require.NoError(t, err)
			want := []string{sourceFile, siblingFile, lostFile}
			if !independent {
				want = append(want, oldFile, envelopeFile)
			}
			require.ElementsMatch(t, want, got)
			require.EqualValues(t, len(want), count)
		})
	}
}
