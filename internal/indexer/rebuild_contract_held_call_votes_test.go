package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildContractHeldCallVotes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		live     string
		held     []string
		want     string
		wantWire bool
	}{
		{name: "equal", live: "func Read() Payload", held: []string{"func Read() Payload"}, want: "models.go::Payload"},
		{name: "conflicting held only", held: []string{"func Read() Payload", "func Read() Other"}},
		{name: "unparseable", held: []string{"def Read(): pass"}},
		{name: "missing collector", held: []string{"func Read() Payload"}, wantWire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, b.Close()) })
			var native contractCallReturnChoice
			add := func(file, lang, signature string) {
				t.Helper()
				n := &graph.Node{ID: file + "::Read", FilePath: file, Name: "Read", Kind: graph.KindFunction, Language: lang, StartLine: 1, Meta: map[string]any{"signature": signature}}
				native.observe(n, "", "")
				facts := store_pebble.ParseFacts{EffectiveLanguage: lang, File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, Nodes: []*graph.Node{n}}
				if lang == "go" {
					require.NoError(t, b.AddParsedFile("", facts))
				} else {
					require.NoError(t, b.AddRebuildDeferredFile("", facts, func(string) (bool, error) { return true, nil }))
				}
			}
			if tc.live != "" {
				add("read.go", "go", tc.live)
			}
			for i, signature := range tc.held {
				add([]string{"held.py", "other.py"}[i], "python", signature)
			}
			for _, name := range []string{"Payload", "Other"} {
				file := "models.go"
				if name == "Other" {
					file = "other.go"
				}
				n := &graph.Node{ID: file + "::" + name, FilePath: file, Name: name, Kind: graph.KindType, Language: "go", StartLine: 1}
				require.NoError(t, b.AddParsedFile("", store_pebble.ParseFacts{EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, Nodes: []*graph.Node{n}}))
			}
			if tc.want == "" && !tc.wantWire {
				require.Empty(t, native.result().typeName)
			} else {
				require.Equal(t, "Payload", native.result().typeName)
			}
			require.NoError(t, b.IsolateRebuildLinks(ctx))
			view := b.RebuildView()
			r := rebuildContractReceiptReader{linkView: view,
				markIsolationAffected: func(file string, kind contracts.ContractType, lang string) error {
					return b.MarkRebuildContractIsolationAffected(ctx, "", file, kind, lang)
				},
			}
			c := contracts.Contract{ID: "http::GET::/x", Type: contracts.ContractHTTP, Role: contracts.RoleProvider, FilePath: "handler.go"}
			require.NoError(t, b.WithRebuildContractRecords(ctx, func(records *store_pebble.RebuildContractRecords) error {
				answer, err := r.rebuildResolveCallBinding(ctx, view, records, c, contracts.Binding{Kind: contracts.BindingFuncCall, CallExpr: "Read"})
				if tc.wantWire {
					require.ErrorIs(t, err, errRebuildBuildWire)
					require.ErrorContains(t, err, "missing lost call shape coverage collector")
					require.Zero(t, answer)
					return nil
				}
				require.NoError(t, err)
				require.Equal(t, tc.want, answer.TypeID)
				require.Empty(t, answer.HeldLanguages)
				return nil
			}))
			count, err := b.VisitRebuildContractIsolationAffected(ctx, func(store_pebble.RebuildContractBatch) error {
				t.Fatal("unchanged or mutually conflicting signatures labelled a contract or shape file")
				return nil
			})
			require.NoError(t, err)
			require.Zero(t, count)
		})
	}
}
