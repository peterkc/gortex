package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/toon-format/toon-go"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/storage"
	"go.uber.org/zap"
)

func seedNativeMarkerCheckout(t *testing.T, catalog *store_sqlite.Catalog, root, prefix string) storage.Checkout {
	t.Helper()
	family, id := "family-"+prefix, "checkout-"+prefix
	gitDir := filepath.Join(root, ".git")
	ctx := t.Context()
	require.NoError(t, catalog.UpsertRepositoryFamily(ctx, storage.RepositoryFamily{
		FamilyID: family, CommonDirIdentity: gitDir, State: "ready",
	}))
	checkout := storage.Checkout{
		CheckoutID: id, Incarnation: "current", FamilyID: family, RootPath: root, GitDir: gitDir,
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}
	require.NoError(t, catalog.UpsertCheckout(ctx, checkout))
	require.NoError(t, catalog.UpsertDedicatedGraph(ctx, storage.DedicatedGraph{
		GraphID: "graph-" + prefix, OwnerCheckoutID: id, FamilyID: family, RepoPrefix: prefix, IsPrimaryBase: true, State: "ready",
	}))
	return checkout
}

func TestNativeMarkerJSONEnvelope(t *testing.T) {
	for _, structured := range []bool{false, true} {
		t.Run(fmt.Sprintf("structured_%t", structured), func(t *testing.T) {
			const body = `{"results":[{"id":"a/marker.go::Marker"}]}`
			result := mcplib.NewToolResultText(body)
			if structured {
				result.StructuredContent = json.RawMessage(body)
			}
			marked := appendNativeJSONMarker(result)
			text, ok := singleTextContent(marked)
			require.True(t, ok)
			require.Equal(t, body[:len(body)-1]+`,"index_backend":"native"}`, text)
			if structured {
				require.Equal(t, json.RawMessage(text), marked.StructuredContent)
			} else {
				require.Nil(t, marked.StructuredContent)
			}
		})
	}
}

func TestNativeMarkerCustody(t *testing.T) {
	parent := t.TempDir()
	a := storage.Checkout{CheckoutID: "a", Incarnation: "a1", RootPath: filepath.Join(parent, "a")}
	b := storage.Checkout{CheckoutID: "b", Incarnation: "b1", RootPath: filepath.Join(parent, "b")}
	source := filepath.Join(a.RootPath, "nested", "marker.go")
	t.Run("bad_association", func(t *testing.T) {
		require.Equal(t, nativeMarkerOtherOwner, markerSourceOwner(a, []storage.Checkout{b}, true))
		wrongID, wrongIncarnation := a, a
		wrongID.CheckoutID, wrongIncarnation.Incarnation = b.CheckoutID, b.Incarnation
		require.Equal(t, nativeMarkerOtherOwner, markerSourceOwner(a, []storage.Checkout{wrongID}, true))
		require.Equal(t, nativeMarkerOtherOwner, markerSourceOwner(a, []storage.Checkout{wrongIncarnation}, true))
	})
	t.Run("duplicate_root", func(t *testing.T) {
		alias := a
		alias.CheckoutID, alias.Incarnation = "other-a", "a2"
		require.Equal(t, nativeMarkerUnproven, markerSourceOwner(a, []storage.Checkout{a, alias}, true))
	})
	t.Run("nested_unresolved", func(t *testing.T) {
		require.Equal(t, nativeMarkerOwned, markerSourceOwner(a, []storage.Checkout{a}, true), "the catalog has no nested checkout")
		nested := storage.Checkout{CheckoutID: "nested", Incarnation: "n1", RootPath: filepath.Dir(source)}
		require.Equal(t, nativeMarkerUnproven, markerSourceOwner(a, []storage.Checkout{a, nested}, true))
	})
	t.Run("missing_stamp", func(t *testing.T) {
		require.Equal(t, nativeMarkerUnproven, markerSourceOwner(storage.Checkout{}, []storage.Checkout{a}, true))
		missingID, missingIncarnation := a, a
		missingID.CheckoutID, missingIncarnation.Incarnation = "", ""
		require.Equal(t, nativeMarkerUnproven, markerSourceOwner(missingID, []storage.Checkout{missingID}, true))
		require.Equal(t, nativeMarkerUnproven, markerSourceOwner(missingIncarnation, []storage.Checkout{missingIncarnation}, true))
		require.Equal(t, nativeMarkerUnproven, markerSourceOwner(a, nil, true))
	})
	t.Run("untraceable", func(t *testing.T) {
		require.Equal(t, nativeMarkerUnproven, markerSourceOwner(a, []storage.Checkout{a}, false))
	})
	t.Run("alias_one_entry", func(t *testing.T) {
		require.Equal(t, nativeMarkerOwned, markerSourceOwner(a, []storage.Checkout{a}, true))
	})
	t.Run("catalog_nested_checkout", func(t *testing.T) {
		root := pathkey.CanonicalExistingRoot(t.TempDir())
		nested := filepath.Join(root, "nested")
		require.NoError(t, os.Mkdir(nested, 0o755))
		file := filepath.Join(nested, "marker.go")
		require.NoError(t, os.WriteFile(file, []byte("package marker\nfunc Marker() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "outer.go"), []byte("package marker\nfunc Outer() {}\n"), 0o644))
		s, multi := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"})
		canonical, ok := multi.RepoRoot("a")
		require.True(t, ok)
		require.Equal(t, root, canonical)
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		catalog := store.Catalog()
		checkout := seedNativeMarkerCheckout(t, catalog, root, "a")
		s.SetMaterializer(&graphview.Materializer{Store: store, Catalog: catalog})
		s.isRebuildSearchSelected = func(candidate string) bool { return candidate == root }
		ctx := t.Context()
		const id = "a/nested/marker.go::Marker"
		node := s.graph.GetNode(id)
		require.NotNil(t, node)
		require.Equal(t, "a", node.RepoPrefix)
		alias := filepath.Join(t.TempDir(), "alias-a")
		require.NoError(t, os.Symlink(root, alias))
		aliasFile := filepath.Join(alias, "nested", "marker.go")
		aliasResolved, err := filepath.EvalSymlinks(aliasFile)
		require.NoError(t, err)
		require.Equal(t, file, aliasResolved)
		projected := *node
		projected.AbsoluteFilePath = aliasFile
		mark := func() string {
			t.Helper()
			reply, err := mcplib.NewToolResultJSON(map[string]any{"results": []map[string]any{projected.Brief()}})
			require.NoError(t, err)
			result := s.markNativeSymbolJSON(ctx, reply, &nativeMarkerSearchObservation{nodes: []*graph.Node{&projected}})
			require.False(t, result.IsError)
			text, ok := singleTextContent(result)
			require.True(t, ok)
			return text
		}
		before := mark()
		require.Contains(t, before, `"index_backend":"native"`)
		gitInit(t, nested, "init", "-q")
		roots, err := nativeMarkerFileRoots(ctx, catalog, []string{file})
		require.NoError(t, err)
		require.Len(t, roots, 1)
		require.Equal(t, checkout.CheckoutID, roots[0].CheckoutID)
		require.Equal(t, before, mark(), "an unregistered nested Git checkout does not change ownership")
		inner := seedNativeMarkerCheckout(t, catalog, nested, "nested")
		roots, err = nativeMarkerFileRoots(ctx, catalog, []string{file})
		require.NoError(t, err)
		require.Len(t, roots, 2)
		require.ElementsMatch(t, []string{checkout.CheckoutID, inner.CheckoutID}, []string{roots[0].CheckoutID, roots[1].CheckoutID})
		require.Equal(t, strings.Replace(before, `,"index_backend":"native"`, "", 1), mark(), "only the marker stops when the nested root is registered")
		outer := s.graph.GetNode("a/outer.go::Outer")
		require.NotNil(t, outer)
		require.True(t, s.nativeGraphMarker(ctx, []*graph.Node{outer}))
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{outer, &projected}), "an ambiguous occurrence vetoes a previously owned occurrence")
	})
	t.Run("file_receipt_custody", func(t *testing.T) {
		s, nodes := relationMarkerFixture(t)
		a, b := nodes["a"][0], nodes["b"][0]
		ctx := t.Context()
		require.True(t, s.nativeGraphMarker(ctx, []*graph.Node{a}))
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{b}))
		badPrefix, badPath := *b, *b
		badPrefix.RepoPrefix = ""
		badPath.FilePath = ""
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{a, &badPrefix}))
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{a, &badPath}))

		files, ok := s.graph.(graph.FileMetaWriter)
		require.True(t, ok)
		reader, ok := s.graph.(nativeMarkerFileReader)
		require.True(t, ok)
		indexed, err := reader.FileMetasByPathsContext(ctx, "b", []string{b.FilePath})
		require.NoError(t, err)
		require.NotEmpty(t, indexed[b.FilePath].ContentHash)
		rootB, ok := s.multiIndexer.RepoRoot("b")
		require.True(t, ok)
		bReceipt := indexed[b.FilePath]
		bReceipt.FilePath = filepath.Join(rootB, "marker.go")
		require.NoError(t, files.SetFileMetas("a", []graph.FileMetaRow{
			bReceipt, {FilePath: "a/hashless.go"}, {FilePath: "marker.go", ContentHash: bReceipt.ContentHash},
		}))
		wrongOwner := *a
		wrongOwner.FilePath = bReceipt.FilePath
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{&wrongOwner}))
		require.True(t, s.nativeGraphMarker(ctx, []*graph.Node{&wrongOwner, a}), "catalog roots are checked per file, not merged into one owner set")
		for _, path := range []string{"a/missing.go", "a/hashless.go", "marker.go"} {
			t.Run(path, func(t *testing.T) {
				unproved := *a
				unproved.FilePath = path
				require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{a, &unproved}))
			})
		}
	})
	t.Run("external_kinds", func(t *testing.T) {
		require.False(t, nativeMarkerSourceNode(nil))
		for _, id := range []string{"external::vendor/pkg.go::Sym", "a::builtin::go::len", "stdlib::fmt::Sprintf", "a::stdlib::fmt::Sprintf", "unresolved::MissingTarget", "a::unresolved::MissingTarget", "dep::example.com/pkg::Call"} {
			require.False(t, nativeMarkerSourceNode(&graph.Node{RepoPrefix: "a", Kind: graph.KindFunction, ID: id}), id)
		}
		require.False(t, nativeMarkerSourceNode(&graph.Node{RepoPrefix: "a", Kind: graph.KindModule, ID: "a/marker.go::Module"}))
		require.True(t, nativeMarkerSourceNode(&graph.Node{RepoPrefix: "a", Kind: graph.KindFile, ID: "a/marker.go"}))
	})
}

func TestNativeMarkerSymbols(t *testing.T) {
	t.Run("native_route_admission", func(t *testing.T) {
		s := &Server{}
		for _, tc := range []struct {
			name  string
			args  map[string]any
			scope ResolvedScope
			want  bool
		}{
			{"wildcard", map[string]any{"repo": "*"}, ResolvedScope{Applied: "workspace"}, true},
			{"workspace", map[string]any{}, ResolvedScope{Applied: "workspace:a"}, true},
			{"repo_only", map[string]any{"repo": "a"}, ResolvedScope{Applied: "repo:a"}, false},
			{"project", map[string]any{"repo": "*", "project": "a"}, ResolvedScope{Applied: "project:a"}, false},
			{"inline_project", map[string]any{"repo": "*", "query": "project:a Twin"}, ResolvedScope{Applied: "project:a"}, false},
			{"inline_repo", map[string]any{"query": "repo:a Twin"}, ResolvedScope{Applied: "workspace"}, false},
			{"explicit_ref", map[string]any{"repo": "*", "ref": "main"}, ResolvedScope{Applied: "workspace"}, false},
			{"explicit_scope", map[string]any{"repo": "*", "scope": "local"}, ResolvedScope{Applied: "workspace"}, false},
			{"implicit_workspace", nil, ResolvedScope{Applied: "workspace"}, true},
			{"implicit_repo", nil, ResolvedScope{Applied: "repo:a"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := mcplib.CallToolRequest{}
				req.Params.Arguments = tc.args
				require.Equal(t, tc.want, s.nativeMarkerSearchBroad(t.Context(), req, tc.scope))
				if tc.want {
					checked := context.WithValue(t.Context(), rebuildReadKey{}, &rebuildRead{})
					require.False(t, s.nativeMarkerSearchBroad(checked, req, tc.scope))
					routed := withRequestView(t.Context(), &requestView{reader: graph.New()})
					require.False(t, s.nativeMarkerSearchBroad(routed, req, tc.scope))
				}
			})
		}
	})
	t.Run("literal_single_prefix", func(t *testing.T) {
		for _, owner := range []string{"a", "b"} {
			t.Run("owner_"+owner, func(t *testing.T) {
				term := map[string]string{"a": "qvornexalfa", "b": "dzurkipbeta"}[owner]
				root := pathkey.CanonicalExistingRoot(t.TempDir())
				require.NoError(t, os.WriteFile(filepath.Join(root, "marker.go"), []byte("package marker\n\nfunc Marker() {}\n\n\n// "+term+"\n"), 0o644))
				s, multi := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: owner})
				require.Equal(t, []string{owner}, multi.RepoPrefixes())
				const session = "native-marker-literal"
				overlays := daemon.NewOverlayManager(time.Hour)
				require.NoError(t, overlays.RegisterWithID(session, ""))
				s.SetOverlayManager(overlays)
				store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				catalog := store.Catalog()
				ctx := prepareExploreSourceLiteralOverlayContext(t, s, session)
				checkout := seedNativeMarkerCheckout(t, catalog, root, owner)
				s.SetMaterializer(&graphview.Materializer{Store: store, Catalog: catalog})
				s.hasRebuildSearchSelection = func() bool { return true }
				selected := root
				if owner == "b" {
					selected = t.TempDir()
				}
				s.isRebuildSearchSelected = func(candidate string) bool { return candidate == selected }
				require.Zero(t, s.overlays.FileCount(session))
				req := mcplib.CallToolRequest{}
				req.Params.Arguments = map[string]any{"query": term, "repo": "*"}
				scope := ResolvedScope{Applied: "workspace"}
				require.True(t, s.nativeMarkerSearchBroad(ctx, req, scope))
				section := s.searchSymbolsContentFallback(ctx, term, scope, query.QueryOptions{})
				require.NotNil(t, section)
				require.Equal(t, checkout.CheckoutID, section.producer.CheckoutID)
				require.Equal(t, checkout.Incarnation, section.producer.Incarnation)
				require.Equal(t, checkout.RootPath, section.producer.RootPath)
				require.Len(t, section.Matches, 1)
				require.Equal(t, owner+"/marker.go", section.Matches[0].Path)
				require.Equal(t, 6, section.Matches[0].Line)
				require.Empty(t, section.Matches[0].SymbolID)
				t.Run("producer_custody", func(t *testing.T) {
					hits := []trigram.Match{{Path: section.Matches[0].Path, Line: section.Matches[0].Line}}
					require.Equal(t, checkout.CheckoutID, s.nativeMarkerLiteralProducer(ctx, root, owner, hits).CheckoutID)
					require.Empty(t, s.nativeMarkerLiteralProducer(ctx, root, owner, nil).CheckoutID)
					bare := []trigram.Match{{Path: "marker.go", Line: hits[0].Line}}
					require.Empty(t, s.nativeMarkerLiteralProducer(ctx, root, owner, bare).CheckoutID)
					require.Equal(t, checkout.CheckoutID, s.nativeMarkerLiteralProducer(ctx, root, "", bare).CheckoutID)
					wrongPrefix := []trigram.Match{{Path: "other/marker.go", Line: hits[0].Line}}
					require.Empty(t, s.nativeMarkerLiteralProducer(ctx, root, "other", wrongPrefix).CheckoutID)
				})
				// The producer still exists when no content row survives.
				empty, err := mcplib.NewToolResultJSON(map[string]any{"results": []any{}})
				require.NoError(t, err)
				empty = s.markNativeSymbolJSON(ctx, empty, &nativeMarkerSearchObservation{scope: scope, literal: section.producer})
				emptyBody, ok := singleTextContent(empty)
				require.True(t, ok)
				require.Equal(t, `{"results":[]}`, emptyBody)
				result, err := mcplib.NewToolResultJSON(map[string]any{
					"results": []any{}, "content_matches": section,
				})
				require.NoError(t, err)
				before, ok := singleTextContent(result)
				require.True(t, ok)
				result = s.markNativeSymbolJSON(ctx, result, &nativeMarkerSearchObservation{scope: scope, literal: section.producer})
				after, ok := singleTextContent(result)
				require.True(t, ok)
				if owner == "a" {
					require.Equal(t, before[:len(before)-1]+`,"index_backend":"native"}`, after)
				} else {
					require.Equal(t, before, after)
				}
				require.Zero(t, s.overlays.FileCount(session))
			})
		}
	})
	t.Run("fresh_declarations_alias", func(t *testing.T) {
		parent := pathkey.CanonicalExistingRoot(t.TempDir())
		rootA, rootB := filepath.Join(parent, "a"), filepath.Join(parent, "b")
		for _, root := range []string{rootA, rootB} {
			require.NoError(t, os.Mkdir(root, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "marker.go"), []byte("package marker\nfunc MarkerTwin() {}\n"), 0o644))
		}
		alias := filepath.Join(parent, "alias-a")
		require.NoError(t, os.Symlink(rootA, alias))
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		catalog := store.Catalog()
		a := seedNativeMarkerCheckout(t, catalog, rootA, "a")
		b := seedNativeMarkerCheckout(t, catalog, rootB, "b")
		ctx := t.Context()
		for _, tc := range []struct {
			name, readPath string
			checkout       storage.Checkout
			want           nativeMarkerOwnership
		}{
			{"verified_a_through_alias", filepath.Join(alias, "marker.go"), a, nativeMarkerOwned},
			{"projected_a_verified_b", filepath.Join(rootB, "marker.go"), b, nativeMarkerOtherOwner},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Both renders can project the same A-looking row. Use the exact
				// source scan's physical receipt and verified checkout instead.
				row := graph.Node{ID: "a/marker.go::MarkerTwin", FilePath: "a/marker.go", RepoPrefix: "a", Kind: graph.KindFunction}
				_, evidence, err := readPhysicalFileEvidenceBounded(tc.readPath, 4096)
				require.NoError(t, err)
				require.NotEmpty(t, evidence.contentSHA256)
				require.Equal(t, filepath.Join(tc.checkout.RootPath, "marker.go"), evidence.resolvedPath)
				verified, found, err := catalog.GetCheckout(ctx, tc.checkout.CheckoutID)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, tc.checkout.Incarnation, verified.Incarnation)
				roots, err := nativeMarkerFileRoots(ctx, catalog, []string{evidence.resolvedPath})
				require.NoError(t, err)
				require.Equal(t, "a/marker.go", row.FilePath)
				require.Equal(t, tc.want, markerSourceOwner(a, roots, true))
				require.Equal(t, nativeMarkerOwned, markerSourceOwner(verified, roots, true))
			})
		}
	})
	t.Run("sparse_occurrences", func(t *testing.T) {
		s, byRepo := relationMarkerFixture(t)
		a, b := byRepo["a"][1], byRepo["b"][1]
		require.Equal(t, a.Name, b.Name)
		scope := ResolvedScope{Applied: "workspace"}
		render := func(t *testing.T, order []*graph.Node, limit, cap int, fields string) (*mcplib.CallToolResult, *nativeMarkerSearchObservation) {
			t.Helper()
			obs := &nativeMarkerSearchObservation{}
			ctx := context.WithValue(t.Context(), nativeMarkerSearchObservationKey{}, obs)
			req := mcplib.CallToolRequest{}
			req.Params.Name = "search_symbols"
			req.Params.Arguments = map[string]any{"repo": "*", "query": "Target", "fields": fields, "format": "json", "limit": limit, "max_bytes": cap}
			result, err := s.publishSymbolPage(ctx, req, map[string]any{"query_class": "symbol"}, order, nil, len(order), false, scope, "Target")
			require.NoError(t, err)
			return result, obs
		}
		for _, order := range [][]*graph.Node{{a, b}, {b, a}} {
			t.Run(order[0].RepoPrefix+"_first", func(t *testing.T) {
				result, obs := render(t, order, 1, 0, "kind,name")
				require.False(t, result.IsError)
				require.Len(t, obs.nodes, 1)
				require.Equal(t, order[0].ID, obs.nodes[0].ID)
				result = s.markNativeSymbolJSON(t.Context(), result, obs)
				body, ok := singleTextContent(result)
				require.True(t, ok)
				var reply struct {
					Results []map[string]any
					Backend string `json:"index_backend"`
				}
				require.NoError(t, json.Unmarshal([]byte(body), &reply))
				require.Equal(t, []map[string]any{{"kind": "function", "name": "Target"}}, reply.Results)
				if order[0].RepoPrefix == "a" {
					require.Equal(t, "native", reply.Backend)
				} else {
					require.Empty(t, reply.Backend)
				}
			})
			t.Run(order[0].RepoPrefix+"_survives_byte_cut", func(t *testing.T) {
				full, obs := render(t, order, 2, 0, "")
				require.False(t, full.IsError)
				require.Len(t, obs.nodes, 2)
				uncut, ok := singleTextContent(full)
				require.True(t, ok)
				cut, obs := render(t, order, 2, len(uncut), "")
				require.False(t, cut.IsError)
				before, ok := singleTextContent(cut)
				require.True(t, ok)
				require.Contains(t, before, `"_truncated_by_budget":true`)
				require.Contains(t, before, order[0].ID)
				require.NotContains(t, before, order[1].ID)
				require.Len(t, obs.nodes, 1)
				require.Equal(t, order[0].ID, obs.nodes[0].ID)
				marked := s.markNativeSymbolJSON(t.Context(), cut, obs)
				after, ok := singleTextContent(marked)
				require.True(t, ok)
				if order[0].RepoPrefix == "a" {
					require.Equal(t, before[:len(before)-1]+`,"index_backend":"native"}`, after)
				} else {
					require.Equal(t, before, after)
				}
			})
		}
		t.Run("sparse_caps_refuse_without_marker", func(t *testing.T) {
			for cap := 1; cap <= 228; cap++ {
				result, obs := render(t, []*graph.Node{a, b}, 2, cap, "kind,name")
				require.True(t, result.IsError, "cap=%d", cap)
				wire, err := json.Marshal(result)
				require.NoError(t, err)
				marked, err := json.Marshal(s.markNativeSymbolJSON(t.Context(), result, obs))
				require.NoError(t, err)
				require.Equal(t, wire, marked, "cap=%d", cap)
				require.NotContains(t, string(marked), "index_backend")
			}
		})
	})
	t.Run("json_final_freshness_fit", func(t *testing.T) {
		s, byRepo := relationMarkerFixture(t)
		for _, order := range [][]*graph.Node{{byRepo["a"][1], byRepo["b"][1]}, {byRepo["b"][1], byRepo["a"][1]}} {
			t.Run(order[0].RepoPrefix+"_survives", func(t *testing.T) {
				ctx, pending := captureNativeMarkerReply(t.Context(), "search_symbols")
				obs := &nativeMarkerSearchObservation{nodes: order}
				short := fmt.Sprintf(`{"id":%q}`, order[0].ID)
				long := fmt.Sprintf(`{"id":%q,"doc":%q}`, order[1].ID, strings.Repeat("x", 256))
				const freshness = `"freshness":{"state":"pending"}`
				result := mcplib.NewToolResultText(`{"results":[` + short + `,` + long + `],` + freshness + `}`)
				unchanged := placeNativeMarker(ctx, result, func(ctx context.Context, final *mcplib.CallToolResult) *mcplib.CallToolResult {
					return s.markNativeSymbolJSON(ctx, final, obs)
				})
				require.Same(t, result, unchanged)
				wantFit := `{"_max_returned_results":1,"_original_count_results":2,"_truncated_by_budget":true,` + freshness + `,"results":[` + short + `]}`
				ctx = context.WithValue(ctx, toolFreshnessBudgetKey{}, len(wantFit))
				fitted := fitToolFreshnessBudget(ctx, mcplib.CallToolRequest{}, unchanged)
				require.False(t, fitted.IsError)
				before, ok := singleTextContent(fitted)
				require.True(t, ok)
				require.Equal(t, wantFit, before)
				expected := before
				if order[0].RepoPrefix == "a" {
					expected = before[:len(before)-1] + `,"index_backend":"native"}`
				}
				after, ok := singleTextContent(pending.finish(ctx, fitted))
				require.True(t, ok)
				require.Equal(t, expected, after)
			})
		}
	})
	t.Run("text_index_warning", func(t *testing.T) {
		s, byRepo := relationMarkerFixture(t)
		rows := byRepo["a"][1:2]
		for _, format := range []string{"compact", "toon"} {
			t.Run(format, func(t *testing.T) {
				body := compactNodes(rows)
				if format == "toon" {
					encoded, err := toon.Marshal(nodesToTOONRows(rows))
					require.NoError(t, err)
					body = string(encoded)
				}
				for _, warning := range []map[string]any{nil, {"message": "one file could not be indexed"}} {
					ctx, pending := captureNativeMarkerReply(t.Context(), "search_symbols")
					result := s.markNativeSymbolText(ctx, mcplib.NewToolResultText(body), rows)
					result = decorateIndexFileFailureResult(result, warning)
					before, ok := singleTextContent(result)
					require.True(t, ok)
					expected := "index_backend: native\n" + body
					if warning != nil {
						require.Contains(t, before, `index_incomplete: "one file could not be indexed"`)
						expected = before
					}
					after, ok := singleTextContent(pending.finish(ctx, result))
					require.True(t, ok)
					require.Equal(t, expected, after)
				}
			})
		}
	})
	t.Run("text_and_gcx_printed_rows", func(t *testing.T) {
		s, byRepo := relationMarkerFixture(t)
		a, b := byRepo["a"][1], byRepo["b"][1]
		skip := *a
		skip.Kind = graph.KindFile
		skipImport := skip
		skipImport.Kind = graph.KindImport
		for _, format := range []string{"compact", "toon"} {
			t.Run(format, func(t *testing.T) {
				for _, tc := range []struct {
					nodes   []*graph.Node
					printed *graph.Node
					marked  bool
				}{
					{[]*graph.Node{&skip, b}, b, false},
					{[]*graph.Node{&skipImport, b}, b, false},
					{[]*graph.Node{&skip, a}, a, true},
				} {
					var body string
					if format == "compact" {
						body = compactNodes(tc.nodes)
						require.Equal(t, compactNodes([]*graph.Node{tc.printed}), body)
					} else {
						rows := nodesToTOONRows(tc.nodes)
						require.Len(t, rows, 1)
						require.Equal(t, tc.printed.ID, rows[0].ID)
						encoded, err := toon.Marshal(rows)
						require.NoError(t, err)
						body = string(encoded)
					}
					result := s.markNativeSymbolText(t.Context(), mcplib.NewToolResultText(body), tc.nodes)
					text, ok := singleTextContent(result)
					require.True(t, ok)
					if tc.marked {
						require.Equal(t, "index_backend: native\n"+body, text)
					} else {
						require.Equal(t, body, text)
					}
				}
			})
		}
		t.Run("gcx", func(t *testing.T) {
			for _, order := range [][]*graph.Node{{a, b}, {b, a}} {
				full, err := encodeSearchSymbols(order, 2, 2)
				require.NoError(t, err)
				// Allow a real one-row cut in the fixture even if the
				// unmodified second row is shorter than the trim receipt.
				longer := *order[1]
				longer.AbsoluteFilePath = "/" + strings.Repeat("x", 160) + "/marker.go"
				page := []*graph.Node{order[0], &longer}
				req := mcplib.CallToolRequest{}
				req.Params.Arguments = map[string]any{"max_bytes": len(full) + 40}
				result, err := s.gcxResponseWithBudget(req)(encodeSearchSymbols(page, 2, 2))
				require.NoError(t, err)
				body, ok := singleTextContent(result)
				require.True(t, ok)
				require.Contains(t, body, "truncated_by_budget=true")
				retained := nativeGCXSymbolRows(result, page)
				require.Len(t, retained, 1)
				require.Equal(t, order[0].ID, retained[0].ID)
				require.Equal(t, order[0].RepoPrefix == "a", s.nativeGraphMarker(t.Context(), retained))
			}
		})
	})
	t.Run("gcx_final_shape", func(t *testing.T) {
		s, byRepo := relationMarkerFixture(t)
		rows := byRepo["a"][1:2]
		reply, err := s.gcxResponseWithBudget(mcplib.CallToolRequest{})(encodeSearchSymbols(rows, 1, 1))
		require.NoError(t, err)
		require.False(t, reply.IsError)
		body, ok := singleTextContent(reply)
		require.True(t, ok)
		require.Equal(t, rows, nativeGCXSymbolRows(reply, rows))
		t.Run("missing_or_nontext_body", func(t *testing.T) {
			require.Empty(t, nativeGCXSymbolRows(&mcplib.CallToolResult{}, rows))
			nontext := &mcplib.CallToolResult{Content: []mcplib.Content{mcplib.NewImageContent("", "image/png")}}
			require.Empty(t, nativeGCXSymbolRows(nontext, rows))
		})
		t.Run("wrong_tool", func(t *testing.T) {
			wrong := mcplib.NewToolResultText(strings.Replace(body, "tool=search_symbols", "tool=get_callers.nodes", 1))
			require.Empty(t, nativeGCXSymbolRows(wrong, rows))
		})
		t.Run("contract_prose_is_not_a_row", func(t *testing.T) {
			ctx := context.WithValue(t.Context(), contractConsumerContextKey{}, &contractConsumerStatus{consulted: true, state: graphview.StateIncomplete})
			served := decorateContractConsumerResult(ctx, reply)
			require.False(t, served.IsError)
			text, ok := singleTextContent(served)
			require.True(t, ok)
			require.Contains(t, text, "Contract analysis is rebuilding")
			require.Empty(t, nativeGCXSymbolRows(served, rows))
		})
	})
	t.Run("legacy_offset_observes_final_fit", func(t *testing.T) {
		s, byRepo := relationMarkerFixture(t)
		a, b := byRepo["a"][1], byRepo["b"][1]
		for _, order := range [][]*graph.Node{{a, b}, {b, a}} {
			t.Run(order[1].RepoPrefix+"_remains", func(t *testing.T) {
				backend := newOrderedBackend()
				dropped := *order[0]
				dropped.ID += "#param:input"
				dropped.Kind = graph.KindParam
				s.graph.AddNode(&dropped)
				backend.put("needle", byRepo["a"][0].ID, dropped.ID, order[1].ID)
				s.engine.SetSearch(backend)
				s.engine.SetRerank(nil)
				read := func(cap int, enabled bool) (string, []string) {
					t.Helper()
					s.hasRebuildSearchSelection = func() bool { return enabled }
					req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "search_symbols", Arguments: map[string]any{
						"query": "needle", "repo": "*", "format": "json", "limit": 2, "cursor": encodeCursor(1), "max_bytes": cap,
					}}}
					reply, err := s.handleSearchSymbols(t.Context(), req)
					require.NoError(t, err)
					require.False(t, reply.IsError)
					body, ok := singleTextContent(reply)
					require.True(t, ok)
					var page struct{ Results []struct{ ID string } }
					require.NoError(t, json.Unmarshal([]byte(body), &page))
					ids := make([]string, len(page.Results))
					for i, row := range page.Results {
						ids[i] = row.ID
					}
					return body, ids
				}
				uncut, ids := read(0, false)
				require.Equal(t, []string{dropped.ID, order[1].ID}, ids)
				cap := len(uncut) - 1
				base, ids := read(cap, false)
				require.Equal(t, []string{order[1].ID}, ids)
				require.Contains(t, base, `"_dropped_tier_3_results":1`)
				marked, ids := read(cap, true)
				require.Equal(t, []string{order[1].ID}, ids)
				expected := base
				if order[1].RepoPrefix == "a" {
					expected = base[:len(base)-1] + `,"index_backend":"native"}`
				}
				require.Equal(t, expected, marked)
			})
		}
	})
	t.Run("continuation_observes_its_own_rows", func(t *testing.T) {
		s, byRepo := relationMarkerFixture(t)
		for _, order := range [][]*graph.Node{{byRepo["a"][1], byRepo["b"][1]}, {byRepo["b"][1], byRepo["a"][1]}} {
			t.Run(order[1].RepoPrefix+"_continuation", func(t *testing.T) {
				req := mcplib.CallToolRequest{}
				req.Params.Arguments = map[string]any{"query": "Target", "repo": "*", "limit": 1, "max_bytes": 0}
				firstObs := &nativeMarkerSearchObservation{}
				firstCtx := context.WithValue(t.Context(), nativeMarkerSearchObservationKey{}, firstObs)
				scope, refusal := s.resolveSearchScope(firstCtx, req, parseFieldQuery("Target"))
				require.Nil(t, refusal)
				first, err := s.publishSymbolPage(firstCtx, req, map[string]any{"query_class": "symbol"}, order, nil, len(order), false, scope, "Target")
				require.NoError(t, err)
				require.False(t, first.IsError)
				text, ok := singleTextContent(first)
				require.True(t, ok)
				var initial struct {
					Next string `json:"next_cursor"`
				}
				require.NoError(t, json.Unmarshal([]byte(text), &initial))
				require.NotEmpty(t, initial.Next)
				req.Params.Arguments.(map[string]any)["cursor"] = initial.Next
				var wire []byte
				for _, phase := range []string{"publish", "replay"} {
					obs := &nativeMarkerSearchObservation{}
					ctx := context.WithValue(t.Context(), nativeMarkerSearchObservationKey{}, obs)
					page, err, handled := s.continueSymbolPage(ctx, req)
					require.True(t, handled)
					require.NoError(t, err)
					require.False(t, page.IsError)
					require.Len(t, obs.nodes, 1, phase)
					require.Equal(t, order[1].ID, obs.nodes[0].ID, phase)
					before, ok := singleTextContent(page)
					require.True(t, ok)
					require.Contains(t, before, order[1].ID)
					require.NotContains(t, before, "index_backend", phase)
					marked := s.markNativeSymbolJSON(ctx, page, obs)
					after, ok := singleTextContent(marked)
					require.True(t, ok)
					expected := before
					if order[1].RepoPrefix == "a" {
						expected = before[:len(before)-1] + `,"index_backend":"native"}`
					}
					require.Equal(t, expected, after, phase)
					current, err := json.Marshal(marked)
					require.NoError(t, err)
					if phase == "publish" {
						wire = current
					} else {
						require.Equal(t, wire, current)
					}
				}
			})
		}
	})
	t.Run("warm_identity", func(t *testing.T) {
		g := graph.New()
		backend := newOrderedBackend()
		for i := range 6 {
			file := fmt.Sprintf("a/file%d.go", i)
			id := fmt.Sprintf("%s::Target%d", file, i)
			g.AddNode(&graph.Node{ID: id, FilePath: file, RepoPrefix: "a", Kind: graph.KindFunction, Name: fmt.Sprintf("Target%d", i)})
			backend.put("needle", id)
		}
		engine := query.NewEngine(g)
		engine.SetRerank(nil)
		engine.SetSearch(backend)
		s := NewServer(engine, g, nil, nil, zap.NewNop(), nil)
		var generation uint64
		s.rebuildMarkerGeneration = func() uint64 { return generation }
		call := func(cursor string) *mcplib.CallToolResult {
			t.Helper()
			req := mcplib.CallToolRequest{}
			args := map[string]any{"query": "needle", "repo": "*", "limit": 1, "max_bytes": 0}
			if cursor != "" {
				args["cursor"] = cursor
			}
			req.Params.Arguments = args
			result, err := s.handleSearchSymbols(t.Context(), req)
			require.NoError(t, err)
			return result
		}
		for range 3 {
			first := call("")
			require.False(t, first.IsError)
			cursor := first.StructuredContent.(map[string]any)["next_cursor"].(string)
			page := call(cursor)
			require.False(t, page.IsError)
			pageWire, err := json.Marshal(page)
			require.NoError(t, err)
			replayWire, err := json.Marshal(call(cursor))
			require.NoError(t, err)
			require.Equal(t, pageWire, replayWire)
			generation++
			refused := call(cursor)
			require.True(t, refused.IsError)
			require.Contains(t, refused.Content[0].(mcplib.TextContent).Text, "query, scope, or view changed")
		}
	})
}

// relationMarkerFixture uses two real source receipts, but the subgraphs are
// injected at the render boundary. It does not assert cross-repo traversal.
func relationMarkerFixture(t *testing.T) (*Server, map[string][]*graph.Node) {
	t.Helper()
	parent := pathkey.CanonicalExistingRoot(t.TempDir())
	var repos []config.RepoEntry
	for _, repo := range []string{"a", "b"} {
		root := filepath.Join(parent, repo)
		require.NoError(t, os.Mkdir(root, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "marker.go"), []byte("package marker\nfunc Caller() { Target() }\nfunc Target() {}\n"), 0o644))
		repos = append(repos, config.RepoEntry{Path: root, Name: repo})
	}
	s, _ := newWorktreeMCPServer(t, repos...)
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	catalog := store.Catalog()
	for _, repo := range repos {
		seedNativeMarkerCheckout(t, catalog, repo.Path, repo.Name)
	}
	s.SetMaterializer(&graphview.Materializer{Store: store, Catalog: catalog})
	s.hasRebuildSearchSelection = func() bool { return true }
	s.isRebuildSearchSelected = func(root string) bool { return root == repos[0].Path }
	nodes := make(map[string][]*graph.Node, 2)
	for _, repo := range repos {
		for _, name := range []string{"Caller", "Target"} {
			node := s.graph.GetNode(repo.Name + "/marker.go::" + name)
			require.NotNil(t, node)
			nodes[repo.Name] = append(nodes[repo.Name], node)
		}
	}
	return s, nodes
}

func testNativeRelationPressure(t *testing.T, tool string) {
	s, nodes := relationMarkerFixture(t)
	scope := ResolvedScope{Applied: "workspace"}
	for format, marker := range map[string]string{
		"json": `,"index_backend":"native"`, "compact": "index_backend: native\n", "toon": "index_backend: native\n",
		"mermaid": "%% index_backend: native\n", "dot": "// index_backend: native\n", "gcx": " index_backend=native",
	} {
		t.Run(format, func(t *testing.T) {
			for _, order := range [][2]string{{"a", "b"}, {"b", "a"}} {
				keep, drop := order[0], order[1]
				read := func(cap int, selected bool) (string, bool) {
					t.Helper()
					sg := &query.SubGraph{TotalNodes: 4, TotalEdges: 2}
					for _, repo := range order {
						pair := nodes[repo]
						sg.Nodes = append(sg.Nodes, pair...)
						sg.Edges = append(sg.Edges, &graph.Edge{From: pair[0].ID, To: pair[1].ID, Kind: graph.EdgeCalls, Line: 2, FilePath: pair[0].FilePath, Context: strings.Repeat("use context ", 16)})
					}
					req := mcplib.CallToolRequest{}
					req.Params.Name = tool
					args := map[string]any{"repo": "*", "format": format, "max_bytes": cap}
					if format == "compact" {
						args["format"], args["compact"] = "json", true
					}
					req.Params.Arguments = args
					s.hasRebuildSearchSelection = func() bool { return selected }
					var result *mcplib.CallToolResult
					var err error
					if tool == "get_callers" {
						result, err = s.returnSubGraph(s.withNativeRelationMarker(t.Context(), req, scope), req, sg)
					} else {
						result, err = s.returnUsageReply(t.Context(), req, sg, s.graph, scope, nil)
					}
					require.NoError(t, err)
					body, ok := singleTextContent(result)
					require.True(t, ok)
					return body, result.IsError
				}
				uncut, refused := read(0, false)
				require.False(t, refused)
				ownerText := func(repo string) string {
					if format == "mermaid" {
						return repo + "_marker_go_Caller"
					}
					if format == "compact" {
						return "Caller " + repo + "/marker.go:"
					}
					return repo + "/marker.go::Caller"
				}
				pairedGCX := format == "gcx" && tool == "get_callers"
				require.Contains(t, uncut, ownerText(keep))
				require.Contains(t, uncut, ownerText(drop))
				cap, native := 0, ""
				// Start below the full response and find a real successful cut,
				// not a Native refusal or a page already filtered by this test.
				for trial := len(uncut) - 1; trial > 0; trial-- {
					body, refused := read(trial, false)
					if refused || !strings.Contains(body, ownerText(keep)) {
						continue
					}
					if pairedGCX {
						if !strings.Contains(body, "truncated_by_budget=true original_rows=2 kept_rows=1") {
							continue
						}
						_, edgeRows, ok := strings.Cut(body, "GCX1 tool=get_callers.edges")
						if !ok || !strings.Contains(edgeRows, ownerText(keep)) || strings.Contains(edgeRows, ownerText(drop)) {
							continue
						}
						require.Contains(t, body, ownerText(drop), "the earlier node section is not trimmed")
					} else if strings.Contains(body, ownerText(drop)) || strings.Contains(body, drop+"/marker.go") || strings.Contains(body, drop+"_marker_go_") {
						continue
					}
					if format == "mermaid" && !strings.Contains(body, "-->|calls|") {
						continue
					}
					if format == "dot" && !strings.Contains(body, " -> ") {
						continue
					}
					cap, native = trial, body
					break
				}
				require.Positive(t, cap, "no Native cut for %s %s %v (uncut %d)", tool, format, order, len(uncut))
				marked, refused := read(cap, true)
				require.False(t, refused)
				if pairedGCX || keep == "a" {
					require.Equal(t, 1, strings.Count(marked, marker), "%s %v", tool, order)
					require.Equal(t, native, strings.Replace(marked, marker, "", 1))
				} else {
					require.Equal(t, native, marked)
				}
				t.Logf("retained=%s cap=%d native=%d uncut=%d", keep, cap, len(native), len(uncut))
			}
		})
	}
}

func TestNativeMarkerCallers(t *testing.T) {
	t.Run("final_relation_shapes", func(t *testing.T) {
		s, nodes := relationMarkerFixture(t)
		a := nodes["a"][0]
		sg := &query.SubGraph{Nodes: []*graph.Node{a}}
		good := fmt.Sprintf(`{"nodes":[{"id":%q}]}`, a.ID)
		t.Run("json_decode_does_not_keep_partial_owner", func(t *testing.T) {
			require.Equal(t, []*graph.Node{a}, nativeRelationJSONNodes([]byte(good), sg))
			mixed := fmt.Sprintf(`{"nodes":[{"id":%q},{"id":17}]}`, a.ID)
			require.Empty(t, nativeRelationJSONNodes([]byte(mixed), sg))
		})
		t.Run("toon_json_fallback", func(t *testing.T) {
			// Compact JSON may be parsed as an unrelated TOON object. A valid
			// JSON indentation tab demonstrates the explicit error fallback.
			body := fmt.Sprintf("{\n\t\"nodes\": [{\"id\": %q}]\n}", a.ID)
			require.True(t, json.Valid([]byte(body)))
			var decoded map[string]any
			require.Error(t, toon.Unmarshal([]byte(body), &decoded))
			require.Equal(t, []*graph.Node{a}, nativeRelationTOONNodes(body, sg))
		})
		t.Run("diagram_rechecks_after_freshness_prefix", func(t *testing.T) {
			for _, format := range []string{"mermaid", "dot"} {
				t.Run(format, func(t *testing.T) {
					ctx, pending := captureNativeMarkerReply(t.Context(), "get_callers")
					req := mcplib.CallToolRequest{}
					req.Params.Arguments = map[string]any{"repo": "*", "format": format, "max_bytes": 0}
					ctx = s.withNativeRelationMarker(ctx, req, ResolvedScope{Applied: "workspace"})
					reply, err := s.returnSubGraph(ctx, req, sg)
					require.NoError(t, err)
					body, ok := singleTextContent(reply)
					require.True(t, ok)
					require.NotContains(t, body, "index_backend")
					marked, ok := singleTextContent(pending.finish(ctx, mcplib.NewToolResultText(body)))
					require.True(t, ok)
					require.Contains(t, marked, "index_backend: native")
					qualified := renderFreshnessLine(reply, map[string]any{"graph_freshness": "pending", "freshness_scope": "relations"})
					before, ok := singleTextContent(qualified)
					require.True(t, ok)
					require.Equal(t, "relations: pending (1 files)\n"+body, before)
					after, ok := singleTextContent(pending.finish(ctx, qualified))
					require.True(t, ok)
					require.Equal(t, before, after)
				})
			}
		})
		t.Run("mermaid_counts_only_complete_nodes", func(t *testing.T) {
			body := sg.ToMermaid()
			printed := nativeRelationDiagramPrefix(body, sg, "mermaid")
			require.Len(t, printed, 1)
			require.Equal(t, a.ID, printed[0].ID)
			header, remaining, ok := strings.Cut(body, "\n")
			require.True(t, ok)
			firstLine, rest, ok := strings.Cut(remaining, "\n")
			require.True(t, ok)
			require.NotEmpty(t, rest)
			require.Empty(t, nativeRelationDiagramPrefix(header+"\n"+firstLine+"\n", sg, "mermaid"))
		})
	})
	t.Run("fitted_pressure", func(t *testing.T) { testNativeRelationPressure(t, "get_callers") })
	t.Run("printed_endpoints", func(t *testing.T) {
		s, nodes := relationMarkerFixture(t)
		a, b := nodes["a"], nodes["b"]
		edgeA := &graph.Edge{From: a[0].ID, To: a[1].ID, Kind: graph.EdgeCalls}
		edgeB := &graph.Edge{From: b[0].ID, To: b[1].ID, Kind: graph.EdgeCalls}
		input := &query.SubGraph{Nodes: append(append([]*graph.Node(nil), a...), b...), Edges: []*graph.Edge{edgeA, edgeB}}
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"repo": "*", "format": "json"}
		ctx := s.withNativeRelationMarker(t.Context(), req, ResolvedScope{Applied: "workspace"})
		require.True(t, nativeRelationMarkerEnabled(ctx))
		for _, tc := range []struct {
			name   string
			page   *query.SubGraph
			marked bool
		}{
			{"b_only", &query.SubGraph{Nodes: b, Edges: []*graph.Edge{edgeB}}, false},
			{"a_endpoint_only", &query.SubGraph{Edges: []*graph.Edge{edgeA}}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, err := mcplib.NewToolResultJSON(tc.page)
				require.NoError(t, err)
				before, ok := singleTextContent(res)
				require.True(t, ok)
				require.Contains(t, before, tc.page.Edges[0].From)
				require.Contains(t, before, tc.page.Edges[0].To)
				res = s.markNativeRelationJSON(ctx, res, input)
				after, ok := singleTextContent(res)
				require.True(t, ok)
				if tc.marked {
					require.Equal(t, before[:len(before)-1]+`,"index_backend":"native"}`, after)
				} else {
					require.Equal(t, before, after)
				}
			})
		}
	})
}

func TestNativeMarkerUsages(t *testing.T) {
	t.Run("fitted_pressure", func(t *testing.T) { testNativeRelationPressure(t, "find_usages") })
	t.Run("after_grouping", func(t *testing.T) {
		s, nodes := relationMarkerFixture(t)
		scope := ResolvedScope{Applied: "workspace"}
		a, b := nodes["a"], nodes["b"]
		edgeA := &graph.Edge{From: a[0].ID, To: a[1].ID, Kind: graph.EdgeCalls, Line: 2}
		edgeB := &graph.Edge{From: b[0].ID, To: b[1].ID, Kind: graph.EdgeCalls, Line: 2, Context: strings.Repeat("use context ", 16)}
		const marker = `,"index_backend":"native"`
		read := func(t *testing.T, edges []*graph.Edge, cap int, selected bool) string {
			t.Helper()
			sg := &query.SubGraph{Nodes: append(append([]*graph.Node(nil), a...), b...), Edges: edges}
			req := mcplib.CallToolRequest{}
			req.Params.Name = "find_usages"
			req.Params.Arguments = map[string]any{"repo": "*", "format": "json", "group_by": "file", "max_bytes": cap}
			s.hasRebuildSearchSelection = func() bool { return selected }
			res, err := s.returnUsageReply(t.Context(), req, sg, s.graph, scope, nil)
			require.NoError(t, err)
			require.False(t, res.IsError)
			text, ok := singleTextContent(res)
			require.True(t, ok)
			return text
		}
		for _, format := range []string{"toon", "gcx"} {
			t.Run(format, func(t *testing.T) {
				edges := []*graph.Edge{edgeA, edgeB}
				sg := &query.SubGraph{Nodes: append(append([]*graph.Node(nil), a...), b...), Edges: edges}
				readTOON := func(edges []*graph.Edge, cap int, selected bool) string {
					t.Helper()
					sg.Edges = edges
					req := mcplib.CallToolRequest{}
					req.Params.Name = "find_usages"
					req.Params.Arguments = map[string]any{"repo": "*", "format": format, "group_by": "file", "fields": "file,uses", "max_bytes": cap}
					s.hasRebuildSearchSelection = func() bool { return selected }
					result, err := s.returnUsageReply(t.Context(), req, sg, s.graph, scope, nil)
					require.NoError(t, err)
					require.False(t, result.IsError)
					body, ok := singleTextContent(result)
					require.True(t, ok)
					return body
				}
				for _, edge := range edges {
					base := readTOON([]*graph.Edge{edge}, 0, false)
					require.Contains(t, base, edge.From)
					require.NotContains(t, base, "\n    count:")
					if edge == edgeA {
						require.Equal(t, "index_backend: native\n"+base, readTOON([]*graph.Edge{edge}, 0, true))
					} else {
						require.Equal(t, base, readTOON([]*graph.Edge{edge}, 0, true))
					}
				}
				sg.Edges = edges
				projected, err := json.Marshal(applyFieldsFilter(groupUsagesByFile(sg), []string{"file", "uses"}))
				require.NoError(t, err)
				uncut := readTOON(edges, len(projected), false)
				require.Contains(t, uncut, edgeA.From)
				require.Contains(t, uncut, edgeB.From)
				require.Equal(t, "index_backend: native\n"+uncut, readTOON(edges, len(projected), true))
				cut := readTOON(edges, len(projected)-1, false)
				require.Contains(t, cut, "_dropped_tier_2_groups: 2")
				require.NotContains(t, cut, edgeA.From)
				require.NotContains(t, cut, edgeB.From)
				require.Equal(t, cut, readTOON(edges, len(projected)-1, true))
			})
		}
		for _, edge := range []*graph.Edge{edgeB, edgeA} {
			owner := strings.SplitN(edge.From, "/", 2)[0]
			t.Run("emits_only_"+owner, func(t *testing.T) {
				edges := []*graph.Edge{edge}
				base := read(t, edges, 0, false)
				var wire struct{ Groups []query.UsageFileGroup }
				require.NoError(t, json.Unmarshal([]byte(base), &wire))
				require.Len(t, wire.Groups, 1)
				require.Equal(t, owner+"/marker.go", wire.Groups[0].File)
				require.Len(t, wire.Groups[0].Uses, 1)
				require.Equal(t, edge.From, wire.Groups[0].Uses[0].SymbolID)
				if owner == "a" {
					require.Equal(t, base[:len(base)-1]+marker+"}", read(t, edges, 0, true))
				} else {
					require.Equal(t, base, read(t, edges, 0, true))
				}
			})
		}
		t.Run("cap_drops_all_groups", func(t *testing.T) {
			edges := []*graph.Edge{edgeA, edgeB}
			uncut := read(t, edges, 0, false)
			var wire struct{ Groups []query.UsageFileGroup }
			require.NoError(t, json.Unmarshal([]byte(uncut), &wire))
			require.Len(t, wire.Groups, 2)
			require.Equal(t, uncut, read(t, edges, len(uncut), false))
			require.Equal(t, uncut[:len(uncut)-1]+marker+"}", read(t, edges, len(uncut), true))
			capped := read(t, edges, len(uncut)-1, false)
			require.NoError(t, json.Unmarshal([]byte(capped), &wire))
			require.Empty(t, wire.Groups)
			require.Contains(t, capped, `"_dropped_tier_2_groups":2`)
			require.Contains(t, capped, `"_truncated_by_budget":true`)
			require.Equal(t, capped, read(t, edges, len(uncut)-1, true))
			t.Logf("uncut=%d cap=%d capped=%s", len(uncut), len(uncut)-1, capped)
		})
	})
}

func TestNativeMarkerLocalize(t *testing.T) {
	t.Run("replay_preserves_nonterminal_and_inflight_state", func(t *testing.T) {
		old := nativeLocalizeReplayIdentity{valid: true, selected: true, generation: 1}
		changed := old
		changed.generation++
		t.Run("nonterminal", func(t *testing.T) {
			state := &localizationTerminalState{state: localizationStateNeedsRefinement, nativeReplay: old}
			state.discardStaleNativeReplayLocked([]nativeLocalizeReplayIdentity{changed})
			require.Equal(t, localizationStateNeedsRefinement, state.state)
		})
		t.Run("reservation", func(t *testing.T) {
			state := &localizationTerminalState{state: localizationStateAnswerReady, nativeReplay: old}
			token, blocked := state.beginLocalize("locate the storage function", true, old)
			require.NotZero(t, token)
			require.Nil(t, blocked)
			state.discardStaleNativeReplayLocked([]nativeLocalizeReplayIdentity{changed})
			require.Equal(t, localizationStateAnswerReady, state.state)
			require.Equal(t, token, state.reservation.token)
		})
		t.Run("legacy_identity", func(t *testing.T) {
			invalid := old
			invalid.valid = false
			state := &localizationTerminalState{state: localizationStateAnswerReady, nativeReplay: invalid}
			state.discardStaleNativeReplayLocked([]nativeLocalizeReplayIdentity{changed})
			require.Equal(t, localizationStateAnswerReady, state.state)
		})
		t.Run("unavailable_current_identity", func(t *testing.T) {
			state := &localizationTerminalState{state: localizationStateAnswerReady, nativeReplay: old}
			invalid := changed
			invalid.valid = false
			state.discardStaleNativeReplayLocked([]nativeLocalizeReplayIdentity{invalid})
			require.Equal(t, localizationStateAnswerReady, state.state)
			state.discardStaleNativeReplayLocked(nil)
			require.Equal(t, localizationStateAnswerReady, state.state)
		})
	})
	t.Run("replay_identity_dimensions", func(t *testing.T) {
		base := nativeLocalizeReplayIdentity{valid: true, route: "rebuild", scope: "a", head: "first", generation: 1}
		selected := base
		selected.selected = true
		type pair struct {
			name          string
			before, after nativeLocalizeReplayIdentity
			stale         bool
		}
		nextGeneration := base
		nextGeneration.generation++
		nextRoute := selected
		nextRoute.route = "view"
		nextScope := selected
		nextScope.scope = "b"
		nextHead := selected
		nextHead.head = "second"
		offRoute := nextRoute
		offRoute.selected = false
		for _, tc := range []pair{
			{"same", selected, selected, false},
			{"generation", base, nextGeneration, true},
			{"route", selected, nextRoute, true},
			{"scope", selected, nextScope, true},
			{"head", selected, nextHead, true},
			{"unselected", base, offRoute, false},
			{"was_selected", selected, base, true},
			{"now_selected", base, selected, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := &localizationTerminalState{state: localizationStateAnswerReady, nativeReplay: tc.before}
				state.discardStaleNativeReplayLocked([]nativeLocalizeReplayIdentity{tc.after})
				if tc.stale {
					require.Equal(t, localizationStateInactive, state.state)
				} else {
					require.Equal(t, localizationStateAnswerReady, state.state)
				}
			})
		}
	})
	t.Run("replay_switch", func(t *testing.T) {
		s := setupPresetServer(t, ToolPolicyConfig{Preset: "core", Mode: "defer"})
		ctx := WithSessionID(t.Context(), "native_marker_replay")
		init := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"codex","version":"1.0"}}}`)
		require.NotNil(t, s.MCPServer().HandleMessage(ctx, init))
		var generation uint64
		var enabled bool
		s.rebuildMarkerGeneration = func() uint64 { return generation }
		s.hasRebuildSearchSelection = func() bool { return enabled }
		digest := testEvidenceDigest()
		exploreSpec, ok := s.facades.operation("explore", "localize")
		require.True(t, ok)
		s.facades.capture(mcplib.NewTool(exploreSpec.Legacy), func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			completion := newLocalizationCompletion(true, "")
			completion.digest = digest
			s.localizationFor(ctx).armForTask(completion, req.GetString("task", ""))
			body := `{"fixture":"seeded"}`
			if enabled {
				body = `{"fixture":"seeded","index_backend":"native"}`
			}
			return attachLocalizationHostEnvelope(mcplib.NewToolResultText(body), completion, digest), nil
		})
		searchSpec, ok := s.facades.operation("search", "symbols")
		require.True(t, ok)
		searchCalls := 0
		s.facades.capture(mcplib.NewTool(searchSpec.Legacy), func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			searchCalls++
			return mcplib.NewToolResultText(`{"results":[]}`), nil
		})
		call := func(facade string, args map[string]any) *mcplib.CallToolResult {
			t.Helper()
			req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: facade, Arguments: args}}
			res, err := s.handleFacade(ctx, facade, req)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.False(t, res.IsError, "%+v", res.Content)
			return res
		}
		fresh := func(newTask bool) *mcplib.CallToolResult {
			args := map[string]any{"operation": "localize", "task": "find the storage load implementations"}
			if newTask {
				args["options"] = map[string]any{"new_user_task": true}
			}
			return call("explore", args)
		}
		search := func() *mcplib.CallToolResult {
			return call("search", map[string]any{"operation": "symbols", "query": "Load"})
		}
		for i, state := range []bool{false, true, false, true} {
			enabled = state
			if i > 0 {
				generation++
				require.Equal(t, `{"results":[]}`, search().Content[0].(mcplib.TextContent).Text)
			}
			want := `{"fixture":"seeded"}`
			if state {
				want = `{"fixture":"seeded","index_backend":"native"}`
			}
			require.Equal(t, want, fresh(i > 0).Content[0].(mcplib.TextContent).Text)
			replay := search()
			requireLocalizationTerminalReplay(t, replay, "search", "symbols")
			wire, err := json.Marshal(replay)
			require.NoError(t, err)
			require.NotContains(t, string(wire), "index_backend")
			require.Equal(t, i, searchCalls, "same-state replay must not dispatch search")
		}
	})
}
