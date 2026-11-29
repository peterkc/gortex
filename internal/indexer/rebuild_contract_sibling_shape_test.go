package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildContractHeldSiblingShapeCoverage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		conflict         bool
		independent      bool
		envelopeOnly     bool
		bodyUnproved     bool
		missingCollector bool
	}{
		{name: "lost sibling refs"},
		{name: "independent refs survive", independent: true},
		{name: "retained sibling refs", conflict: true},
		{name: "retained refs supplied independently", conflict: true, independent: true},
		{name: "retained refs without collector", conflict: true, missingCollector: true},
		{name: "envelope-only miss", envelopeOnly: true},
		{name: "envelope-only miss with stale body", envelopeOnly: true, bodyUnproved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, b.Close()) })
			const sourceFile, siblingFile, oldFile, envelopeFile, lostFile, heldFile = "source.go", "sibling.go", "old.go", "old_envelope.go", "lost_model.go", "held.py"
			const oldID, envelopeID, lostID = oldFile + "::Old", envelopeFile + "::Envelope", lostFile + "::Lost"
			const extraFile = "extra_envelope.go"
			const extraID = extraFile + "::Extra"
			var nativeVote contractCallReturnChoice
			census := &rebuildExtractorCensus{byPath: map[string]string{}, originByGraphPath: map[string]string{}}
			add := func(file, name string, kind graph.NodeKind, lang string, meta map[string]any) {
				t.Helper()
				census.admitted++
				census.byPath[file], census.originByGraphPath[file] = lang, file
				n := &graph.Node{ID: file + "::" + name, Name: name, Kind: kind, FilePath: file, Language: lang, StartLine: 1, Meta: meta}
				if name == "Read" {
					nativeVote.observe(n, "", "")
				}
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
			if tc.envelopeOnly {
				add(extraFile, "Extra", graph.KindType, "go", nil)
			}
			heldSignature := "func Read() Lost"
			if tc.conflict {
				add("live.go", "Read", graph.KindFunction, "go", map[string]any{"signature": "func Read() Lost"})
				heldSignature = "func Read() Other"
			}
			add(heldFile, "Read", graph.KindFunction, "python", map[string]any{"signature": heldSignature})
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
			lookupName := "result"
			if tc.envelopeOnly {
				lookupName = "field"
				c.Meta["response_type"] = "int"
				c.Meta["response_envelope"] = []map[string]any{{"name": "payload", "expr": lookupName}, {"name": "shared", "type": envelopeID}}
				sibling.Meta["response_envelope"] = []map[string]any{{"name": "shared", "type": envelopeID}, {"name": "extra", "type": extraID}}
			}
			if tc.bodyUnproved {
				// The checked raw receipt does not supply the stale envelope ref.
				idx := newTestIndexer(graph.New())
				t.Cleanup(idx.Close)
				ext, ok := idx.registry.GetByLanguage("go")
				require.True(t, ok)
				src := []byte("package p\nfunc Serve() {}\n")
				base, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, sourceFile, ext, src, src)
				require.NoError(t, err)
				wire, err := store_pebble.EncodeContractParseFacts(base, facts)
				require.NoError(t, err)
				input := rebuildInput{Path: sourceFile, Language: "go", Size: int64(len(src))}
				r.idx, r.store = idx, rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
				r.job = rebuildFileStages{inputs: []rebuildInput{input}, recipes: map[string]rebuildDigest{"go": {1}}}
				require.NoError(t, r.store.write(input.parseKey(idx.rebuildExtractorRecipe(r.job.recipes["go"], input)), wire))
			}
			// The native vote answers on a cold miss but is ambiguous on conflict.
			nativeType, fType := lostID, ""
			if tc.conflict {
				require.Empty(t, nativeVote.result().typeName)
				nativeType, fType = "", lostID
			} else {
				require.Equal(t, "Lost", nativeVote.result().typeName)
			}
			patch := func(id string, native bool) []contracts.Contract {
				t.Helper()
				rows := cloneContractRecords([]contracts.Contract{c, sibling})
				if native && tc.bodyUnproved {
					// Native's fresh body no longer names the stale pretyped ref.
					rows[0].Meta["response_envelope"] = rows[0].Meta["response_envelope"].([]map[string]any)[:1]
				}
				lookup := func(name string) (string, bool, error) {
					require.Equal(t, lookupName, name)
					return id, false, nil
				}
				typeID, repeated, err := planContractResponse(rows[0], lookup)
				require.NoError(t, err)
				require.True(t, contractReturnPatchTarget(rows[1], rows[0]))
				if typeID != "" {
					for i := range rows {
						applyContractResponse(&rows[i], typeID, repeated)
					}
				}
				env, changed, err := planContractEnvelope(rows[0], lookup)
				require.NoError(t, err)
				require.Equal(t, id != "", changed)
				if changed {
					for i := range rows {
						applyContractEnvelope(&rows[i], env, envelopeFullyTyped(env))
					}
				}
				return rows
			}
			native := patch(nativeType, true)
			nativeRefs := map[string]struct{}{lostID: {}}
			if tc.conflict {
				nativeRefs = map[string]struct{}{oldID: {}, envelopeID: {}}
			} else if tc.envelopeOnly {
				nativeRefs[oldID] = struct{}{}
				if !tc.bodyUnproved {
					nativeRefs[envelopeID] = struct{}{}
				}
			}
			require.Equal(t, nativeRefs, rebuildShapeRefs(native[1]))
			isolated := patch(fType, false)

			require.NoError(t, b.WithRebuildContractRecords(ctx, func(records *store_pebble.RebuildContractRecords) error {
				source := store_pebble.RebuildContractRecord{Contract: c, BodyUnproved: tc.bodyUnproved}
				require.NoError(t, records.Add(source))
				require.NoError(t, records.Add(store_pebble.RebuildContractRecord{Contract: sibling}))
				if tc.independent {
					kept := cloneContractRecords([]contracts.Contract{sibling})[0]
					kept.ID = "http::GET::/independent"
					require.NoError(t, records.Add(store_pebble.RebuildContractRecord{Contract: kept}))
				}
				return records.WithContractSelection(func(s *store_pebble.RebuildContractSelection) error {
					if !tc.missingCollector {
						r.noteLostCallShape = s.RememberShapeRefCoverage
					}
					require.NoError(t, records.PrepareCallReturnBinding(rebuildCallReturnSite(c, lookupName), func() (store_pebble.RebuildCallReturnBinding, error) {
						answer, err := r.rebuildResolveCallBinding(ctx, view, records, c, contracts.Binding{Kind: contracts.BindingFuncCall, CallExpr: "Read"})
						require.NoError(t, err)
						require.Equal(t, fType, answer.TypeID)
						require.Equal(t, []string{"python"}, answer.HeldLanguages)
						return answer, err
					}))
					err := r.applyRebuildCallReturnBinding(records, source)
					if tc.missingCollector {
						require.ErrorIs(t, err, errRebuildBuildWire)
						return nil
					}
					require.NoError(t, err)
					var seen int
					require.NoError(t, records.VisitByID(c.ID, func(item store_pebble.RebuildContractRecord) error {
						seen++
						if item.FilePath == siblingFile {
							require.Equal(t, isolated[1].Meta, item.Meta, "coverage cannot change the sibling payload")
						} else {
							require.Equal(t, isolated[0].Meta, item.Meta)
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
					wantRefs := []string{oldID, envelopeID}
					if tc.conflict {
						wantRefs = []string{lostID}
						if tc.independent {
							wantRefs = append(wantRefs, oldID, envelopeID)
						}
					} else if tc.envelopeOnly {
						wantRefs = append(wantRefs, extraID)
					}
					require.ElementsMatch(t, wantRefs, refs, "shape selection is unchanged")
					return nil
				})
			}))
			if tc.missingCollector {
				return
			}
			var got []string
			count, err := b.VisitRebuildContractIsolationAffected(ctx, func(batch store_pebble.RebuildContractBatch) error {
				require.Len(t, batch.Omitted, 1)
				got = append(got, batch.Omitted[0].FilePath)
				return nil
			})
			require.NoError(t, err)
			want := []string{sourceFile, siblingFile, lostFile}
			if tc.envelopeOnly {
				want = append(want, extraFile)
				if tc.bodyUnproved {
					want = append(want, envelopeFile)
				}
			} else if !tc.independent {
				want = append(want, oldFile, envelopeFile)
			}
			require.ElementsMatch(t, want, got)
			require.EqualValues(t, len(want), count)
		})
	}
}
